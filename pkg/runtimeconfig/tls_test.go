package runtimeconfig

import (
	"crypto/tls"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openai/tunnel-client/pkg/tlsconfig"
)

func TestTLSPolicyAcrossFlavors(t *testing.T) {
	t.Parallel()
	const (
		v12 = tls.VersionTLS12
		v13 = tls.VersionTLS13
	)
	const profile = `
tls_min_version: "1.2"
tls_warn_below: 1.3
control_plane:
  tls_min_version: 1.3
mcp:
  tls_min_version: "1.2"
harpoon:
  tls_min_version: "1.3"
`
	for _, flavor := range []Flavor{FlavorFull, FlavorRuntime, FlavorRuntimeCloudflared} {
		for _, tc := range []struct {
			name                        string
			yaml                        string
			env                         map[string]string
			args                        []string
			control, mcp, harpoon, warn uint16
			global                      bool
		}{
			{name: "unchanged", args: []string{"--mcp.server-url=http://localhost/mcp"}},
			{name: "warn only", args: []string{"--tls-warn-below=1.3", "--mcp.server-url=http://localhost/mcp"}, warn: v13},
			{name: "global", args: []string{"--tls-min-version=1.3"}, control: v13, mcp: v13, harpoon: v13, global: true},
			{name: "aliased scalar", yaml: "tls_warn_below: &v 1.3\nmcp:\n  tls_min_version: *v", mcp: v13, warn: v13},
			{name: "profile", yaml: profile, control: v13, mcp: v12, harpoon: v13, warn: v13, global: true},
			{
				name: "environment over profile", yaml: profile,
				env: map[string]string{
					"MCP_TLS_MIN_VERSION": "1.3", "CONTROL_PLANE_TLS_MIN_VERSION": "1.2",
					"HARPOON_TLS_MIN_VERSION": "1.2", "TUNNEL_CLIENT_TLS_WARN_BELOW": "1.2",
				},
				control: v12, mcp: v13, harpoon: v12, warn: v12, global: true,
			},
			{
				name: "flags over environment", yaml: "tls_min_version: 1.0",
				env:     map[string]string{"TUNNEL_CLIENT_TLS_MIN_VERSION": "1.3", "MCP_TLS_MIN_VERSION": "1.3", "TUNNEL_CLIENT_TLS_WARN_BELOW": ""},
				args:    []string{"--tls-min-version=1.2", "--mcp.tls-min-version=1.2", "--harpoon.tls-min-version=1.3", "--tls-warn-below=1.3"},
				control: v12, mcp: v12, harpoon: v13, warn: v13, global: true,
			},
			{name: "OpenAI only with HTTP CONNECT", args: []string{"--control-plane.tls-min-version=1.3", "--control-plane.http-proxy=http://proxy.invalid", "--mcp.server-url=http://localhost/mcp"}, control: v13},
			{name: "MCP only", args: []string{"--mcp.tls-min-version=1.3", "--control-plane.base-url=http://localhost"}, mcp: v13},
			{name: "stdio", env: map[string]string{"MCP_SERVER_URL": ""}, args: []string{"--mcp.tls-min-version=1.3", "--mcp.command=echo"}, mcp: v13},
			{name: "Unix socket", args: []string{"--mcp.tls-min-version=1.3", "--mcp.server-url=channel=main,url=http://localhost/mcp,unix-socket=/tmp/test.sock"}, mcp: v13},
			{
				name: "control plane socket", args: []string{"--control-plane.tls-min-version=1.3", "--control-plane.base-url=http://localhost"},
				env: map[string]string{ControlPlaneSocketEnv: "/tmp/control.sock"}, control: v13,
			},
			{
				name: "global with control plane socket", args: []string{"--tls-min-version=1.3", "--control-plane.base-url=http://localhost", "--control-plane.http-proxy=http://proxy.invalid"},
				env: map[string]string{ControlPlaneSocketEnv: "/tmp/control.sock"}, control: v13, mcp: v13, harpoon: v13, global: true,
			},
		} {
			t.Run(string(flavor)+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				env := map[string]string{"CONTROL_PLANE_TUNNEL_ID": testTunnelID, "CONTROL_PLANE_API_KEY": testAPIKey, "MCP_SERVER_URL": "https://mcp.example.invalid/mcp"}
				maps.Copy(env, tc.env)
				args := tc.args
				if tc.yaml != "" {
					args = append(args, "--profile-file", writeRuntimeConfig(t, tc.yaml))
				}
				cfg, err := Load(args, flavor, lookupEnvMap(env))
				require.NoError(t, err)
				require.Equal(t, env[ControlPlaneSocketEnv], cfg.ControlPlane.UnixSocketPath)
				if cfg.ControlPlane.UnixSocketPath != "" {
					require.Nil(t, cfg.ControlPlane.HTTPProxy)
				}
				require.Nil(t, cfg.TLS, "version policy must not require a CA bundle")
				want := func(minVersion uint16) tlsconfig.Policy {
					return tlsconfig.Policy{MinVersion: minVersion, WarnBelow: tc.warn, RequireTLSProxy: tc.global}
				}
				require.Equal(t, want(tc.control), cfg.ControlPlane.TLSPolicy)
				require.Equal(t, want(tc.mcp), cfg.MCP.TLSPolicy)
				require.Equal(t, want(tc.harpoon), cfg.Harpoon.TLSPolicy)
			})
		}
	}
}

func TestTLSPolicyConfigurationErrors(t *testing.T) {
	t.Parallel()
	loopback := strings.Replace(templateConfigFixture, "origin: https://private.example.invalid", "origin: http://127.0.0.1:23373\n        allow_loopback_http: true", 1)
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		yaml string
		want string
	}{
		{name: "invalid global", args: []string{"--tls-min-version=1.0"}, want: "tls-min-version"},
		{name: "empty flag", args: []string{"--tls-min-version="}, env: map[string]string{"TUNNEL_CLIENT_TLS_MIN_VERSION": "1.3"}, want: "tls-min-version"},
		{name: "empty env", env: map[string]string{"MCP_TLS_MIN_VERSION": "  "}, yaml: "mcp:\n  tls_min_version: 1.3", want: "MCP_TLS_MIN_VERSION"},
		{name: "empty profile", yaml: "tls_warn_below: ''", want: "tls-warn-below"},
		{name: "null profile", yaml: "tls_min_version:", want: "tls-min-version"},
		{name: "control plane below global", args: []string{"--control-plane.tls-min-version=1.2"}, env: map[string]string{"TUNNEL_CLIENT_TLS_MIN_VERSION": "1.3"}, want: "control-plane.tls-min-version"},
		{name: "MCP below global", args: []string{"--tls-min-version=1.3"}, yaml: "mcp:\n  tls_min_version: '1.2'", want: "mcp.tls-min-version"},
		{name: "Harpoon below global", args: []string{"--tls-min-version=1.3", "--harpoon.tls-min-version=1.2"}, want: "harpoon.tls-min-version"},
		{name: "control plane HTTP", args: []string{"--control-plane.tls-min-version=1.2", "--control-plane.base-url=http://example.invalid"}, want: "control-plane.base-url"},
		{name: "named channel HTTP", args: []string{"--tls-min-version=1.3", "--mcp.server-url=https://mcp.invalid", "--mcp.server-url=channel=second,url=http://example.invalid"}, want: "second"},
		{name: "OAuth origin HTTP", args: []string{"--mcp.tls-min-version=1.3", "--mcp.oauth-trusted-origin=http://example.invalid"}, want: "mcp.oauth-trusted-origin"},
		{name: "global proxy HTTP", args: []string{"--tls-min-version=1.3", "--http-proxy=http://proxy.invalid"}, want: "http-proxy"},
		{name: "channel proxy HTTP", args: []string{"--tls-min-version=1.3", "--mcp.server-url=channel=main,url=https://mcp.invalid,http-proxy=http://proxy.invalid"}, want: "http-proxy"},
		{name: "Harpoon proxy HTTP", args: []string{"--tls-min-version=1.3", "--harpoon.http-proxy=http://proxy.invalid"}, want: "harpoon.http-proxy"},
		{name: "Harpoon plaintext override", args: []string{"--harpoon.tls-min-version=1.3", "--harpoon.allow-plaintext-http"}, want: "harpoon.allow-plaintext-http"},
		{name: "Harpoon loopback template", args: []string{"--harpoon.tls-min-version=1.3"}, yaml: loopback, want: "allow_loopback_http"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := map[string]string{
				"CONTROL_PLANE_TUNNEL_ID": testTunnelID, "CONTROL_PLANE_API_KEY": testAPIKey,
				"MCP_SERVER_URL": "https://mcp.example.invalid/mcp",
				"TEST_API_KEY":   testAPIKey, "TEST_TEMPLATE_AUTH": "Bearer secret",
			}
			maps.Copy(env, tc.env)
			args := tc.args
			if tc.yaml != "" {
				args = append(args, "--config", writeRuntimeConfig(t, tc.yaml))
			}
			_, err := Load(args, FlavorRuntime, lookupEnvMap(env))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestValidateProfileTLS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, yaml, wantError string }{
		{"null", "tls_min_version: null", "tls-min-version"},
		{"unsupported", "tls_min_version: 1.0", "tls-min-version"},
		{"empty warning", "tls_warn_below: ''", "tls-warn-below"},
		{"control plane", "control_plane:\n  tls_min_version:", "control-plane.tls-min-version"},
		{"MCP below global", "tls_min_version: 1.3\nmcp:\n  tls_min_version: 1.2", "mcp.tls-min-version"},
		{"Harpoon", "harpoon:\n  tls_min_version: 1.1", "harpoon.tls-min-version"},
		{"valid without resolving secrets", "tls_min_version: 1.2\ntls_warn_below: 1.3\ncontrol_plane:\n  api_key: env:UNRESOLVED\n  tls_min_version: 1.3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, validate := range []func(string, []byte) error{ValidateProfileBytes, ValidateFullProfileBytes} {
				err := validate("test.yaml", []byte(tc.yaml))
				if tc.wantError != "" {
					require.ErrorContains(t, err, tc.wantError)
				} else {
					require.NoError(t, err)
				}
			}
		})
	}
}
