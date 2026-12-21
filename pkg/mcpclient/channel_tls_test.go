package mcpclient

import (
	"bytes"
	"crypto/tls"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/openai/tunnel-client/pkg/headerscope"
	"github.com/openai/tunnel-client/pkg/runtimeconfig"
	"github.com/openai/tunnel-client/pkg/tlsconfig"
	"github.com/openai/tunnel-client/pkg/types"
)

func TestChannelTransportFactoryTLSMinimum(t *testing.T) {
	t.Parallel()
	material := newMTLSTestMaterial(t)
	const discoveryPath = "/.well-known/oauth-authorization-server"
	startServer := func(version uint16) string {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got, want := len(r.TLS.PeerCertificates) > 0, r.URL.Path != discoveryPath; got != want {
				t.Errorf("client certificate on %s = %t, want %t", r.URL.Path, got, want)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		server.TLS = &tls.Config{
			Certificates: []tls.Certificate{material.serverCertificate},
			ClientAuth:   tls.VerifyClientCertIfGiven,
			ClientCAs:    material.caPool,
			MinVersion:   version,
			MaxVersion:   version,
		}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server.URL
	}
	mainURL := startServer(tls.VersionTLS13)
	otherURL := startServer(tls.VersionTLS12)
	issuerURL := startServer(tls.VersionTLS13)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("plaintext discovery request reached the server")
	}))
	t.Cleanup(plain.Close)

	main := runtimeconfig.MCPChannelBinding{
		Channel:           types.DefaultChannel,
		ServerURL:         mustParseURLFactoryTest(t, mainURL),
		ClientCertificate: material.clientCertificate,
	}
	other := runtimeconfig.MCPChannelBinding{
		Channel:           "other",
		ServerURL:         mustParseURLFactoryTest(t, otherURL),
		ClientCertificate: material.clientCertificate,
	}
	for _, tc := range []struct {
		name      string
		min       uint16
		binding   runtimeconfig.MCPChannelBinding
		discovery string
		wantErr   bool
	}{
		{"main mTLS", tls.VersionTLS13, main, "", false},
		{"named channel default", 0, other, "", false},
		{"named channel strict", tls.VersionTLS13, other, "", true},
		{"discovery without MCP certificate", tls.VersionTLS13, main, issuerURL, false},
		{"discovery accepts TLS 1.2 by default", 0, main, otherURL, false},
		{"discovery rejects TLS 1.2", tls.VersionTLS13, main, otherURL, true},
		{"discovery rejects plaintext", tls.VersionTLS13, main, plain.URL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logs bytes.Buffer
			factory, err := newChannelTransportFactory(channelTransportFactoryParams{
				Config: &runtimeconfig.MCPConfig{
					ChannelBindings: []runtimeconfig.MCPChannelBinding{main, other},
					TLSPolicy:       tlsconfig.Policy{MinVersion: tc.min, WarnBelow: tls.VersionTLS13},
				},
				Logging:       &runtimeconfig.LoggingConfig{},
				Logger:        slog.New(slog.NewTextHandler(&logs, nil)),
				MeterProvider: sdkmetric.NewMeterProvider(),
				TLSBundle:     &tlsconfig.Bundle{RootCAs: material.caPool},
			})
			if err != nil {
				t.Fatal(err)
			}
			client, err := factory.HTTPClientForBinding(tc.binding)
			if err != nil {
				t.Fatal(err)
			}
			ctx, target := t.Context(), tc.binding.ServerURL.String()
			if tc.discovery != "" {
				ctx = headerscope.WithMCPDiscovery(ctx)
				target = tc.discovery + discoveryPath
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("request error = %v, want error %t", err, tc.wantErr)
			}
			wantWarning := !tc.wantErr && (tc.binding.Channel == other.Channel || tc.discovery == otherURL)
			hasWarning := strings.Contains(logs.String(), "scope=mcp") && strings.Contains(logs.String(), "negotiated=1.2")
			if hasWarning != wantWarning {
				t.Fatalf("expected TLS 1.2 warning = %t, got %s", wantWarning, logs.String())
			}
		})
	}
}
