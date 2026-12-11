//go:build !unix

package cli

import (
	"os/exec"

	"github.com/pixality-inc/golang-core/logger"
)

// setProcessGroupStop does nothing: there are no process groups to signal, the
// command runs as without WithProcessGroupStop
func setProcessGroupStop(_ *exec.Cmd, _ processGroupStop) {}

// killProcessGroup does nothing, see setProcessGroupStop
func killProcessGroup(_ logger.Logger, _ *exec.Cmd) {}
