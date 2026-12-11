package flow

import "github.com/pixality-inc/golang-core/cli"

type Option = func(flowEngine *Impl)

func WithLogFiles(logsDir string, logFilePrefix string) Option {
	return func(flowEngine *Impl) {
		flowEngine.logsDir = &logsDir
		flowEngine.logFilePrefix = &logFilePrefix
	}
}

// WithCommandOptions adds the options to the command of every command action,
// before the options of the action itself
func WithCommandOptions(options ...cli.Option) Option {
	return func(flowEngine *Impl) {
		flowEngine.commandOptions = append(flowEngine.commandOptions, options...)
	}
}
