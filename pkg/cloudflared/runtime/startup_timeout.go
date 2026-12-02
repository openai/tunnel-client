package runtime

import (
	"strings"
	"time"

	"github.com/openai/tunnel-client/pkg/runtimeconfig"
)

// StartupTimeout adds separate allowances for the blocking upgrade check,
// cloudflared readiness, and fetching a managed token when needed.
func StartupTimeout(
	base time.Duration,
	cloudflared runtimeconfig.CloudflaredSettings,
	controlPlane runtimeconfig.ControlPlaneConfig,
) time.Duration {
	timeout := addStartupTimeout(base, controlPlane.StartupUpgradeCheckTimeout())
	if !cloudflared.Enabled() || cloudflared.ReadyTimeout <= 0 {
		return timeout
	}

	timeout = addStartupTimeout(timeout, cloudflared.ReadyTimeout)
	if cloudflared.Managed && strings.TrimSpace(cloudflared.Token) == "" {
		timeout = addStartupTimeout(timeout, controlPlane.PollDeadlineTimeoutOrDefault())
	}
	return timeout
}

func addStartupTimeout(base, extra time.Duration) time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	if extra <= 0 {
		return base
	}
	if base >= maxDuration-extra {
		return maxDuration
	}
	return base + extra
}
