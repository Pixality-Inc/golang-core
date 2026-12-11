//go:build unix

package cli_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pixality-inc/golang-core/cli"
	"github.com/pixality-inc/golang-core/logger"
)

const (
	shellPath = "/bin/sh"

	// the stop grace of the tests where the command does not react to the stop
	// signal, so the test waits for all of it
	shortStopGrace = time.Second

	// the stop grace of the tests where the command stops on the signal, long
	// enough to tell a stop on the signal from a kill after the grace
	longStopGrace = 30 * time.Second

	// how long the tests wait for a process to start or to die
	waitTimeout = 10 * time.Second

	pollInterval = 20 * time.Millisecond

	// slack over the expected duration of a call for a loaded machine
	durationSlack = 5 * time.Second

	// the deadline of the calls that wait to be canceled, so a test whose
	// command never gets ready fails instead of hanging
	callTimeout = longStopGrace + waitTimeout

	helperModeEnv      = "GOLANG_CORE_CLI_TEST_HELPER_MODE"
	helperReadyFileEnv = "GOLANG_CORE_CLI_TEST_HELPER_READY_FILE"
	helperModeSetsid   = "setsid"
	helperLifetime     = 10 * time.Minute

	zombieState = "Z"
)

// TestHelperProcess is not a test: run by a command with helperModeEnv set, it
// moves to a session of its own, writes the ready file and sleeps
func TestHelperProcess(t *testing.T) {
	t.Parallel()

	if os.Getenv(helperModeEnv) != helperModeSetsid {
		return
	}

	if _, err := syscall.Setsid(); err != nil {
		t.Fatalf("setsid: %v", err)
	}

	//nolint:gosec // the path comes from the test that runs the helper
	if err := os.WriteFile(os.Getenv(helperReadyFileEnv), nil, 0o600); err != nil {
		t.Fatalf("write ready file: %v", err)
	}

	time.Sleep(helperLifetime)
}

func TestImpl_Exec_WithoutProcessGroupStop_CancelKillsCommand(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	interruptedFile := filepath.Join(dir, "interrupted")

	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()

	go cancelWhenExists(ctx, cancel, readyFile)

	started := time.Now()

	res, err := cli.New(logger.NewLoggableImpl(nil), shellPath).Exec(
		ctx,
		[]string{"-c", interruptibleScript, "sh", readyFile, interruptedFile},
	)

	require.Error(t, err)
	require.Less(t, time.Since(started), waitTimeout)
	// killed by a signal, the default cancel sends SIGKILL to the command only
	require.Equal(t, -1, res.ExitCode())
	require.NoFileExists(t, interruptedFile)
}

func TestImpl_Exec_ProcessGroupStop_CancelSendsStopSignal(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	interruptedFile := filepath.Join(dir, "interrupted")

	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()

	go cancelWhenExists(ctx, cancel, readyFile)

	started := time.Now()

	_, err := cli.New(logger.NewLoggableImpl(nil), shellPath).Exec(
		ctx,
		[]string{"-c", interruptibleScript, "sh", readyFile, interruptedFile},
		cli.WithProcessGroupStop(syscall.SIGINT, longStopGrace),
	)

	require.ErrorIs(t, err, cli.ErrExec)
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, time.Since(started), longStopGrace)
	require.FileExists(t, interruptedFile)
}

func TestImpl_Exec_ProcessGroupStop_KillsGroupAfterGrace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	childPidFile := filepath.Join(dir, "child.pid")

	ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
	defer cancel()

	go cancelWhenExists(ctx, cancel, readyFile)

	started := time.Now()

	// the shell and its child ignore the stop signal, the child holds the pipes
	_, err := cli.New(logger.NewLoggableImpl(nil), shellPath).Exec(
		ctx,
		[]string{
			"-c",
			`trap '' INT; sleep 1000 & echo $! > "$1"; touch "$2"; wait`,
			"sh",
			childPidFile,
			readyFile,
		},
		cli.WithProcessGroupStop(syscall.SIGINT, shortStopGrace),
	)

	elapsed := time.Since(started)

	childPid := readPidKillOnCleanup(t, childPidFile)

	require.Error(t, err)
	require.GreaterOrEqual(t, elapsed, shortStopGrace)
	require.Less(t, elapsed, shortStopGrace+durationSlack)

	requireProcessDies(t, childPid)
}

func TestImpl_Exec_ProcessGroupStop_NoGraceKillsGroupAtOnce(t *testing.T) {
	t.Parallel()

	for _, noGrace := range []time.Duration{0, -time.Second} {
		t.Run(noGrace.String(), func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			readyFile := filepath.Join(dir, "ready")
			childPidFile := filepath.Join(dir, "child.pid")

			ctx, cancel := context.WithTimeout(t.Context(), callTimeout)
			defer cancel()

			go cancelWhenExists(ctx, cancel, readyFile)

			started := time.Now()

			// the shell and its child ignore the stop signal, the child holds the pipes
			res, err := cli.New(logger.NewLoggableImpl(nil), shellPath).Exec(
				ctx,
				[]string{
					"-c",
					`trap '' INT; sleep 1000 & echo $! > "$1"; touch "$2"; wait`,
					"sh",
					childPidFile,
					readyFile,
				},
				cli.WithProcessGroupStop(syscall.SIGINT, noGrace),
			)

			childPid := readPidKillOnCleanup(t, childPidFile)

			require.Error(t, err)
			// no grace: SIGKILL to the group, not the ignored stop signal
			require.Equal(t, -1, res.ExitCode())
			require.Less(t, time.Since(started), durationSlack)

			requireProcessDies(t, childPid)
		})
	}
}

func TestImpl_Exec_ProcessGroupStop_ChildHoldingPipes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		exitCode     int
		wantExitCode int
		wantErr      error
	}{
		{
			// the command succeeded, the child holding the pipes is not its failure
			name:         "exit_0",
			exitCode:     0,
			wantExitCode: 0,
			wantErr:      nil,
		},
		{
			name:         "exit_3",
			exitCode:     3,
			wantExitCode: 3,
			wantErr:      cli.ErrExitCode,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			childPidFile := filepath.Join(t.TempDir(), "child.pid")

			started := time.Now()

			// without the option the call would wait for the child to close the pipes
			res, err := cli.New(logger.NewLoggableImpl(nil), shellPath).Exec(
				t.Context(),
				[]string{
					"-c",
					`sleep 1000 & echo $! > "$1"; echo done; exit "$2"`,
					"sh",
					childPidFile,
					strconv.Itoa(testCase.exitCode),
				},
				cli.WithProcessGroupStop(syscall.SIGINT, shortStopGrace),
			)

			childPid := readPidKillOnCleanup(t, childPidFile)

			if testCase.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, testCase.wantErr)
			}

			require.Equal(t, testCase.wantExitCode, res.ExitCode())
			require.Equal(t, "done\n", string(res.Stdout()))
			require.Less(t, time.Since(started), shortStopGrace+durationSlack)

			requireProcessDies(t, childPid)
		})
	}
}

func TestImpl_Exec_ProcessGroupStop_KillsGroupAfterSuccess(t *testing.T) {
	t.Parallel()

	childPidFile := filepath.Join(t.TempDir(), "child.pid")

	res, err := cli.New(logger.NewLoggableImpl(nil), shellPath).Exec(
		t.Context(),
		[]string{"-c", `sleep 1000 >/dev/null 2>&1 & echo $! > "$1"; echo done`, "sh", childPidFile},
		cli.WithProcessGroupStop(syscall.SIGINT, longStopGrace),
	)

	childPid := readPidKillOnCleanup(t, childPidFile)

	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode())
	require.Equal(t, "done\n", string(res.Stdout()))

	requireProcessDies(t, childPid)
}

func TestImpl_Exec_ProcessGroupStop_KeepsChildInOwnSession(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	sessionChildPidFile := filepath.Join(dir, "session_child.pid")
	groupChildPidFile := filepath.Join(dir, "group_child.pid")

	testBinary, err := os.Executable()
	require.NoError(t, err)

	_, err = cli.New(logger.NewLoggableImpl(nil), shellPath).Exec(
		t.Context(),
		[]string{
			"-c",
			`"$1" -test.run='^TestHelperProcess$' >/dev/null 2>&1 & echo $! > "$2"
			i=0; while [ ! -f "$3" ]; do i=$((i+1)); [ "$i" -gt 200 ] && exit 1; sleep 0.05; done
			sleep 1000 >/dev/null 2>&1 & echo $! > "$4"`,
			"sh",
			testBinary,
			sessionChildPidFile,
			readyFile,
			groupChildPidFile,
		},
		cli.WithProcessGroupStop(syscall.SIGINT, longStopGrace),
		cli.WithEnv(helperModeEnv, helperModeSetsid),
		cli.WithEnv(helperReadyFileEnv, readyFile),
	)

	sessionChildPid := readPidKillOnCleanup(t, sessionChildPidFile)

	require.NoError(t, err)

	requireProcessDies(t, readPidKillOnCleanup(t, groupChildPidFile))
	require.True(t, processAlive(sessionChildPid), "the child in its own session is killed with the group")
}

func TestImpl_Exec_ProcessGroupStop_StartError(t *testing.T) {
	t.Parallel()

	res, err := cli.New(logger.NewLoggableImpl(nil), "/definitely/not/exist").Exec(
		t.Context(),
		nil,
		cli.WithProcessGroupStop(syscall.SIGINT, shortStopGrace),
	)

	require.ErrorIs(t, err, cli.ErrExec)
	require.Equal(t, -1, res.ExitCode())
}

// interruptibleScript writes the ready file ($1), then loops until SIGINT,
// on which it writes the interrupted file ($2) and exits with 0
const interruptibleScript = `trap 'touch "$2"; exit 0' INT; touch "$1"; while :; do sleep 0.1; done`

func cancelWhenExists(ctx context.Context, cancel context.CancelFunc, path string) {
	for {
		if _, err := os.Stat(path); err == nil {
			cancel()

			return
		}

		select {
		case <-ctx.Done():
			return

		case <-time.After(pollInterval):
		}
	}
}

func readPid(t *testing.T, path string) int {
	t.Helper()

	var pid int

	require.Eventually(t, func() bool {
		buf, err := os.ReadFile(path) //nolint:gosec // a file of the test
		if err != nil {
			return false
		}

		value, err := strconv.Atoi(strings.TrimSpace(string(buf)))
		if err != nil {
			return false
		}

		pid = value

		return true
	}, waitTimeout, pollInterval)

	return pid
}

// readPidKillOnCleanup reads the pid and kills the process when the test ends,
// so a process the code under test failed to kill does not outlive the test
func readPidKillOnCleanup(t *testing.T, path string) int {
	t.Helper()

	pid := readPid(t, path)

	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill %d: %v", pid, err)
		}
	})

	return pid
}

func requireProcessDies(t *testing.T, pid int) {
	t.Helper()

	require.Eventually(t, func() bool {
		return !processAlive(pid)
	}, waitTimeout, pollInterval, "process %d is alive", pid)
}

// processAlive tells a running process from a gone or a zombie one, signal 0
// succeeds for a zombie that its parent has not reaped yet
func processAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return false
	}

	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		// without procfs (darwin) the signal is the answer, launchd reaps zombies
		_, procErr := os.Stat("/proc/self/stat")

		return procErr != nil
	}

	// the state follows the command name, which is in parentheses and may hold spaces
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))

	return len(fields) > 0 && fields[0] != zombieState
}
