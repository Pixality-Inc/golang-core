package cli

import (
	"io"
	"maps"
	"syscall"
	"time"
)

type Option = func(request *Request)

func WithWorkDir(workDir string) Option {
	return func(request *Request) {
		request.workDir = workDir
	}
}

func WithStdout(stdout io.Writer) Option {
	return func(request *Request) {
		request.stdout = stdout
	}
}

func WithStderr(stderr io.Writer) Option {
	return func(request *Request) {
		request.stderr = stderr
	}
}

func WithEnv(name string, value string) Option {
	return func(request *Request) {
		request.envs[name] = value
	}
}

func WithEnvs(envs map[string]string) Option {
	return func(request *Request) {
		maps.Copy(request.envs, envs)
	}
}

// WithProcessGroupStop runs the command in a process group of its own. when the
// context is done the group gets stopSignal, and after grace the command itself
// is killed and its output pipes are closed, so a child holding them can not
// stall the call. the group is killed once the command returns, whatever the
// result, so the children it left in the group do not outlive it. children that
// moved to another group or session are not touched.
//
// a command that exits with 0 succeeds even if a child it left in the group
// holds the output pipes past grace: the pipes are closed, the child is killed
// with the group, and the output written before is returned. the same holds
// when the context is done after the command exited while a child holds the
// pipes: the stop signal is not sent, the group gets SIGKILL once the grace is
// over, and the call succeeds.
//
// a grace <= 0 means no grace: when the context is done the group gets SIGKILL
// instead of stopSignal, and the output pipes are closed one second after the
// command exits (noGraceWaitDelay).
//
// the option works on unix only. elsewhere there are no process groups and it
// is ignored: the command runs and is canceled as without the option.
func WithProcessGroupStop(stopSignal syscall.Signal, grace time.Duration) Option {
	return func(request *Request) {
		request.processGroupStop = &processGroupStop{
			signal: stopSignal,
			grace:  grace,
		}
	}
}
