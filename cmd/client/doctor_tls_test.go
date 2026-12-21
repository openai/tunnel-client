package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDoctorTLSPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                        string
		flag                        string
		wantCP, wantMain, wantNamed doctorStatus
	}{
		{"default", "", "", "", ""},
		{"audit", "--tls-warn-below=1.3", doctorStatusWarn, doctorStatusPass, doctorStatusWarn},
		{"control plane only", "--control-plane.tls-min-version=1.3", doctorStatusFail, "", ""},
		{"MCP only", "--mcp.tls-min-version=1.3", "", doctorStatusPass, doctorStatusFail},
		{"all", "--tls-min-version=1.3", doctorStatusFail, doctorStatusPass, doctorStatusFail},
		{"compatible minimum", "--tls-min-version=1.2", doctorStatusPass, doctorStatusPass, doctorStatusPass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var heads atomic.Int32
			// httptest uses the same test certificate for both servers.
			legacy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				heads.Add(1)
				if r.Method != http.MethodHead || r.RequestURI != "/" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Test") != "" {
					t.Error("expected unauthenticated HEAD at the origin with no custom headers or redirects")
				}
				http.Redirect(w, r, "/private-redirect", http.StatusFound)
			}))
			legacy.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
			legacy.StartTLS()
			t.Cleanup(legacy.Close)
			main := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Test") != "" {
					t.Error("expected unauthenticated GET on the primary MCP endpoint")
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(main.Close)
			bundle := filepath.Join(t.TempDir(), "ca.pem")
			require.NoError(t, os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: main.Certificate().Raw}), 0o600))
			args := []string{
				"doctor", "--json", "--health.listen-addr=127.0.0.1:0",
				"--control-plane.tunnel-id=tunnel_0123456789abcdef0123456789abcdef",
				"--control-plane.base-url=" + legacy.URL, "--control-plane.extra-headers=X-Test: private-header",
				"--mcp.server-url=" + main.URL + "/mcp", "--mcp.extra-headers=X-Test: private-header",
				"--mcp.server-url=channel=other,url=" + legacy.URL + "/private-path",
				"--mcp.oauth-discovery=disabled", "--ca-bundle=" + bundle,
			}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			out, stderr, err := executeCommand(t, map[string]string{"HOME": t.TempDir(), "CONTROL_PLANE_API_KEY": "private-key"}, args...)
			require.Empty(t, stderr)
			var report doctorReport
			require.NoError(t, json.Unmarshal([]byte(out), &report), out)
			if tc.wantCP == doctorStatusFail || tc.wantNamed == doctorStatusFail {
				require.Equal(t, 2, exitCode(err), out)
			} else {
				require.NoError(t, err, out)
				if tc.flag != "" {
					require.Contains(t, report.Next, tc.flag)
				}
			}
			byID := map[string]doctorCheck{}
			for _, check := range report.Checks {
				byID[check.ID] = check
			}
			require.Equal(t, tc.wantCP, byID["control_plane_tls"].Status, out)
			require.Equal(t, tc.wantMain, byID["mcp_tls_main"].Status, out)
			require.Equal(t, tc.wantNamed, byID["mcp_tls_other"].Status, out)
			require.Equal(t, doctorStatusPass, byID["mcp_server_reachable"].Status)
			require.Equal(t, doctorStatusSkip, byID["oauth_metadata"].Status)
			if tc.wantMain != "" {
				require.Contains(t, byID["mcp_tls_main"].Summary, "TLS 1.3")
			}
			if tc.wantCP == doctorStatusWarn || tc.wantCP == doctorStatusPass {
				require.Contains(t, byID["control_plane_tls"].Summary, "TLS 1.2")
				require.EqualValues(t, 2, heads.Load())
			} else {
				require.Zero(t, heads.Load())
			}
			require.NotContains(t, out, "private-")
		})
	}
}

func TestDoctorTLSRejectsMainWithoutTCPFallback(t *testing.T) {
	t.Parallel()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the TLS handshake must fail before any HTTP request")
	}))
	server.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	out, _, err := executeCommand(t, map[string]string{"HOME": t.TempDir(), "CONTROL_PLANE_API_KEY": "private-key"}, "doctor",
		"--control-plane.tunnel-id=tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.server-url="+server.URL+"/mcp?token=private-value",
		"--mcp.oauth-discovery=disabled", "--mcp.tls-min-version=1.3", "--health.listen-addr=127.0.0.1:0")
	require.Equal(t, 2, exitCode(err), out)
	require.Contains(t, out, "FAILED_CHECKS mcp_tls_main")
	require.Contains(t, out, "minimum TLS 1.3")
	require.Contains(t, out, "protocol_version")
	require.NotContains(t, out, "TCP connect succeeded")
	require.NotContains(t, out, "private-")
}

func TestDoctorTLSReportsHTTPSProxyVersion(t *testing.T) {
	t.Parallel()
	endpoint := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(endpoint.Close)
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != endpoint.Listener.Addr().String() {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		upstream, err := net.DialTimeout("tcp", endpoint.Listener.Addr().String(), 2*time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = upstream.Close() }()
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = client.Close() }()
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() {
			_, _ = io.Copy(upstream, client)
			_ = upstream.Close()
		}()
		_, _ = io.Copy(client, upstream)
	}))
	proxy.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: endpoint.Certificate().Raw}), 0o600))
	out, _, err := executeCommand(t, map[string]string{"HOME": t.TempDir(), "CONTROL_PLANE_API_KEY": "key"}, "doctor",
		"--control-plane.tunnel-id=tunnel_0123456789abcdef0123456789abcdef",
		"--control-plane.base-url="+endpoint.URL, "--mcp.server-url="+endpoint.URL+"/mcp",
		"--mcp.http-proxy="+proxy.URL, "--mcp.oauth-discovery=disabled",
		"--ca-bundle="+bundle, "--tls-warn-below=1.3", "--health.listen-addr=127.0.0.1:0")
	require.NoError(t, err, out)
	require.Contains(t, out, "WARN endpoint TLS 1.3, proxy TLS 1.2")
}

func TestDoctorTLSDoesNotPresentTargetCertificateToProxy(t *testing.T) {
	t.Parallel()

	var clientCertificates, requests atomic.Int32
	proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	proxy.TLS = &tls.Config{
		ClientAuth: tls.RequestClientCert,
		VerifyConnection: func(state tls.ConnectionState) error {
			clientCertificates.Add(int32(len(state.PeerCertificates)))
			return nil
		},
	}
	proxy.StartTLS()
	t.Cleanup(proxy.Close)

	// Use a real certificate and trust the proxy so an unguarded transport
	// would present its configured identity in the outer handshake.
	cert := proxy.TLS.Certificates[0]
	keyDER, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600))

	out, _, err := executeCommand(t, map[string]string{"HOME": dir, "CONTROL_PLANE_API_KEY": "key"}, "doctor",
		"--control-plane.tunnel-id=tunnel_0123456789abcdef0123456789abcdef",
		"--control-plane.base-url=https://api.example.test", "--mcp.server-url=https://mcp.example.test/mcp",
		"--control-plane.client-cert="+certFile, "--control-plane.client-key="+keyFile,
		"--mcp.client-cert="+certFile, "--mcp.client-key="+keyFile, "--ca-bundle="+certFile,
		"--http-proxy="+proxy.URL, "--tls-warn-below=1.3", "--health.listen-addr=127.0.0.1:0")
	require.Equal(t, 2, exitCode(err), out)
	require.Contains(t, out, "FAILED_CHECKS control_plane_tls,mcp_tls_main")
	require.Contains(t, out, "Cannot safely probe mTLS through an HTTPS proxy")
	require.Zero(t, clientCertificates.Load())
	require.Zero(t, requests.Load(), "doctor must stop before probing or discovering OAuth metadata")
}
