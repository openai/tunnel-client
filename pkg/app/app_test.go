package app

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.uber.org/fx"

	"github.com/openai/tunnel-client/pkg/config"
	"github.com/openai/tunnel-client/pkg/runtimeapp"
	"github.com/openai/tunnel-client/pkg/runtimeconfig"
)

func TestRuntimeDiscoveryIsLocalOnly(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	registerLocalDiscovery(mux, &config.Config{
		AdminUI:      config.AdminUIConfig{Enabled: true, BasePath: "/tools/tunnel", AllowRemote: true},
		ControlPlane: config.ControlPlaneConfig{TunnelID: "tunnel_123"},
	})
	for _, tc := range []struct {
		peer, host string
		wantStatus int
		wantPath   string
	}{
		{"127.0.0.1:1234", "localhost", http.StatusNoContent, "/tools/tunnel/ui"},
		{"127.0.0.1:1234", "other.example", http.StatusForbidden, ""},
		{"192.0.2.1:1234", "localhost", http.StatusForbidden, ""},
	} {
		req := httptest.NewRequest(http.MethodHead, "http://"+tc.host+config.LocalDiscoveryPath, nil)
		req.RemoteAddr = tc.peer
		resp := httptest.NewRecorder()
		mux.ServeHTTP(resp, req)
		if tc.wantStatus == http.StatusForbidden && resp.Header().Get(config.TunnelFingerprintHeader) != "" {
			t.Fatal("denied discovery returned a fingerprint")
		}
		if got := resp.Header().Get("Content-Location"); resp.Code != tc.wantStatus || got != tc.wantPath {
			t.Errorf("peer %q Host %q got %d %q, want %d %q", tc.peer, tc.host, resp.Code, got, tc.wantStatus, tc.wantPath)
		}
	}
}

func TestCloudflaredStartTimeoutIncludesManagedRuntimeFetchBudget(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		ControlPlane: config.ControlPlaneConfig{
			PollTimeout:           2 * time.Second,
			PollDeadlineGuardrail: time.Second,
		},
		Cloudflared: config.CloudflaredConfig{
			Managed:      true,
			ReadyTimeout: 7 * time.Second,
		},
	}

	got := cloudflaredStartTimeout(cfg)
	want := fx.DefaultTimeout + 7*time.Second + 3*time.Second
	if got != want {
		t.Fatalf("expected managed startup timeout %s, got %s", want, got)
	}
	cfg.ControlPlane.ExitOnRequiredUpgrade = true
	if got := cloudflaredStartTimeout(cfg); got != want+2*time.Second {
		t.Fatalf("expected a capped upgrade check in addition to the full managed-token budget, got %s", got)
	}
}

func TestOptionsDeriveTracingWithoutMutatingCallerConfig(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, full := range []bool{false, true} {
			env := map[string]string{
				"CONTROL_PLANE_TUNNEL_ID": "tunnel_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				"CONTROL_PLANE_API_KEY":   "synthetic-key", "MCP_COMMAND": "echo",
			}
			lookup := func(name string) (string, bool) { value, exists := env[name]; return value, exists }
			var originalControlPlane *runtimeconfig.ControlPlaneConfig
			var originalMCP *runtimeconfig.MCPConfig
			var suppliedControlPlane *runtimeconfig.ControlPlaneConfig
			var suppliedMCP *runtimeconfig.MCPConfig
			provider := sdkmetric.NewMeterProvider()
			t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
			opts := []fx.Option{
				fx.NopLogger, fx.Replace(provider),
				fx.Provide(func() io.Writer { return io.Discard }),
				fx.Populate(&suppliedControlPlane, &suppliedMCP),
			}
			var app *fx.App
			if full {
				cfg, err := config.Load(nil, lookup)
				if err != nil {
					t.Fatal(err)
				}
				cfg.Tracing = config.TracingConfig{Enabled: enabled, File: "unused.jsonl"}
				cfg.ControlPlane.TraceContextEnabled = !enabled
				cfg.MCP.TraceContextEnabled = !enabled
				originalControlPlane, originalMCP = &cfg.ControlPlane, &cfg.MCP
				app = NewWithRuntime(cfg, RuntimeOptions{DisableHealthAdmin: true}, opts...)
			} else {
				cfg, err := runtimeconfig.Load(nil, runtimeconfig.FlavorRuntime, lookup)
				if err != nil {
					t.Fatal(err)
				}
				cfg.Tracing = runtimeconfig.TracingConfig{Enabled: enabled, File: "unused.jsonl"}
				cfg.ControlPlane.TraceContextEnabled = !enabled
				cfg.MCP.TraceContextEnabled = !enabled
				originalControlPlane, originalMCP = &cfg.ControlPlane, &cfg.MCP
				app = runtimeapp.New(cfg, opts...)
			}
			if err := app.Err(); err != nil {
				t.Fatal(err)
			}
			if suppliedControlPlane.TraceContextEnabled != enabled || suppliedMCP.TraceContextEnabled != enabled {
				t.Fatalf("full=%v enabled=%v: derived configuration disagrees", full, enabled)
			}
			if originalControlPlane.TraceContextEnabled == enabled || originalMCP.TraceContextEnabled == enabled {
				t.Fatal("caller configuration was mutated")
			}
		}
	}
}

func TestCloudflaredStartTimeoutSkipsFetchBudgetForStaticToken(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		ControlPlane: config.ControlPlaneConfig{
			PollTimeout:           2 * time.Second,
			PollDeadlineGuardrail: time.Second,
		},
		Cloudflared: config.CloudflaredConfig{
			Token:        "configured-token",
			Managed:      true,
			ReadyTimeout: 7 * time.Second,
		},
	}

	got := cloudflaredStartTimeout(cfg)
	want := fx.DefaultTimeout + 7*time.Second
	if got != want {
		t.Fatalf("expected static-token startup timeout %s, got %s", want, got)
	}
	cfg.ControlPlane.ExitOnRequiredUpgrade = true
	if got := cloudflaredStartTimeout(cfg); got != want+2*time.Second {
		t.Fatalf("expected only the capped upgrade-check allowance for a static token, got %s", got)
	}
}

func TestRuntimeUpgradeCheckStartupTimeout(t *testing.T) {
	cfg, err := runtimeconfig.Load([]string{
		"--control-plane.tunnel-id=tunnel_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--mcp.command=echo",
	}, runtimeconfig.FlavorRuntime, func(key string) (string, bool) {
		if key == "CONTROL_PLANE_API_KEY" {
			return "test-key", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg.ControlPlane.PollTimeout = 2 * time.Second
	cfg.ControlPlane.PollDeadlineGuardrail = time.Second
	for _, tc := range []struct {
		enforce bool
		want    time.Duration
	}{
		{false, fx.DefaultTimeout},
		{true, fx.DefaultTimeout + 2*time.Second},
	} {
		cfg.ControlPlane.ExitOnRequiredUpgrade = tc.enforce
		provider := sdkmetric.NewMeterProvider()
		t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
		app := runtimeapp.New(cfg, fx.NopLogger, fx.Replace(provider))
		if err := app.Err(); err != nil {
			t.Fatal(err)
		}
		if got := app.StartTimeout(); got != tc.want {
			t.Errorf("enforce=%t: got startup timeout %s, want %s", tc.enforce, got, tc.want)
		}
	}
}
