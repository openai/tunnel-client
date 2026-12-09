package app

import (
	"errors"
	"net/http"
	"time"

	"go.uber.org/fx"

	"github.com/openai/tunnel-client/pkg/adminui"
	"github.com/openai/tunnel-client/pkg/cloudflared"
	cloudflaredruntime "github.com/openai/tunnel-client/pkg/cloudflared/runtime"
	"github.com/openai/tunnel-client/pkg/config"
	controlplane "github.com/openai/tunnel-client/pkg/controlplane/fx"
	"github.com/openai/tunnel-client/pkg/dispatcher"
	"github.com/openai/tunnel-client/pkg/harpoon"
	"github.com/openai/tunnel-client/pkg/health"
	"github.com/openai/tunnel-client/pkg/httpguard"
	"github.com/openai/tunnel-client/pkg/log"
	"github.com/openai/tunnel-client/pkg/mcpclient"
	"github.com/openai/tunnel-client/pkg/metrics"
	"github.com/openai/tunnel-client/pkg/oauth"
	"github.com/openai/tunnel-client/pkg/process"
	"github.com/openai/tunnel-client/pkg/proxyhealth"
	"github.com/openai/tunnel-client/pkg/tlsconfig"
	"github.com/openai/tunnel-client/pkg/tracing"
)

// RuntimeOptions controls optional app surfaces for embedders.
type RuntimeOptions struct {
	// DisableHealthAdmin omits the local health/admin HTTP listener. The normal
	// tunnel-client binary should leave this false; local test embedders can set
	// it when they only need the control-plane poller and MCP dispatcher.
	DisableHealthAdmin bool
}

// Options returns the Fx options required to wire the tunnel-client services.
// Additional Fx options can be provided to customize the runtime.
func Options(cfg *config.Config, opts ...fx.Option) []fx.Option {
	return OptionsWithRuntime(cfg, RuntimeOptions{}, opts...)
}

// OptionsWithRuntime returns the Fx options required to wire the tunnel-client
// services with explicit runtime surface controls.
func OptionsWithRuntime(cfg *config.Config, runtime RuntimeOptions, opts ...fx.Option) []fx.Option {
	if cfg == nil {
		return append([]fx.Option{fx.Error(errors.New("tunnel-client config is nil"))}, opts...)
	}
	resolved := *cfg
	cfg = &resolved
	cfg.ControlPlane.TraceContextEnabled = cfg.Tracing.Enabled
	cfg.MCP.TraceContextEnabled = cfg.Tracing.Enabled

	base := []fx.Option{
		fx.Supply(
			cfg,
			&cfg.ControlPlane,
			&cfg.Logging,
			&cfg.Tracing,
			&cfg.Health,
			&cfg.Process,
			&cfg.Cloudflared,
			&cfg.MCP,
			&cfg.AdminUI,
			&cfg.Harpoon,
			&cfg.ProxyHealth,
		),
		fx.Provide(func() *tlsconfig.Bundle { return cfg.TLS }),
		log.Module,
		tracing.Module,
		dispatcher.Module,
		controlplane.Module,
		harpoon.Module,
		mcpclient.Module,
		metrics.MetricModule,
		oauth.Module,
		process.Module,
		proxyhealth.Module,
		fx.Invoke(tlsconfig.LogTrustReport),
		fx.StartTimeout(cloudflaredStartTimeout(cfg)),
	}

	if runtime.DisableHealthAdmin {
		base = append(base, disabledHealthAdminModule)
	} else {
		base = append(base,
			health.HealthMuxModule,
			fx.Invoke(fx.Annotate(registerLocalDiscovery, fx.ParamTags(`name:"admin_mux"`))),
			adminui.Options(cfg.AdminUI.Enabled),
			fx.Invoke(func(health.Service) {}),
		)
	}

	// Register cloudflared after the health/admin hooks so /healthz stays
	// available while its intentionally blocking readiness wait is pending.
	base = append(base, cloudflared.Module)

	return append(base, opts...)
}

// Managed recovery needs to identify the daemon even when its UI is off.
// Keep discovery separate from the remotely accessible liveness probes.
func registerLocalDiscovery(mux *http.ServeMux, cfg *config.Config) {
	fingerprint := config.TunnelFingerprint(cfg.ControlPlane.TunnelID.String())
	mux.Handle("HEAD "+config.LocalDiscoveryPath, httpguard.LocalOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set(config.TunnelFingerprintHeader, fingerprint)
		if cfg.AdminUI.Enabled {
			w.Header().Set("Content-Location", cfg.AdminUI.BasePath+"/ui")
		}
		w.WriteHeader(http.StatusNoContent)
	}), "runtime discovery requires a local connection"))
}

func cloudflaredStartTimeout(cfg *config.Config) time.Duration {
	if cfg == nil {
		return fx.DefaultTimeout
	}
	return cloudflaredruntime.StartupTimeout(fx.DefaultTimeout, cfg.Cloudflared, cfg.ControlPlane)
}

// New constructs a tunnel-client Fx app using the shared wiring plus any extra options.
func New(cfg *config.Config, opts ...fx.Option) *fx.App {
	return fx.New(Options(cfg, opts...)...)
}

// NewWithRuntime constructs a tunnel-client Fx app with explicit runtime
// surface controls plus any extra options.
func NewWithRuntime(cfg *config.Config, runtime RuntimeOptions, opts ...fx.Option) *fx.App {
	return fx.New(OptionsWithRuntime(cfg, runtime, opts...)...)
}

var disabledHealthAdminModule = fx.Module(
	"disabled_health_admin",
	fx.Provide(
		fx.Annotate(
			func() *http.ServeMux { return http.NewServeMux() },
			fx.ResultTags(`name:"admin_mux"`),
		),
		func() health.Service { return disabledHealthService{} },
	),
)

type disabledHealthService struct{}

func (disabledHealthService) Addr(time.Duration) (string, error) {
	return "", errors.New("tunnel-client health/admin listener disabled")
}
