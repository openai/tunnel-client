package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openai/tunnel-client/pkg/config"
)

func TestDoctorSuccess(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"` + serverURLWithoutTrailingSlash(r) + `/mcp","authorization_servers":["https://auth.example.com"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.server-url", "url="+server.URL+"/mcp,channel=main",
		"--health.listen-addr", "127.0.0.1:0",
	)

	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "CHECK config_source")
	require.Contains(t, stdout, "CHECK tunnel_id")
	require.Contains(t, stdout, "CHECK mcp_server_reachable")
	require.Contains(t, stdout, "CHECK oauth_metadata")
	require.Contains(t, stdout, "CHECK ui")
	require.Contains(t, stdout, "admin UI disabled")
	require.NotContains(t, stdout, "/ui")
	require.Contains(t, stdout, "RESULT ok")
	require.Contains(t, stdout, "NEXT   tunnel-client run")
	require.Contains(t, stdout, canonicalTunnelsManagementURL)
	require.Contains(t, stdout, canonicalRuntimeAPIKeysURL)
	require.Contains(t, stdout, canonicalAdminAPIKeysURL)
	require.Contains(t, stdout, canonicalChatGPTConnectorSettingsURL)
}

func TestDoctorOAuthDiscoveryDisabled(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/mcp" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="/metadata"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
		"MCP_OAUTH_DISCOVERY":   "disabled",
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.server-url", server.URL+"/mcp",
		"--health.listen-addr", "127.0.0.1:0",
		"--json",
	)

	require.NoError(t, err, stderr)
	var report doctorReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	require.Contains(t, report.Checks, doctorCheck{
		ID: "mcp_server_reachable", Status: doctorStatusPass, Summary: "HTTP 401 from " + server.URL + "/mcp",
	})
	require.Contains(t, report.Checks, doctorCheck{
		ID: "oauth_metadata", Status: doctorStatusSkip, Summary: "OAuth discovery disabled by configuration",
	})
	require.EqualValues(t, 1, requests.Load(), "only the MCP reachability check should send a request")
}

func TestDoctorCABundle(t *testing.T) {
	t.Parallel()

	server, caBundle := newDoctorTLSServer(t, net.ParseIP("127.0.0.1"))
	wrongSANServer, otherCABundle := newDoctorTLSServer(t, net.ParseIP("127.0.0.2"))
	// Doctor serializes errors into JSON summaries, including native verifier wording.
	untrustedCertificateErrors := []string{
		"x509: certificate signed by unknown authority",
		"x509: One or more certificates required to validate this certificate cannot be found",
	}
	tests := []struct {
		name         string
		server       *httptest.Server
		flagBundle   string
		envBundle    string
		configBundle string
		wantErrors   []string
	}{
		{name: "Flag", flagBundle: caBundle},
		{name: "Environment", envBundle: caBundle},
		{name: "Config", configBundle: caBundle},
		{name: "EnvironmentOverridesConfig", envBundle: caBundle, configBundle: otherCABundle},
		{name: "FlagOverridesEnvironmentAndConfig", flagBundle: caBundle, envBundle: otherCABundle, configBundle: otherCABundle},
		{name: "MissingBundle", wantErrors: untrustedCertificateErrors},
		{name: "WrongBundle", flagBundle: otherCABundle, wantErrors: untrustedCertificateErrors},
		{name: "TrustedCAWithWrongSAN", server: wrongSANServer, flagBundle: otherCABundle, wantErrors: []string{"certificate is valid for 127.0.0.2, not 127.0.0.1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			target := server
			if tt.server != nil {
				target = tt.server
			}
			env := map[string]string{
				"HOME":                  t.TempDir(),
				"CONTROL_PLANE_API_KEY": "test-api-key",
			}
			args := []string{
				"doctor",
				"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
				"--mcp.server-url", "url=" + target.URL + "/mcp,channel=main",
				"--health.listen-addr", "127.0.0.1:0",
				"--json",
			}
			if tt.flagBundle != "" {
				args = append(args, "--ca-bundle", tt.flagBundle)
			}
			if tt.envBundle != "" {
				env["CA_BUNDLE"] = tt.envBundle
			}
			if tt.configBundle != "" {
				configPath := filepath.Join(t.TempDir(), "config.yaml")
				require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("config_version: 1\nca_bundle: %q\n", tt.configBundle)), 0o600))
				args = append(args, "--config", configPath)
			}

			stdout, stderr, err := executeCommand(t, env, args...)
			require.Empty(t, stderr)
			var report doctorReport
			require.NoError(t, json.Unmarshal([]byte(stdout), &report))
			checks := make(map[string]doctorCheck, len(report.Checks))
			for _, check := range report.Checks {
				checks[check.ID] = check
			}
			require.Equal(t, doctorStatusPass, checks["mcp_server_reachable"].Status, stdout)
			if len(tt.wantErrors) != 0 {
				require.Error(t, err, stdout)
				require.Equal(t, 2, exitCode(err))
				require.Equal(t, "fail", report.Result)
				require.Contains(t, report.FailedChecks, "oauth_metadata")
				require.Equal(t, doctorStatusFail, checks["oauth_metadata"].Status)
				for _, checkID := range []string{"oauth_metadata", "mcp_server_reachable"} {
					summary := checks[checkID].Summary
					require.Contains(t, summary, "tls: failed to verify certificate:")
					require.True(t, slices.ContainsFunc(tt.wantErrors, func(wantError string) bool {
						return strings.Contains(summary, wantError)
					}), "%s: expected one of %q, got %q", checkID, tt.wantErrors, summary)
				}
				require.Contains(t, checks["mcp_server_reachable"].Summary, "TCP connect succeeded")
				require.Contains(t, checks["mcp_server_reachable"].Summary, "HTTP request failed")
				return
			}
			require.NoError(t, err, stdout)
			require.Equal(t, "ok", report.Result)
			require.Equal(t, "HTTP 200 from "+target.URL+"/mcp", checks["mcp_server_reachable"].Summary)
			require.Equal(t, doctorStatusPass, checks["oauth_metadata"].Status)
			require.Contains(t, checks["oauth_metadata"].Summary, "HTTP 200 from "+target.URL+"/.well-known/oauth-protected-resource")
		})
	}
}

func newDoctorTLSServer(t *testing.T, serverIP net.IP) (*httptest.Server, string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Doctor test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caBundle := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(caBundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600))

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    ca.NotBefore,
		NotAfter:     ca.NotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{serverIP},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &serverKey.PublicKey, caKey)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusOK)
		case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"https://` + r.Host + `/mcp","authorization_servers":["https://auth.example.com"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: serverKey}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, caBundle
}

func TestDoctorReachabilityCheckRedactsHTTPErrorURL(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL + "/mcp?api_key=doctor-secret")
	require.NoError(t, err)
	serverURL.User = url.UserPassword("doctor-user", "doctor-password")
	client := &http.Client{Transport: doctorFailingTransport{err: errors.New("certificate signed by unknown authority")}}

	check := doctorReachabilityCheck(client, serverURL)

	require.Equal(t, doctorStatusPass, check.Status)
	require.Contains(t, check.Summary, "TCP connect succeeded")
	require.Contains(t, check.Summary, "HTTP request failed")
	require.Contains(t, check.Summary, "certificate signed by unknown authority")
	require.NotContains(t, check.Summary, "doctor-user")
	require.NotContains(t, check.Summary, "doctor-password")
	require.NotContains(t, check.Summary, "doctor-secret")
}

type doctorFailingTransport struct {
	err error
}

func (transport doctorFailingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, transport.err
}

func TestDoctorOAuthMetadataCheckCandidates(t *testing.T) {
	t.Parallel()

	const htmlPage = "<!DOCTYPE html><html>private upstream content</html>"

	tests := []struct {
		name                 string
		pathStatus           int
		rootStatus           int
		pathBody             string
		emptyErrorBodies     bool
		advertiseMetadataURL bool
		wantStatus           doctorStatus
		wantHTMLHint         bool
		wantSummaryPart      string
		wantMetadataPaths    []string
	}{
		{
			name:              "AllNotFoundIsOptional",
			pathStatus:        http.StatusNotFound,
			rootStatus:        http.StatusNotFound,
			emptyErrorBodies:  true,
			wantStatus:        doctorStatusPass,
			wantSummaryPart:   "all candidates returned HTTP 404",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"},
		},
		{
			name:              "RootCandidateSucceeds",
			pathStatus:        http.StatusNotFound,
			rootStatus:        http.StatusOK,
			wantStatus:        doctorStatusPass,
			wantSummaryPart:   "HTTP 200 from",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"},
		},
		{
			name:              "UnexpectedRootStatusFails",
			pathStatus:        http.StatusNotFound,
			rootStatus:        http.StatusInternalServerError,
			wantStatus:        doctorStatusFail,
			wantSummaryPart:   "invalid metadata",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"},
		},
		{
			name:              "ServerErrorFallsBackToRootCandidate",
			pathStatus:        http.StatusInternalServerError,
			rootStatus:        http.StatusOK,
			wantStatus:        doctorStatusPass,
			wantSummaryPart:   "HTTP 200 from",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"},
		},
		{
			name:              "MalformedSuccessFails",
			pathStatus:        http.StatusOK,
			rootStatus:        http.StatusOK,
			pathBody:          "not-json",
			wantStatus:        doctorStatusFail,
			wantSummaryPart:   "invalid metadata",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp"},
		},
		{
			name:              "SuccessfulHTMLWellKnownResponse",
			pathStatus:        http.StatusOK,
			pathBody:          htmlPage,
			wantStatus:        doctorStatusFail,
			wantHTMLHint:      true,
			wantSummaryPart:   "invalid metadata",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp"},
		},
		{
			name:              "XMLDoesNotSuggestDisablingOAuth",
			pathStatus:        http.StatusOK,
			pathBody:          "<error>private upstream content</error>",
			wantStatus:        doctorStatusFail,
			wantSummaryPart:   "invalid metadata",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp"},
		},
		{
			name:              "UnauthorizedHTMLDoesNotSuggestDisablingOAuth",
			pathStatus:        http.StatusUnauthorized,
			pathBody:          htmlPage,
			wantStatus:        doctorStatusFail,
			wantSummaryPart:   "invalid metadata",
			wantMetadataPaths: []string{"/.well-known/oauth-protected-resource/mcp"},
		},
		{
			name:                 "AdvertisedOAuthDoesNotSuggestDisablingOAuth",
			pathStatus:           http.StatusOK,
			pathBody:             htmlPage,
			advertiseMetadataURL: true,
			wantStatus:           doctorStatusFail,
			wantSummaryPart:      "invalid metadata",
			wantMetadataPaths:    []string{"/advertised-oauth-metadata", "/.well-known/oauth-protected-resource/mcp"},
		},
		{
			name:                 "AdvertisedMetadataNotFoundIsNotOptional",
			pathStatus:           http.StatusNotFound,
			rootStatus:           http.StatusNotFound,
			advertiseMetadataURL: true,
			wantStatus:           doctorStatusFail,
			wantSummaryPart:      "oauth discovery",
			wantMetadataPaths: []string{
				"/advertised-oauth-metadata",
				"/.well-known/oauth-protected-resource/mcp",
				"/.well-known/oauth-protected-resource",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			requestedMetadataPaths := make([]string, 0, 3)
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/.well-known/") || r.URL.Path == "/advertised-oauth-metadata" {
					mu.Lock()
					requestedMetadataPaths = append(requestedMetadataPaths, r.URL.Path)
					mu.Unlock()
				}
				switch r.URL.Path {
				case "/mcp":
					if tt.advertiseMetadataURL {
						w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/advertised-oauth-metadata"`)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.WriteHeader(http.StatusOK)
				case "/advertised-oauth-metadata":
					http.NotFound(w, r)
				case "/.well-known/oauth-protected-resource/mcp":
					w.WriteHeader(tt.pathStatus)
					if tt.pathBody != "" {
						_, _ = w.Write([]byte(tt.pathBody))
					} else if tt.pathStatus == http.StatusOK {
						_, _ = w.Write([]byte(`{"resource":"` + server.URL + `/mcp"}`))
					} else if !tt.emptyErrorBodies {
						_, _ = w.Write([]byte(http.StatusText(tt.pathStatus)))
					}
				case "/.well-known/oauth-protected-resource":
					w.WriteHeader(tt.rootStatus)
					if tt.rootStatus == http.StatusOK {
						_, _ = w.Write([]byte(`{"resource":"` + server.URL + `/mcp"}`))
					} else if !tt.emptyErrorBodies {
						_, _ = w.Write([]byte(http.StatusText(tt.rootStatus)))
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			serverURL, err := url.Parse(server.URL + "/mcp")
			require.NoError(t, err)
			check := doctorOAuthMetadataCheck(server.Client(), serverURL)

			require.Equal(t, tt.wantStatus, check.Status)
			require.Contains(t, check.Summary, tt.wantSummaryPart)
			var output bytes.Buffer
			writeDoctorReport(&output, doctorReport{Checks: []doctorCheck{check}}, true)
			require.NotContains(t, output.String(), "private upstream content")
			if tt.wantHTMLHint {
				require.Contains(t, output.String(), "returned an HTML page")
				require.Contains(t, output.String(), "MCP_OAUTH_DISCOVERY=disabled")
				output.Reset()
				writeDoctorReport(&output, doctorReport{Checks: []doctorCheck{check}}, false)
			}
			require.NotContains(t, output.String(), "MCP_OAUTH_DISCOVERY=disabled")
			mu.Lock()
			gotPaths := append([]string(nil), requestedMetadataPaths...)
			mu.Unlock()
			require.Equal(t, tt.wantMetadataPaths, gotPaths)
		})
	}
}

func TestDoctorFailureExplain(t *testing.T) {
	t.Parallel()

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME": t.TempDir(),
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.server-url", "url=http://127.0.0.1:65534/mcp,channel=main",
		"--explain",
	)

	require.Error(t, err)
	require.Empty(t, stderr)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, stdout, "RESULT fail")
	require.Contains(t, stdout, "FAILED_CHECKS control_plane_api_key")
	require.Contains(t, stdout, "Why this matters:")
	require.Contains(t, stdout, "What to do next:")
	require.Contains(t, stdout, canonicalRuntimeAPIKeysURL)
	require.Contains(t, stdout, canonicalAdminAPIKeysURL)
}

func TestDoctorMissingTunnelIDExplainIncludesConnectorRuntimeNote(t *testing.T) {
	t.Parallel()

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor",
		"--mcp.command", testExecutableCommand(),
		"--explain",
	)

	require.Error(t, err)
	require.Empty(t, stderr)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, stdout, "FAILED_CHECKS tunnel_id")
	require.Contains(t, stdout, "tunnel_<namespace>_<32 lowercase letters or digits>, where namespace is exactly 4 lowercase letters or digits")
	require.Contains(t, stdout, canonicalTunnelsManagementURL)
	require.Contains(t, stdout, canonicalAdminAPIKeysURL)
	require.Contains(t, stdout, canonicalChatGPTConnectorSettingsURL)
	require.Contains(t, stdout, "tunnel-client init --sample sample_mcp_with_dcr --profile sample_mcp_with_dcr")
	require.Contains(t, stdout, "Create or verify the connector in https://chatgpt.com/#settings/Connectors only while `tunnel-client run` is running.")
	require.Contains(t, stdout, "Keep the daemon up for connector discovery and every MCP call from ChatGPT.")
}

func TestDoctorBindConflictBlocksEnabledUI(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, listener.Close())
	}()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"` + serverURLWithoutTrailingSlash(r) + `/mcp","authorization_servers":["https://auth.example.com"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.server-url", "url="+server.URL+"/mcp,channel=main",
		"--health.listen-addr", listener.Addr().String(),
		"--admin-ui.enabled",
	)

	require.Error(t, err)
	require.Empty(t, stderr)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, stdout, "CHECK health_listener")
	require.Contains(t, stdout, "address already in use")
	require.Contains(t, stdout, "CHECK ui")
	require.Contains(t, stdout, "blocked by health listener check")
	require.Contains(t, stdout, "FAILED_CHECKS health_listener")
}

func TestDoctorJSONOutput(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":"` + serverURLWithoutTrailingSlash(r) + `/mcp","authorization_servers":["https://auth.example.com"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.server-url", "url="+server.URL+"/mcp,channel=main",
		"--health.listen-addr", "127.0.0.1:0",
		"--json",
	)

	require.NoError(t, err, stderr)
	var report doctorReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	require.Equal(t, "ok", report.Result)
	require.NotEmpty(t, report.Checks)
}

func TestDoctorReadsProfile(t *testing.T) {
	t.Parallel()

	profileDir := t.TempDir()
	path := filepath.Join(profileDir, "sample.yaml")
	data, err := generateProfileSample("sample_mcp_with_dcr", sampleProfileRequest{
		TunnelID:         "tunnel_0123456789abcdef0123456789abcdef",
		APIKeyRef:        "env:CONTROL_PLANE_API_KEY",
		HealthListenAddr: "127.0.0.1:0",
		MCPCommand:       testExecutableCommand(),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor", "--config", path)

	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "CHECK profile_load")
	require.Contains(t, stdout, path)
}

func TestDoctorReadsProfileFile(t *testing.T) {
	t.Parallel()

	profileDir := t.TempDir()
	path := filepath.Join(profileDir, "sample-profile-file.yaml")
	data, err := generateProfileSample("sample_mcp_with_dcr", sampleProfileRequest{
		TunnelID:         "tunnel_0123456789abcdef0123456789abcdef",
		APIKeyRef:        "env:CONTROL_PLANE_API_KEY",
		HealthListenAddr: "127.0.0.1:0",
		MCPCommand:       testExecutableCommand(),
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor", "--profile-file", path)

	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "profile file: "+path)
	require.Contains(t, stdout, "NEXT   tunnel-client run --profile-file "+path)
}

func TestDoctorUIUsesConfiguredBasePathOnlyWhenEnabled(t *testing.T) {
	t.Parallel()

	cfg := &config.Config{
		Health:  config.HealthConfig{ListenAddr: "127.0.0.1:8080"},
		AdminUI: config.AdminUIConfig{BasePath: "/tools/tunnel"},
	}
	disabled := doctorUICheck(cfg, doctorStatusPass)
	require.Equal(t, doctorStatusSkip, disabled.Status)
	require.NotContains(t, disabled.Summary, "/ui")

	cfg.AdminUI.Enabled = true
	enabled := doctorUICheck(cfg, doctorStatusPass)
	require.Equal(t, doctorStatusPass, enabled.Status)
	require.Equal(t, "http://127.0.0.1:8080/tools/tunnel/ui", enabled.Summary)
}

func TestDoctorUsesEphemeralUIHintForPortZero(t *testing.T) {
	t.Parallel()

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor", "--admin-ui.enabled",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.command", testExecutableCommand(),
		"--health.listen-addr", "127.0.0.1:0",
	)

	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "CHECK mcp_command_executable")
	require.Contains(t, stdout, "CHECK health_listener")
	require.Contains(t, stdout, "ephemeral bind ok")
	require.Contains(t, stdout, "CHECK ui")
	require.Contains(t, stdout, "see the startup summary for the UI URL")
}

func TestDoctorUsesUnixSocketHealthListener(t *testing.T) {
	t.Parallel()

	socketPath := shortSocketPath(t, "tunnel-client-doctor-health-*.sock")

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor", "--admin-ui.enabled",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.command", testExecutableCommand(),
		"--health.unix-socket", socketPath,
	)

	require.NoError(t, err, stderr)
	require.Contains(t, stdout, "CHECK health_listener")
	require.Contains(t, stdout, "will bind unix socket "+socketPath)
	require.Contains(t, stdout, "CHECK ui")
	require.Contains(t, stdout, "see the startup summary for the Unix-socket admin URL")
	_, statErr := os.Stat(socketPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestDoctorFailsWhenStdioExecutableMissing(t *testing.T) {
	t.Parallel()

	missing := filepath.Join(t.TempDir(), "missing-mcp-command")

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.command", missing,
	)

	require.Error(t, err)
	require.Empty(t, stderr)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, stdout, "CHECK mcp_command_executable")
	require.Contains(t, stdout, "stdio MCP executable")
	require.Contains(t, stdout, "FAILED_CHECKS mcp_command_executable")
}

func TestDoctorSTDIO0305FailsWhenDirectScriptLacksExecuteBit(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("execute-bit preflight is Unix-specific")
	}

	script := filepath.Join(t.TempDir(), "stdio_server.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\n"), 0o600))

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.command", script,
		"--explain",
	)

	require.Error(t, err)
	require.Empty(t, stderr)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, stdout, "CHECK mcp_command_executable")
	require.Contains(t, stdout, "chmod +x")
	require.Contains(t, stdout, "FAILED_CHECKS mcp_command_executable")
}

func TestDoctorSTDIO0305FailsWhenDirectScriptInterpreterIsMissing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shebang preflight is Unix-specific")
	}

	dir := t.TempDir()
	missingInterpreter := filepath.Join(dir, "missing-interpreter")
	script := filepath.Join(dir, "stdio_server.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!"+missingInterpreter+"\n"), 0o700))

	stdout, stderr, err := executeCommand(t, map[string]string{
		"HOME":                  t.TempDir(),
		"CONTROL_PLANE_API_KEY": "test-api-key",
	}, "doctor",
		"--control-plane.tunnel-id", "tunnel_0123456789abcdef0123456789abcdef",
		"--mcp.command", script,
		"--explain",
	)

	require.Error(t, err)
	require.Empty(t, stderr)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, stdout, "CHECK mcp_command_executable")
	require.Contains(t, stdout, "uses an unavailable interpreter")
	require.Contains(t, stdout, "update the shebang")
	require.Contains(t, stdout, "FAILED_CHECKS mcp_command_executable")
}

func TestDoctorBaseURLUsesLoopbackForWildcardAndInvalidListenAddrs(t *testing.T) {
	t.Parallel()

	require.Equal(t, "http://127.0.0.1:8080", doctorBaseURL(":8080"))
	require.Equal(t, "http://127.0.0.1:8080", doctorBaseURL("bad-listen-addr"))
}

func executeCommand(t *testing.T, env map[string]string, args ...string) (string, string, error) {
	t.Helper()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	root := newRootCommand(func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}, &stdout, &stderr)
	root.SetArgs(args)
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

func exitCode(err error) int {
	type exitCoder interface {
		ExitCode() int
	}
	if err == nil {
		return 0
	}
	var codeErr exitCoder
	if errors.As(err, &codeErr) {
		return codeErr.ExitCode()
	}
	return 1
}

func serverURLWithoutTrailingSlash(r *http.Request) string {
	return strings.TrimSuffix("http://"+r.Host, "/")
}

func testExecutableCommand() string {
	return os.Args[0]
}
