package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/openai/tunnel-client/pkg/tlsconfig"
)

func TestTLSHandshakeObservation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		minimum, warn   uint16
		denied, warning bool
	}{
		{"default", 0, 0, false, false},
		{"audit", 0, tls.VersionTLS13, false, true},
		{"threshold met", tls.VersionTLS12, tls.VersionTLS12, false, false},
		{"enforced", tls.VersionTLS13, tls.VersionTLS13, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests, hooks atomic.Int32
			s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			s.Config.ErrorLog = slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), slog.LevelError)
			s.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
			s.StartTLS()
			defer s.Close()
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })
			var logs bytes.Buffer
			policy := tlsconfig.Policy{MinVersion: tc.minimum, WarnBelow: tc.warn}
			rt, err := ApplyTLSPolicy(s.Client().Transport, policy, false)
			require.NoError(t, err)
			client := &http.Client{Transport: ObserveTLS(rt, policy, "mcp", slog.New(slog.NewTextHandler(&logs, nil)), mp)}
			defer client.CloseIdleConnections()
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{TLSHandshakeDone: func(tls.ConnectionState, error) { hooks.Add(1) }})
			// Three requests use two connections when successful. Each rejection
			// requires a fresh handshake, independent of warning deduplication.
			for i := range 3 {
				if i == 2 {
					client.CloseIdleConnections()
				}
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/private?secret=redact", nil)
				require.NoError(t, err)
				resp, err := client.Do(req)
				if tc.denied {
					require.Error(t, err)
					require.Nil(t, resp)
					require.Equal(t, "protocol_version", TLSFailureReason(err))
				} else {
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
					require.Equal(t, tls.VersionTLS12, int(resp.TLS.Version))
				}
			}
			var rm metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(ctx, &rm))
			require.Len(t, rm.ScopeMetrics, 1)
			metrics := rm.ScopeMetrics[0].Metrics
			require.Len(t, metrics, 1)
			sum := metrics[0].Data.(metricdata.Sum[int64])
			require.Len(t, sum.DataPoints, 1)
			point := sum.DataPoints[0]
			attrs := point.Attributes
			if tc.denied {
				require.Zero(t, requests.Load())
				require.Equal(t, "tunnel_client_tls_handshake_failures", metrics[0].Name)
				require.EqualValues(t, 3, point.Value)
				require.Equal(t, 3, attrs.Len())
				reason, _ := attrs.Value("reason")
				require.Equal(t, "protocol_version", reason.AsString())
				minimum, _ := attrs.Value("min_version")
				require.Equal(t, "1.3", minimum.AsString())
			} else {
				require.EqualValues(t, 3, requests.Load())
				require.Equal(t, "tunnel_client_tls_handshakes", metrics[0].Name)
				require.EqualValues(t, 2, point.Value)
				require.Equal(t, 2, attrs.Len())
				version, _ := attrs.Value("version")
				require.Equal(t, "1.2", version.AsString())
			}
			scope, _ := attrs.Value("scope")
			require.Equal(t, "mcp", scope.AsString())
			require.EqualValues(t, point.Value, hooks.Load())
			if tc.warning {
				require.Equal(t, 1, strings.Count(logs.String(), "level=WARN"))
				require.Contains(t, logs.String(), "negotiated=1.2")
				require.NotContains(t, logs.String(), "private")
				require.NotContains(t, logs.String(), s.Listener.Addr().String())
			} else {
				require.Empty(t, logs.String())
			}
		})
	}
}

func TestTLSMinimumRejectsPlaintextBeforeDispatch(t *testing.T) {
	t.Parallel()
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("plaintext request reached the server")
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.RedirectHandler(plain.URL, http.StatusFound))
	defer secure.Close()
	policy := tlsconfig.Policy{MinVersion: tls.VersionTLS13, RequireTLSProxy: true}
	rt, err := ApplyTLSPolicy(secure.Client().Transport, policy, false)
	require.NoError(t, err)
	client := &http.Client{Transport: rt}
	defer client.CloseIdleConnections()
	for _, target := range []string{plain.URL, secure.URL} {
		_, err := client.Get(target)
		require.ErrorContains(t, err, "HTTPS destination")
	}
	proxyURL, err := url.Parse(plain.URL)
	require.NoError(t, err)
	rt, err = ApplyTLSPolicy(&http.Transport{Proxy: http.ProxyURL(proxyURL)}, policy, false)
	require.NoError(t, err)
	_, err = (&http.Client{Transport: rt}).Get(secure.URL)
	require.ErrorContains(t, err, "HTTPS proxy")
}

func TestTLSMinimumPreservesExistingRestrictions(t *testing.T) {
	t.Parallel()
	base := &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13}}
	policy := tlsconfig.Policy{MinVersion: tls.VersionTLS12}
	rt, err := ApplyTLSPolicy(base, policy, false)
	require.NoError(t, err)
	cfg := rt.(*http.Transport).TLSClientConfig
	require.NotSame(t, base.TLSClientConfig, cfg)
	require.EqualValues(t, tls.VersionTLS13, cfg.MinVersion)
	require.Zero(t, cfg.MaxVersion)
	_, err = ApplyTLSPolicy(&http.Transport{TLSClientConfig: &tls.Config{MaxVersion: tls.VersionTLS12}}, tlsconfig.Policy{MinVersion: tls.VersionTLS13}, false)
	require.ErrorContains(t, err, "maximum")
	_, err = ApplyTLSPolicy(&http.Transport{DialTLSContext: (&tls.Dialer{}).DialContext}, policy, false)
	require.ErrorContains(t, err, "custom TLS dialer")
}

func TestTLSFailureReasons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want string
	}{
		{tls.AlertError(70), "protocol_version"},
		{&tls.CertificateVerificationError{Err: errors.New("untrusted")}, "certificate"},
		{context.Canceled, "canceled"},
		{context.DeadlineExceeded, "timeout"},
		{io.EOF, "other"},
		{errors.New("unrelated protocol version error"), "other"},
	} {
		require.Equal(t, tc.want, TLSFailureReason(tc.err))
	}
}
