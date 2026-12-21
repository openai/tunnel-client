package runtimeharpoon

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/openai/tunnel-client/pkg/runtimeconfig"
	"github.com/openai/tunnel-client/pkg/tlsconfig"
)

func TestHarpoonTLSMinimumCoversDiscoveredTargetsRedirectsAndTemplates(t *testing.T) {
	t.Parallel()

	var targetCalls, redirectCalls atomic.Int32
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetCalls.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	target.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	target.StartTLS()
	t.Cleanup(target.Close)
	redirector := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectCalls.Add(1)
		http.Redirect(w, r, target.URL+"/token", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	template := templateTestConfig()
	template.Origin = target.URL
	logger := runtimeRegistryTestLogger()
	registry, err := NewRegistry(logger, false, []Target{
		{Label: "redirect", BaseURL: runtimeHarpoonSecurityURL(t, redirector.URL+"/redirect")},
		{Label: "resource", Template: template},
	})
	require.NoError(t, err)
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	newServer := func(minVersion uint16) *Server {
		cfg := &runtimeconfig.HarpoonConfig{TLSPolicy: tlsconfig.Policy{MinVersion: minVersion}}
		server, err := NewServer(cfg, registry, logger, withMeterProvider(provider), WithHTTPTransport(target.Client().Transport))
		require.NoError(t, err)
		return server
	}
	compatible, strict := newServer(0), newServer(tls.VersionTLS13)
	// The OAuth startup catalog registers exact targets after the HTTP transport is built.
	require.NoError(t, registry.RegisterTarget(Target{
		Label: "token", Source: "oauth", BaseURL: runtimeHarpoonSecurityURL(t, target.URL+"/token"),
	}))
	for _, label := range []string{"token", "redirect"} {
		params := callTargetRequest{Label: label, Method: http.MethodGet}
		_, err = compatible.callTarget(t.Context(), params)
		require.NoError(t, err)
		_, err = strict.callTarget(t.Context(), params)
		require.Error(t, err)
	}
	params := callTargetTemplateRequest{Label: "resource", Parameters: map[string]any{"resourceId": "one"}}
	_, err = compatible.callTargetTemplate(t.Context(), params)
	require.NoError(t, err)
	_, err = strict.callTargetTemplate(t.Context(), params)
	require.Error(t, err)
	require.EqualValues(t, 2, redirectCalls.Load(), "both clients should reach the TLS 1.3 redirector")
	require.EqualValues(t, 3, targetCalls.Load(), "only the compatible client should reach the TLS 1.2 target")

	var metrics metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &metrics))
	var failures int64
	for _, scope := range metrics.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "tunnel_client_tls_handshake_failures" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				kind, _ := dp.Attributes.Value("scope")
				require.Equal(t, "harpoon", kind.AsString())
				failures += dp.Value
			}
		}
	}
	require.EqualValues(t, 3, failures, "exact, redirected and template handshakes must all be counted")
}

func TestHarpoonTLSMinimumBlocksPlaintextAtDispatch(t *testing.T) {
	t.Parallel()
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("plaintext target received a request")
	}))
	t.Cleanup(plain.Close)
	template := templateTestConfig()
	template.Origin, template.AllowLoopbackHTTP = plain.URL, true
	logger := runtimeRegistryTestLogger()
	// Simulate a programmatic registration outside the normal config checks.
	registry, err := NewRegistry(logger, true, []Target{
		{Label: "plain", BaseURL: runtimeHarpoonSecurityURL(t, plain.URL+"/token")},
		{Label: "local", Template: template},
	})
	require.NoError(t, err)
	cfg := &runtimeconfig.HarpoonConfig{TLSPolicy: tlsconfig.Policy{MinVersion: tls.VersionTLS13}}
	server, err := NewServer(cfg, registry, logger)
	require.NoError(t, err)
	_, err = server.callTarget(t.Context(), callTargetRequest{Label: "plain", Method: http.MethodGet})
	require.Error(t, err)
	_, err = server.callTargetTemplate(t.Context(), callTargetTemplateRequest{
		Label: "local", Parameters: map[string]any{"resourceId": "one"},
	})
	require.Error(t, err)
}

func TestRuntimeHarpoonBlocksUnallowlistedRedirectBeforeDial(t *testing.T) {
	t.Parallel()

	var blockedRequests atomic.Int32
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		blockedRequests.Add(1)
		_, _ = w.Write([]byte("escaped"))
	}))
	t.Cleanup(blocked.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, blocked.URL+"/escape", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	server := newRuntimeHarpoonSecurityServer(t, []Target{{
		Label:   "primary",
		BaseURL: runtimeHarpoonSecurityURL(t, redirector.URL),
	}})
	_, err := server.callTarget(context.Background(), callTargetRequest{
		Label:  "primary",
		Method: http.MethodGet,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "redirect blocked")
	require.NotContains(t, err.Error(), blocked.URL)
	require.Zero(t, blockedRequests.Load(), "blocked redirect target must never receive a request")
}

func TestRuntimeHarpoonEnforcesRedirectLimit(t *testing.T) {
	t.Parallel()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	server := newRuntimeHarpoonSecurityServer(t, []Target{{
		Label:   "loop",
		BaseURL: runtimeHarpoonSecurityURL(t, redirector.URL+"/"),
	}})
	maxRedirects := 1
	_, err := server.callTarget(context.Background(), callTargetRequest{
		Label:        "loop",
		Method:       http.MethodGet,
		MaxRedirects: &maxRedirects,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "redirect limit exceeded")
}

func TestRuntimeHarpoonBlocksMethodOverrideHeaders(t *testing.T) {
	t.Parallel()

	overrideHeaders := []string{
		"X-HTTP-Method",
		"X-HTTP-Method-Override",
		"X-Method-Override",
	}
	type receivedRequest struct {
		headers         http.Header
		effectiveMethod string
	}
	received := make(chan receivedRequest, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		effectiveMethod := r.Method
		for _, header := range overrideHeaders {
			if method := r.Header.Get(header); method != "" {
				effectiveMethod = method
			}
		}
		received <- receivedRequest{
			headers:         r.Header.Clone(),
			effectiveMethod: effectiveMethod,
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)

	server := newRuntimeHarpoonSecurityServer(t, []Target{{
		Label:   "method-override",
		BaseURL: runtimeHarpoonSecurityURL(t, target.URL),
	}})
	requestHeaders := map[string]string{
		"Accept": "application/json",
	}
	for _, header := range overrideHeaders {
		requestHeaders[header] = http.MethodDelete
	}

	_, err := server.callTarget(context.Background(), callTargetRequest{
		Label:   "method-override",
		Method:  http.MethodPost,
		Headers: requestHeaders,
	})
	require.NoError(t, err)

	request := <-received
	require.Equal(t, http.MethodPost, request.effectiveMethod)
	require.Equal(t, "application/json", request.headers.Get("Accept"))
	for _, header := range overrideHeaders {
		require.Empty(t, request.headers.Get(header))
	}
}

func newRuntimeHarpoonSecurityServer(t *testing.T, targets []Target) *Server {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	registry, err := NewRegistry(logger, true, targets)
	require.NoError(t, err)
	server, err := NewServer(&runtimeconfig.HarpoonConfig{
		AllowPlaintextHTTP: true,
		MaxResponseBytes:   1024,
		MaxRedirects:       5,
	}, registry, logger)
	require.NoError(t, err)
	return server
}

func runtimeHarpoonSecurityURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	return parsed
}
