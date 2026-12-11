package cli

import (
	"io"
	"syscall"
	"time"
)

type processGroupStop struct {
	signal syscall.Signal
	grace  time.Duration
}

type Request struct {
	workDir          string
	stdout           io.Writer
	stderr           io.Writer
	envs             map[string]string
	processGroupStop *processGroupStop
}

func NewRequest() *Request {
	return &Request{
		workDir:          "",
		envs:             make(map[string]string),
		processGroupStop: nil,
	}
}
