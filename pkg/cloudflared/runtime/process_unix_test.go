//go:build !windows

package runtime

import (
	"io"
	"net"
	"os/exec"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfigureChildProcessStartsNewSession(t *testing.T) {
	t.Parallel()

	cmd := exec.Command("cloudflared")
	configureChildProcess(cmd)

	require.NotNil(t, cmd.SysProcAttr)
	require.True(t, cmd.SysProcAttr.Setsid)
}

func TestSupervisorKeepsMetricsPortBoundThroughLaunch(t *testing.T) {
	t.Parallel()

	supervisor, _ := newTestSupervisor(t, io.Discard, "test-token", "--helper-mode", "ready")
	newCommand := supervisor.newCommand
	supervisor.newCommand = func(path string, args ...string) *exec.Cmd {
		// Race a second companion at the exact point between choosing the
		// address and starting the first child.
		competitor, err := net.Listen("tcp", helperArgValue(args, "--metrics"))
		if err == nil {
			_ = competitor.Close()
			t.Fatal("another listener claimed the metrics port before child startup")
		}
		require.ErrorIs(t, err, syscall.EADDRINUSE)
		return newCommand(path, args...)
	}

	require.NoError(t, startTestSupervisor(supervisor))
}
