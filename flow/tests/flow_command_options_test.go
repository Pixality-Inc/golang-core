//go:build unix

package tests

import (
	"bytes"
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
	"github.com/pixality-inc/golang-core/flow"
)

const (
	commandOptionsStopGrace    = 30 * time.Second
	commandOptionsWaitTimeout  = 10 * time.Second
	commandOptionsPollInterval = 20 * time.Millisecond
	// leaves a child in the group of the command, the pid goes to $1
	commandOptionsScript = `sleep 1000 >/dev/null 2>&1 & echo $! > "$1"`
	zombieState          = "Z"
)

func TestFlow_WithCommandOptions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		options      []flow.Option
		wantChildDie bool
	}{
		{
			name:         "process_group_stop",
			options:      []flow.Option{flow.WithCommandOptions(cli.WithProcessGroupStop(syscall.SIGINT, commandOptionsStopGrace))},
			wantChildDie: true,
		},
		{
			name:         "no_options",
			options:      nil,
			wantChildDie: false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			childPidFile := filepath.Join(t.TempDir(), "child.pid")

			flowEngine := flow.New(
				&flow.Config{
					Actions: []flow.Action{
						flow.NewAction("test").WithCommand("sh", "-c", commandOptionsScript, "sh", childPidFile),
					},
				},
				nil,
				nil,
				nil,
				nil,
				testCase.options...,
			)

			_, runErr := flowEngine.Run(t.Context(), flow.NewEnv("", make(map[string]any)))

			buf, err := os.ReadFile(childPidFile) //nolint:gosec // a file of the test
			require.NoError(t, err)

			childPid, err := strconv.Atoi(strings.TrimSpace(string(buf)))
			require.NoError(t, err)

			t.Cleanup(func() {
				if err := syscall.Kill(childPid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					t.Errorf("kill child %d: %v", childPid, err)
				}
			})

			require.NoError(t, runErr)

			if testCase.wantChildDie {
				require.Eventually(t, func() bool {
					return !processAlive(childPid)
				}, commandOptionsWaitTimeout, commandOptionsPollInterval)

				return
			}

			require.True(t, processAlive(childPid))
		})
	}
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
