package fx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"github.com/openai/tunnel-client/pkg/controlplane"
	"github.com/openai/tunnel-client/pkg/controlplane/internal"
	"github.com/openai/tunnel-client/pkg/runtimeconfig"
)

func TestStartupUpgradeGuidance(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, upgrade string
		enforce       bool
		status        int
		level, action string
	}{
		{"recommended", "recommended", false, 200, "WARN", "continue"},
		{"required by default", "required", false, 200, "ERROR", "continue"},
		{"recommended with enforcement", "recommended", true, 200, "WARN", "continue"},
		{"required with enforcement", "required", true, 200, "ERROR", "exit"},
		{"legacy service", "", true, 200, "", ""},
		{"unknown guidance", "future-policy", true, 200, "", ""},
		{"metadata unavailable", "", true, 503, "", ""},
		{"metadata timeout", "", true, 0, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v1/tunnels/test-tunnel", func(w http.ResponseWriter, r *http.Request) {
				if tt.status == 0 {
					<-r.Context().Done()
					return
				}
				w.WriteHeader(tt.status)
				if tt.upgrade == "" {
					_, _ = io.WriteString(w, `{"id":"test-tunnel"}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"id":"test-tunnel","client_release":{"current":{"version":"0.0.10","released_at":"2026-07-02T18:28:29Z"},"latest_stable":{"version":"0.0.21","released_at":"2026-11-14T18:25:22Z"},"upgrade":%q}}`, tt.upgrade)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			baseURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			cfg := &runtimeconfig.ControlPlaneConfig{
				BaseURL: baseURL, TunnelID: "test-tunnel", APIKey: "test-key", ExitOnRequiredUpgrade: tt.enforce,
			}
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			client, err := internal.NewTunnelServiceClient(t.Context(), cfg, nil, logger, &runtimeconfig.LoggingConfig{}, provider)
			require.NoError(t, err)
			state := controlplane.NewMetadataState()
			poller := &recordingPoller{started: make(chan struct{})}
			app := fxtest.New(t, fx.Supply(cfg, provider, logger, client, state),
				fx.Supply(fx.Annotate(poller, fx.As(new(internal.Poller)))), fx.Invoke(runMetadataFetch, runPoller))
			stopApp := sync.OnceFunc(app.RequireStop)
			t.Cleanup(stopApp)

			startCtx := t.Context()
			if tt.status == 0 {
				var cancel context.CancelFunc
				startCtx, cancel = context.WithTimeout(startCtx, 2*time.Second)
				defer cancel()
			}
			err = app.Start(startCtx)
			if tt.action == "exit" {
				require.ErrorContains(t, err, "upgrade required")
				select {
				case <-poller.started:
					t.Fatal("poller started despite required upgrade")
				default:
				}
			} else {
				require.NoError(t, err)
				select {
				case <-poller.started:
				case <-time.After(5 * time.Second):
					t.Fatal("startup did not begin polling")
				}
				_, _, done := state.Wait(5 * time.Second)
				require.True(t, done, "metadata fetch did not complete")
			}
			stopApp()

			const upgradeMessage = `msg="tunnel-client upgrade `
			if tt.action == "" {
				require.NotContains(t, logs.String(), upgradeMessage)
			} else {
				require.Equal(t, 1, strings.Count(logs.String(), upgradeMessage))
				require.Contains(t, logs.String(), fmt.Sprintf(`level=%s msg="tunnel-client upgrade %s"`, tt.level, tt.upgrade))
				for _, attr := range []string{"upgrade=" + tt.upgrade, "action=" + tt.action,
					"current_version=0.0.10", "current_released_at=2026-07-02T18:28:29Z",
					"latest_stable_version=0.0.21", "latest_stable_released_at=2026-11-14T18:25:22Z",
				} {
					require.Contains(t, logs.String(), attr)
				}
			}
			checkStartupUpgradeCounter(t, reader, tt.upgrade, tt.action)
		})
	}
}

func checkStartupUpgradeCounter(t *testing.T, reader *sdkmetric.ManualReader, upgrade, action string) {
	t.Helper()
	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &data))
	var points []metricdata.DataPoint[int64]
	for _, scope := range data.ScopeMetrics {
		for _, instrument := range scope.Metrics {
			if instrument.Name == "tunnel_client_upgrade_guidance" {
				sum, ok := instrument.Data.(metricdata.Sum[int64])
				require.True(t, ok && sum.IsMonotonic, "upgrade guidance must be a counter")
				points = append(points, sum.DataPoints...)
			}
		}
	}
	if action == "" {
		require.Empty(t, points)
		return
	}
	require.Len(t, points, 1)
	require.EqualValues(t, 1, points[0].Value)
	require.Equal(t, attribute.NewSet(attribute.String("upgrade", upgrade), attribute.String("action", action)), points[0].Attributes)
}
