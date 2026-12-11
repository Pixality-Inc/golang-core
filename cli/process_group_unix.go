//go:build unix

package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/pixality-inc/golang-core/logger"
)

// noGraceWaitDelay is how long a command run with WithProcessGroupStop and no
// grace may hold the output pipes after it exits or is killed. it leaves the
// copying of the output time to finish, but does not let a child outside the
// group stall the call
const noGraceWaitDelay = time.Second

func setProcessGroupStop(cmd *exec.Cmd, stop processGroupStop) {
	signal, waitDelay := stop.signal, stop.grace

	if waitDelay <= 0 {
		signal, waitDelay = syscall.SIGKILL, noGraceWaitDelay
	}

	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	cmd.Cancel = func() error {
		return signalProcessGroup(cmd.Process.Pid, signal)
	}

	cmd.WaitDelay = waitDelay
}

// killProcessGroup kills what is left of the group of a finished command. the
// group outlives its leader while any child stays in it
func killProcessGroup(log logger.Logger, cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}

	err := signalProcessGroup(cmd.Process.Pid, syscall.SIGKILL)
	if err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.WithError(err).Warnf("kill process group %d", cmd.Process.Pid)
	}
}

// signalProcessGroup sends the signal to the process group led by pid. a group
// that is gone reads as os.ErrProcessDone, as exec.Cmd.Cancel expects
func signalProcessGroup(pid int, signal syscall.Signal) error {
	err := syscall.Kill(-pid, signal)

	switch {
	case errors.Is(err, syscall.ESRCH):
		return os.ErrProcessDone

	case err != nil:
		return fmt.Errorf("signal %s to process group %d: %w", signal, pid, err)

	default:
		return nil
	}
}
