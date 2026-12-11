//go:build unix

package cli

import (
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pixality-inc/golang-core/logger"
)

func TestImpl_buildCommand_ProcessGroupStop(t *testing.T) {
	t.Parallel()

	const grace = 42 * time.Second

	impl := New(logger.NewLoggableImpl(nil), "/bin/sh")

	t.Run("without_option", func(t *testing.T) {
		t.Parallel()

		cmd := impl.buildCommand(t.Context(), NewRequest(), nil)

		require.Nil(t, cmd.SysProcAttr)
		require.Zero(t, cmd.WaitDelay)
		// the default cancel of exec.CommandContext, which kills the process only
		require.NotNil(t, cmd.Cancel)
	})

	t.Run("with_option", func(t *testing.T) {
		t.Parallel()

		request := NewRequest()

		WithProcessGroupStop(syscall.SIGINT, grace)(request)

		cmd := impl.buildCommand(t.Context(), request, nil)

		require.NotNil(t, cmd.SysProcAttr)
		require.True(t, cmd.SysProcAttr.Setpgid)
		require.Equal(t, grace, cmd.WaitDelay)
		require.NotNil(t, cmd.Cancel)
	})

	for _, noGrace := range []time.Duration{0, -time.Second} {
		t.Run("no_grace_"+noGrace.String(), func(t *testing.T) {
			t.Parallel()

			request := NewRequest()

			WithProcessGroupStop(syscall.SIGINT, noGrace)(request)

			cmd := impl.buildCommand(t.Context(), request, nil)

			require.NotNil(t, cmd.SysProcAttr)
			require.True(t, cmd.SysProcAttr.Setpgid)
			// a zero WaitDelay would let a child holding the pipes stall the call
			require.Equal(t, noGraceWaitDelay, cmd.WaitDelay)
			require.NotNil(t, cmd.Cancel)
		})
	}
}
