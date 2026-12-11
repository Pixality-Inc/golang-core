package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/pixality-inc/golang-core/logger"
	"github.com/pixality-inc/golang-core/timetrack"
)

var (
	ErrExec     = errors.New("exec command")
	ErrExitCode = errors.New("exit code")
)

type Cli interface {
	Path() string

	Exec(ctx context.Context, args []string, options ...Option) (Result, error)
}

type Impl struct {
	log      logger.Loggable
	toolPath string
}

func New(
	log logger.Loggable,
	toolPath string,
) *Impl {
	return &Impl{
		log:      log,
		toolPath: toolPath,
	}
}

func (c *Impl) Path() string {
	return c.toolPath
}

func (c *Impl) Exec(ctx context.Context, args []string, options ...Option) (Result, error) {
	cmdTimeTracker := timetrack.New(ctx)

	log := c.log.GetLogger(ctx)

	baseLogger := func(isSuccess bool, exitCode int, stdout []byte, stderr []byte) logger.Logger {
		cmdTimeTracker.Finish()

		fields := map[string]any{
			"logger":         "cmd",
			"exit_code":      exitCode,
			"success":        isSuccess,
			"args_count":     len(args),
			"execution_time": cmdTimeTracker.Duration().Milliseconds(),
		}

		if len(stderr) > 0 {
			fields["stderr"] = string(stderr)
			fields["stderr_len"] = len(stderr)
		}

		if len(stdout) > 0 {
			fields["stdout_len"] = len(stdout)
		}

		return log.WithFields(fields)
	}

	request := NewRequest()

	for _, option := range options {
		option(request)
	}

	cmd := c.buildCommand(ctx, request, args)

	command := cmd.String()

	exitCode, stdout, stderr, err := ExecCommand(cmd, true)

	if request.processGroupStop != nil {
		killProcessGroup(log, cmd)

		// the command exited with 0, but a child it left in the group held the
		// output pipes past the grace: the pipes are closed and the child is killed
		// with the group above, the command itself succeeded. a cancellation that
		// comes after the command exited does not signal the group, os/exec only
		// waits for the pipes then, so it ends the same way
		if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
			log.WithFields(map[string]any{
				"logger": "cmd",
				"grace":  cmd.WaitDelay.String(),
			}).Warnf("command exited, its group held the pipes past the grace, closed them: %s", command)

			exitCode = 0
			err = nil
		}
	}

	var exitErr *exec.ExitError

	switch {
	case err != nil && !errors.As(err, &exitErr):
		err = errors.Join(ErrExec, err)

	case exitCode != 0:
		if len(stderr) > 0 {
			err = fmt.Errorf("%w: %d: %s", ErrExitCode, exitCode, stderr)
		} else {
			err = fmt.Errorf("%w: %d", ErrExitCode, exitCode)
		}

	default:
		err = nil
	}

	result := NewResult(exitCode, stdout, stderr)

	if err != nil || exitCode != 0 {
		baseLogger(false, exitCode, stdout, stderr).WithError(err).Error(ctx, command)

		return result, err
	}

	baseLogger(true, exitCode, stdout, stderr).Debug(command)

	return result, nil
}

func (c *Impl) buildCommand(ctx context.Context, request *Request, args []string) *exec.Cmd {
	// #nosec G204
	cmd := exec.CommandContext(
		ctx,
		c.toolPath,
		args...,
	)

	if request.workDir != "" {
		cmd.Dir = request.workDir
	}

	if len(request.envs) > 0 {
		envs := make([]string, 0, len(request.envs))

		for k, v := range request.envs {
			envs = append(envs, fmt.Sprintf("%s=%s", k, v))
		}

		cmd.Env = append(os.Environ(), envs...)
	}

	if request.stdout != nil {
		cmd.Stdout = request.stdout
	}

	if request.stderr != nil {
		cmd.Stderr = request.stderr
	}

	if request.processGroupStop != nil {
		setProcessGroupStop(cmd, *request.processGroupStop)
	}

	return cmd
}
