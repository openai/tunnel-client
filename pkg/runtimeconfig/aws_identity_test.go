package runtimeconfig

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openai/tunnel-client/pkg/tlsconfig"
)

type exchangeTransport func(*http.Request) (*http.Response, error)

func (f exchangeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func configureAWSWorkloadIdentityFixture(t *testing.T) {
	t.Helper()
	configDir := t.TempDir()
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(configDir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(configDir, "credentials"))
	t.Setenv("AWS_REGION", "us-east-2")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-secret")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
}

const stsFixtureResponse = `<GetWebIdentityTokenResponse><GetWebIdentityTokenResult><WebIdentityToken>fixture.jwt.signature</WebIdentityToken></GetWebIdentityTokenResult></GetWebIdentityTokenResponse>`

func TestAWSWorkloadIdentityExchangesAndCachesTokens(t *testing.T) {
	// Use only fixture credentials. Exercise both real SDKs against protocol fixtures.
	configureAWSWorkloadIdentityFixture(t)
	stsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			http.Error(w, "invalid form", 400)
			return
		}
		if r.Form.Get("Action") != "GetWebIdentityToken" || r.Form.Get("Audience.member.1") != "https://api.openai.com/v1" || r.Form.Get("DurationSeconds") != "300" || r.Form.Get("SigningAlgorithm") != "RS256" || !strings.Contains(r.Header.Get("Authorization"), "Credential=fixture-id/") {
			t.Error("invalid signed STS request")
		}
		if _, err := fmt.Fprint(w, stsFixtureResponse); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(stsServer.Close)
	t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	exchanges := 0
	http.DefaultTransport = exchangeTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "https://auth.openai.com/oauth/token", r.URL.String())
		require.Equal(t, http.MethodPost, r.Method)
		var payload map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		require.Equal(t, "fixture.jwt.signature", payload["subject_token"])
		require.Equal(t, "provider", payload["identity_provider_id"])
		require.Equal(t, "sa", payload["service_account_id"])
		exchanges++
		ttl := 3600
		if exchanges == 1 {
			ttl = 0
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"access_token":"token-%d","expires_in":%d}`, exchanges, ttl))), Header: make(http.Header)}, nil
	})
	endpoint, err := url.Parse(DefaultControlPlaneBaseURL)
	require.NoError(t, err)
	provider, err := controlPlaneTokenProvider("", "provider", "sa", endpoint, tlsconfig.Policy{})
	require.NoError(t, err)
	for _, want := range []string{"token-1", "token-2", "token-2"} {
		token, err := provider(context.Background())
		require.NoError(t, err)
		require.Equal(t, want, token)
	}
	require.Equal(t, 2, exchanges)
}

func TestAWSWorkloadIdentityTLSMinimum(t *testing.T) {
	// These serial cases isolate the two SDKs using their respective trust
	// settings. A rejected handshake must deliver no HTTP credentials.
	configureAWSWorkloadIdentityFixture(t)
	endpoint, err := url.Parse(DefaultControlPlaneBaseURL)
	require.NoError(t, err)
	for _, tc := range []struct {
		name                  string
		stsMax, exchangeMax   uint16
		wantSTS, wantExchange int32
	}{
		{"both supported", tls.VersionTLS13, tls.VersionTLS13, 1, 1},
		{"plaintext STS", 0, tls.VersionTLS13, 0, 0},
		{"old STS", tls.VersionTLS12, tls.VersionTLS13, 0, 0},
		{"old token exchange", tls.VersionTLS13, tls.VersionTLS12, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, exchanges atomic.Int32
			stsServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = io.WriteString(w, stsFixtureResponse)
			}))
			if tc.stsMax == 0 {
				stsServer.Start()
			} else {
				stsServer.TLS = &tls.Config{MaxVersion: tc.stsMax}
				stsServer.StartTLS()
				bundle := filepath.Join(t.TempDir(), "aws-ca.pem")
				cert := &pem.Block{Type: "CERTIFICATE", Bytes: stsServer.Certificate().Raw}
				require.NoError(t, os.WriteFile(bundle, pem.EncodeToMemory(cert), 0600))
				t.Setenv("AWS_CA_BUNDLE", bundle)
			}
			t.Cleanup(stsServer.Close)
			t.Setenv("AWS_ENDPOINT_URL_STS", stsServer.URL)

			exchange := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				exchanges.Add(1)
				if r.Host != "auth.openai.com" || r.URL.Path != "/oauth/token" {
					t.Error("unexpected exchange destination")
				}
				_, _ = io.WriteString(w, `{"access_token":"fixture-token","expires_in":3600}`)
			}))
			exchange.TLS = &tls.Config{MaxVersion: tc.exchangeMax}
			exchange.StartTLS()
			t.Cleanup(exchange.Close)
			roots := x509.NewCertPool()
			roots.AddCert(exchange.Certificate())
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			http.DefaultTransport = &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, exchange.Listener.Addr().String())
				},
			}

			provider, err := controlPlaneTokenProvider("", "provider", "sa", endpoint, tlsconfig.Policy{MinVersion: tls.VersionTLS13})
			require.NoError(t, err)
			token, err := provider(t.Context())
			if tc.wantExchange == 1 {
				require.NoError(t, err)
				require.Equal(t, "fixture-token", token)
			} else {
				require.EqualError(t, err, "AWS workload authentication failed")
				require.Empty(t, token)
			}
			require.Equal(t, tc.wantSTS, calls.Load())
			require.Equal(t, tc.wantExchange, exchanges.Load())
		})
	}
}
