package e2e_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openai/tunnel-client/pkg/controlplane/wiretypes"
	"github.com/openai/tunnel-client/testsupport/mockcloudflared"
	"github.com/openai/tunnel-client/testsupport/mockmcpserver"
	"github.com/openai/tunnel-client/testsupport/mocktunnelservice"
)

const (
	runtimeArtifactTunnelID               = "tunnel_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	runtimeArtifactAPIKey                 = "runtime-artifact-test-key"
	runtimeArtifactHealthListeningSignal  = "health server listening"
	runtimeArtifactPIDFileSignal          = "pid file written"
	runtimeArtifactMCPReadySignal         = "mcp session initialized"
	runtimeArtifactOAuthReadySignal       = "OAuth discovery ProtectedResourceMetaData fetched"
	runtimeArtifactStdioReadySignal       = "oauth discovery server URL is not configured"
	runtimeArtifactCloudflaredReadySignal = "bundled cloudflared ready"
	runtimeArtifactSignalTimeout          = 30 * time.Second
)

func TestRuntimeHTTPMCP(t *testing.T) {
	t.Parallel()

	controlPlane, mcpServer := newRuntimeArtifactMocks(t)
	binary := buildRuntimeArtifact(t, "./cmd/client-runtime", "tunnel-client-runtime", "runtime")
	healthURLFile := filepath.Join(t.TempDir(), "health.url")

	proc := startRuntimeArtifact(t, binary, runtimeArtifactArgs(controlPlane, mcpServer, healthURLFile)...)
	healthBaseURL := waitForRuntimeArtifactHealthURL(t, proc, healthURLFile)
	waitForRuntimeArtifactIdle(t, proc, controlPlane)
	assertRuntimeArtifactHealthSurface(
		t,
		proc,
		healthBaseURL,
		runtimeArtifactMCPReadySignal,
		runtimeArtifactOAuthReadySignal,
	)
	assertRuntimeArtifactToolCall(t, controlPlane, mcpServer)

	_ = proc.stop()
}

// Keep the control plane on TLS 1.3 and MCP on TLS 1.2. Raising only the
// control-plane minimum must leave the MCP startup probe working.
func TestRuntimeTLSMinimum(t *testing.T) {
	runtimeSkipUnixSignals(t)
	t.Parallel()

	subjects := runtimeSubjectsWithBinaries(t, runtimeFullSubject(), runtimeCustomerSubject(), runtimeCloudflaredSubject())
	for _, subject := range subjects {
		for _, tc := range []struct {
			name         string
			flags        []string
			rejectMCP    bool
			wantWarnings int
		}{
			{name: "default"},
			{name: "control_plane", flags: []string{"--control-plane.tls-min-version=1.3", "--tls-warn-below=1.3"}, wantWarnings: 1},
			{name: "mcp", flags: []string{"--mcp.tls-min-version=1.3"}, rejectMCP: true},
			{name: "global", flags: []string{"--tls-min-version=1.3"}, rejectMCP: true},
		} {
			t.Run(subject.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				control := mocktunnelservice.NewMockTunnelService(mocktunnelservice.WithTunnelID(runtimeArtifactTunnelID), mocktunnelservice.WithAPIKey(runtimeArtifactAPIKey))
				control.Start(t)
				mcp := mockmcpserver.NewMockMCPServer()
				mcp.Start(t)
				controlTLS := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(control.BaseURL()))
				t.Cleanup(controlTLS.Close)
				mcpTLS := httptest.NewUnstartedServer(httputil.NewSingleHostReverseProxy(mcp.BaseURL()))
				mcpTLS.TLS = &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12}
				mcpTLS.StartTLS()
				t.Cleanup(mcpTLS.Close)
				caPath := filepath.Join(t.TempDir(), "ca.pem")
				ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: controlTLS.Certificate().Raw})
				ca = append(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: mcpTLS.Certificate().Raw})...)
				require.NoError(t, os.WriteFile(caPath, ca, 0o600))

				profile, healthFile, _ := writeRuntimeCompatibilityProfileWithValues(t, controlTLS.URL, mcpTLS.URL, runtimeArtifactTunnelID)
				args := []string{"run", "--config", profile, "--ca-bundle", caPath, "--mcp.oauth-discovery=disabled"}
				proc := startRuntimeArtifact(t, subject.binary, append(args, tc.flags...)...)
				base := waitForRuntimeArtifactHealthURL(t, proc, healthFile)
				ctx, cancel := context.WithTimeout(t.Context(), runtimeArtifactSignalTimeout)
				defer cancel()
				require.NoError(t, control.WaitForHTTPRequests(ctx, 1, func(r mocktunnelservice.IncomingHTTPRequest) bool {
					return strings.HasSuffix(r.Path, "/poll")
				}))
				signal, wantStatus := runtimeArtifactMCPReadySignal, http.StatusOK
				if tc.rejectMCP {
					signal, wantStatus = "failed to connect to mcp", http.StatusServiceUnavailable
				}
				waitForRuntimeArtifactOutput(t, proc, "MCP startup probe", signal)
				require.Equal(t, tc.wantWarnings, strings.Count(proc.output.String(), "TLS version below configured warning threshold"))
				client := &http.Client{Timeout: 2 * time.Second}
				defer client.CloseIdleConnections()
				require.Equal(t, wantStatus, runtimeArtifactStatus(t, client, base+"/readyz"))
				status, metrics := runtimeArtifactResponse(t, client, base+"/metrics")
				require.Equal(t, http.StatusOK, status)
				require.Regexp(t, `(?m)^tunnel_client_tls_handshakes_total\{[^}]*scope="control_plane"[^}]*version="1\.3"[^}]*\} [1-9]`, metrics)
				if tc.rejectMCP {
					require.Empty(t, mcp.ReceivedHTTPRequests(), "version rejection must precede HTTP")
					require.Regexp(t, `(?m)^tunnel_client_tls_handshake_failures_total\{[^}]*min_version="1\.3"[^}]*reason="protocol_version"[^}]*scope="mcp"[^}]*\} [1-9]`, metrics)
				} else {
					require.Regexp(t, `(?m)^tunnel_client_tls_handshakes_total\{[^}]*scope="mcp"[^}]*version="1\.2"[^}]*\} [1-9]`, metrics)
				}
			})
		}
	}
}

func TestRuntimeEmbeddedMCPStubModernDiscovery(t *testing.T) {
	t.Parallel()

	testRuntimeEmbeddedMCPStub(t, "--embedded-mcp-stub", false)
}

func TestRuntimeEmbeddedStatelessMCPStub(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		initialize bool
	}{
		{name: "modern_discovery"},
		{name: "initialization", initialize: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testRuntimeEmbeddedMCPStub(t, "--embedded-stateless-mcp-stub", tc.initialize)
		})
	}
}

func testRuntimeEmbeddedMCPStub(t *testing.T, embeddedFlag string, initialize bool) {
	t.Helper()

	protocolVersion := "2026-07-28"
	if initialize {
		protocolVersion = "2025-06-18"
	}
	type requestStep struct {
		requestID string
		method    string
		params    map[string]any
		wantText  string
	}
	steps := []requestStep{
		{requestID: "openai-mcp-discover", method: "server/discover"},
		{requestID: "embedded-tools-list", method: "tools/list"},
		{
			requestID: "embedded-server-info",
			method:    "tools/call",
			params:    map[string]any{"name": "server_info", "arguments": map[string]any{}},
			wantText:  "embedded-e2e 1.0.0 demo tools: server_info, echo, uppercase",
		},
		{
			requestID: "embedded-echo",
			method:    "tools/call",
			params:    map[string]any{"name": "echo", "arguments": map[string]any{"input": "hello through the tunnel"}},
			wantText:  "hello through the tunnel",
		},
		{
			requestID: "embedded-uppercase",
			method:    "tools/call",
			params:    map[string]any{"name": "uppercase", "arguments": map[string]any{"input": "openai tunnel"}},
			wantText:  "OPENAI TUNNEL",
		},
	}
	if initialize {
		steps = append([]requestStep{
			{
				requestID: "embedded-initialize",
				method:    "initialize",
				params: map[string]any{
					"protocolVersion": protocolVersion,
					"capabilities":    map[string]any{},
					"clientInfo":      map[string]any{"name": "embedded-stub-e2e", "version": "1.0.0"},
				},
			},
			{requestID: "embedded-initialized", method: "notifications/initialized"},
		}, steps[1:]...)
	}
	ready := make(chan struct{})
	commands := make([]mocktunnelservice.CommandResponse, 0, len(steps))
	for _, step := range steps {
		params := map[string]any{}
		if !initialize {
			params["_meta"] = map[string]any{
				"io.modelcontextprotocol/protocolVersion":    protocolVersion,
				"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "embedded-stub-e2e", "version": "1.0.0"},
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			}
		}
		maps.Copy(params, step.params)
		request := map[string]any{
			"jsonrpc": "2.0",
			"id":      step.requestID,
			"method":  step.method,
			"params":  params,
		}
		if step.method == "notifications/initialized" {
			delete(request, "id")
		}
		payload, err := json.Marshal(request)
		require.NoError(t, err)
		headers := http.Header{
			"Accept":               {"application/json, text/event-stream"},
			"Content-Type":         {"application/json"},
			"Mcp-Protocol-Version": {protocolVersion},
			"Mcp-Method":           {step.method},
		}
		if name, ok := step.params["name"].(string); ok {
			headers.Set("Mcp-Name", name)
		}
		commands = append(commands, mocktunnelservice.CommandResponse{
			Command:      mocktunnelservice.NewCommand(step.requestID, payload, headers),
			DeliverAfter: ready,
			ExpectedResponses: []mocktunnelservice.ExpectedResponse{{
				RequestID: step.requestID,
			}},
		})
	}
	// No step propagates session headers. The initialization case exercises a
	// complete legacy handshake; the discovery case starts with modern metadata.
	controlPlane := mocktunnelservice.NewMockTunnelService(
		mocktunnelservice.WithAPIKey(runtimeArtifactAPIKey),
		mocktunnelservice.WithTunnelID(runtimeArtifactTunnelID),
		mocktunnelservice.WithCommandResponses(commands...),
	)
	controlPlane.Start(t)
	binary := buildRuntimeArtifact(t, "./cmd/client", "tunnel-client", "full")
	healthURLFile := filepath.Join(t.TempDir(), "health.url")
	inheritedMainCommand := ""
	if embeddedFlag == "--embedded-stateless-mcp-stub" {
		inheritedMainCommand = "command=embedded-ignored-stdio-target,channel=main"
	}
	proc := startRuntimeArtifactWithEnv(t, binary, map[string]string{
		"MCP_COMMAND":    inheritedMainCommand,
		"MCP_SERVER_URL": "",
	},
		"run",
		embeddedFlag,
		"--embedded-mcp-listen-addr", "127.0.0.1:0",
		"--embedded-mcp-server-name", "embedded-e2e",
		"--embedded-mcp-server-version", "1.0.0",
		"--control-plane.base-url", controlPlane.BaseURL().String(),
		"--control-plane.tunnel-id", runtimeArtifactTunnelID,
		"--health.listen-addr", "127.0.0.1:0",
		"--health.url-file", healthURLFile,
		"--log.level", "info",
		"--log.format", "struct-text",
	)
	healthBaseURL := waitForRuntimeArtifactHealthURL(t, proc, healthURLFile)
	waitForRuntimeArtifactOutput(t, proc, "embedded MCP readiness", runtimeArtifactMCPReadySignal, runtimeArtifactOAuthReadySignal)
	close(ready)
	waitForRuntimeArtifactIdle(t, proc, controlPlane)

	wantServerInfo := `{"version":1,"channels":[{"name":"main"}]}`
	if embeddedFlag == "--embedded-stateless-mcp-stub" {
		wantServerInfo = `{"version":2,"channels":[{"name":"main","stateless":true}]}`
	}
	pollCount := 0
	for _, request := range controlPlane.ReceivedHTTPRequests() {
		if request.Method == http.MethodGet && strings.HasSuffix(request.Path, "/poll") {
			pollCount++
			require.Equal(t, wantServerInfo, request.Headers.Get("X-Tunnel-MCP-Server-Info"))
		}
	}
	require.Positive(t, pollCount, "expected actual-binary control-plane polls")

	responses := controlPlane.ReceivedResponses(mocktunnelservice.ResponseMatchMatched)
	require.Len(t, responses, len(steps))
	require.Len(t, controlPlane.DeliveredCommands(), len(steps))
	for i, response := range responses {
		step := steps[i]
		require.Equal(t, step.requestID, response.RequestID)
		require.Empty(t, response.ResponseHeaders.Get("Mcp-Session-Id"), step.method)
		if step.method == "notifications/initialized" {
			require.Equal(t, string(wiretypes.ResponsePayloadNotifyAck), response.ResponseType)
			require.GreaterOrEqual(t, response.ResponseCode, http.StatusOK)
			require.Less(t, response.ResponseCode, http.StatusMultipleChoices)
			require.Empty(t, response.JSONResponse)
			continue
		}
		require.Equal(t, string(wiretypes.ResponsePayloadJSONRPC), response.ResponseType)
		require.Equal(t, http.StatusOK, response.ResponseCode, string(response.JSONResponse))
		var envelope struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      string          `json:"id"`
			Result  map[string]any  `json:"result"`
			Error   json.RawMessage `json:"error"`
		}
		require.NoError(t, json.Unmarshal(response.JSONResponse, &envelope))
		require.Equal(t, "2.0", envelope.JSONRPC)
		require.Equal(t, step.requestID, envelope.ID)
		require.Empty(t, envelope.Error, string(response.JSONResponse))
		if !initialize {
			require.Equal(t, "complete", envelope.Result["resultType"], step.method)
		}
		switch step.method {
		case "initialize":
			require.Equal(t, protocolVersion, envelope.Result["protocolVersion"])
			require.Equal(t, map[string]any{"name": "embedded-e2e", "version": "1.0.0"}, envelope.Result["serverInfo"])
		case "server/discover":
			require.Contains(t, envelope.Result["supportedVersions"], protocolVersion)
		case "tools/list":
			tools, ok := envelope.Result["tools"].([]any)
			require.True(t, ok)
			names := make([]string, 0, len(tools))
			for _, tool := range tools {
				entry, ok := tool.(map[string]any)
				require.True(t, ok)
				name, ok := entry["name"].(string)
				require.True(t, ok)
				names = append(names, name)
			}
			require.ElementsMatch(t, []string{"server_info", "echo", "uppercase"}, names)
		case "tools/call":
			require.NotEqual(t, true, envelope.Result["isError"])
			require.Equal(t, []any{map[string]any{"type": "text", "text": step.wantText}}, envelope.Result["content"])
		}
	}
	status, body := runtimeArtifactResponse(t, &http.Client{Timeout: 2 * time.Second}, healthBaseURL+"/readyz")
	require.Equalf(t, http.StatusOK, status, "embedded client readiness: %s\n%s", body, proc.output.String())
	_ = proc.stop()
}

func TestRuntimeOAuthStdioHarpoonMultiChannelConfigProfilePID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stdio test helper uses bash")
	}
	t.Parallel()

	targetCalled := make(chan struct{}, 1)
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case targetCalled <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("runtime-harpoon-ok"))
	}))
	t.Cleanup(targetServer.Close)

	mcpServer := mockmcpserver.NewMockMCPServer(
		mockmcpserver.WithOAuthDiscoveryResources(),
	)
	mcpServer.Start(t)

	commands := []mocktunnelservice.CommandResponse{
		runtimeArtifactOAuthCommand(t),
		runtimeArtifactChannelCommandResponse(
			t,
			"runtime-artifact-stdio-init",
			"stdio",
			runtimeArtifactInitializePayload("stdio-init"),
			string(wiretypes.ResponsePayloadJSONRPC),
		),
		runtimeArtifactChannelCommandResponse(
			t,
			"runtime-artifact-stdio-ready",
			"stdio",
			runtimeArtifactInitializedPayload(),
			string(wiretypes.ResponsePayloadNotifyAck),
		),
		runtimeArtifactChannelCommandResponse(
			t,
			"runtime-artifact-stdio-tool",
			"stdio",
			json.RawMessage(`{"jsonrpc":"2.0","id":"stdio-tool","method":"tools/call","params":{"name":"hello","arguments":{"name":"Ada"}}}`),
			string(wiretypes.ResponsePayloadJSONRPC),
		),
		runtimeArtifactChannelCommandResponse(
			t,
			"runtime-artifact-harpoon-init",
			"harpoon",
			runtimeArtifactInitializePayload("harpoon-init"),
			string(wiretypes.ResponsePayloadJSONRPC),
		),
		runtimeArtifactChannelCommandResponse(
			t,
			"runtime-artifact-harpoon-ready",
			"harpoon",
			runtimeArtifactInitializedPayload(),
			string(wiretypes.ResponsePayloadNotifyAck),
		),
		runtimeArtifactChannelCommandResponse(
			t,
			"runtime-artifact-harpoon-call",
			"harpoon",
			json.RawMessage(`{"jsonrpc":"2.0","id":"harpoon-call","method":"tools/call","params":{"name":"call_target","arguments":{"label":"seed","method":"GET","headers":{}}}}`),
			string(wiretypes.ResponsePayloadJSONRPC),
		),
	}
	controlPlane := mocktunnelservice.NewMockTunnelService(
		mocktunnelservice.WithAPIKey(runtimeArtifactAPIKey),
		mocktunnelservice.WithTunnelID(runtimeArtifactTunnelID),
		mocktunnelservice.WithInitializationPhaseCommandsWithoutSessionHeaders(),
		mocktunnelservice.WithCommandResponses(commands...),
	)
	controlPlane.Start(t)

	binary := buildRuntimeArtifact(t, "./cmd/client-runtime", "tunnel-client-runtime", "runtime")
	profileDir := t.TempDir()
	profileName := "runtime-acceptance"
	profilePath := filepath.Join(profileDir, profileName+".yaml")
	healthURLFile := filepath.Join(t.TempDir(), "health.url")
	pidFile := filepath.Join(t.TempDir(), "runtime.pid")
	stdioArgs := mockmcpserver.StdioServerCommand(t)
	stdioCommand := strings.Join([]string{
		runtimeArtifactCommandQuote(stdioArgs[0]),
		runtimeArtifactCommandQuote(stdioArgs[1]),
	}, " ")
	profile := strings.Join([]string{
		"config_version: 1",
		"control_plane:",
		"  base_url: " + runtimeArtifactYAMLScalar(controlPlane.BaseURL().String()),
		"  tunnel_id: " + runtimeArtifactYAMLScalar(runtimeArtifactTunnelID),
		"  api_key: env:CONTROL_PLANE_API_KEY",
		"  poll_channels:",
		"    - main",
		"    - stdio",
		"    - harpoon",
		"mcp:",
		"  server_urls:",
		"    - channel: main",
		"      url: " + runtimeArtifactYAMLScalar(mcpServer.BaseURL().String()),
		"  commands:",
		"    - channel: stdio",
		"      command: " + runtimeArtifactYAMLScalar(stdioCommand),
		"harpoon:",
		"  allow_plaintext_http: true",
		"  targets:",
		"    - label: seed",
		"      url: " + runtimeArtifactYAMLScalar(targetServer.URL),
		"health:",
		"  listen_addr: 127.0.0.1:0",
		"  url_file: " + runtimeArtifactYAMLScalar(healthURLFile),
		"process:",
		"  pid_file: " + runtimeArtifactYAMLScalar(pidFile),
		"admin_ui:",
		"  open_browser: false",
		"log:",
		"  level: info",
		"  format: struct-text",
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(profilePath, []byte(profile), 0o600))

	proc := startRuntimeArtifact(
		t,
		binary,
		"run",
		"--profile",
		profileName,
		"--profile-dir",
		profileDir,
	)
	healthBaseURL := waitForRuntimeArtifactHealthURL(t, proc, healthURLFile)
	waitForRuntimeArtifactOutput(t, proc, "PID file", runtimeArtifactPIDFileSignal)
	pidBytes, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	require.NoError(t, err)
	require.Equal(t, proc.cmd.Process.Pid, pid)

	waitForRuntimeArtifactIdle(t, proc, controlPlane)
	assertRuntimeArtifactHealthSurface(
		t,
		proc,
		healthBaseURL,
		runtimeArtifactMCPReadySignal,
		runtimeArtifactOAuthReadySignal,
	)
	require.Len(
		t,
		controlPlane.ReceivedResponses(mocktunnelservice.ResponseMatchMatched),
		9,
		"main OAuth, stdio, and Harpoon channel commands should all complete",
	)
	select {
	case <-targetCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("runtime Harpoon channel did not call its configured target")
	}

	_ = proc.stop()
	_, err = os.Stat(pidFile)
	require.ErrorIs(t, err, os.ErrNotExist, "runtime should remove its PID file on shutdown")
}

func TestRuntimeStdioTraceAndTimingCompatibility(t *testing.T) {
	runtimeSkipUnixSignals(t)
	t.Parallel()

	subjects := runtimeSubjectsWithBinaries(t, runtimeFullSubject(), runtimeCustomerSubject(), runtimeCloudflaredSubject())
	for _, tc := range []struct {
		name, env, flag string
		wantTrace       bool
	}{
		{name: "default-off"},
		{name: "enabled", env: "true", wantTrace: true},
		{name: "explicit-false", env: "true", flag: "false"},
	} {
		for _, subject := range subjects {
			t.Run(tc.name+"/"+subject.name, func(t *testing.T) {
				t.Parallel()
				controlPlane := newRuntimeTraceTimingControlPlane(t, "runtime-trace-stdio-tool", "hello", false)
				healthFile := filepath.Join(t.TempDir(), "health.url")
				messageLog := filepath.Join(t.TempDir(), "mcp.messages")
				stdioArgs := mockmcpserver.StdioServerCommand(t)
				commandParts := make([]string, len(stdioArgs))
				for i, arg := range stdioArgs {
					commandParts[i] = runtimeArtifactCommandQuote(arg)
				}
				args := runtimeArtifactStdioArgs(controlPlane, healthFile, strings.Join(commandParts, " "))
				env := map[string]string{"MOCK_MCP_RAW_MESSAGE_LOG": messageLog}
				if tc.env != "" {
					env["MCP_FORWARD_TRACE_CONTEXT"] = tc.env
				}
				if tc.flag != "" {
					args = append(args, "--mcp.forward-trace-context="+tc.flag)
				}
				proc := startRuntimeArtifactWithEnv(t, subject.binary, env, args...)
				healthBaseURL := waitForRuntimeArtifactHealthURL(t, proc, healthFile)
				waitForRuntimeArtifactIdle(t, proc, controlPlane)
				waitForRuntimeArtifactOutput(t, proc, "stdio readiness", runtimeArtifactStdioReadySignal)
				client := &http.Client{Timeout: 2 * time.Second}
				defer client.CloseIdleConnections()
				require.Equal(t, http.StatusOK, runtimeArtifactStatus(t, client, healthBaseURL+"/readyz"))
				assertRuntimeArtifactStdioToolCall(t, controlPlane)
				assertRuntimeTerminalTiming(t, controlPlane, "runtime-trace-stdio-tool", "stdio")
				messages, err := os.ReadFile(messageLog)
				require.NoError(t, err)
				matched := 0
				for body := range strings.SplitSeq(string(messages), "\n") {
					if assertRuntimeTraceMetadata(t, []byte(body), tc.wantTrace) {
						matched++
					}
				}
				require.Equal(t, 1, matched, "one traced tools/call should reach the stdio child")
				require.NoError(t, proc.stop())
			})
		}
	}
}

type runtimeStdioMCPHealth struct {
	Status  string `json:"status"`
	State   string `json:"state"`
	Details struct {
		ChildGeneration     string `json:"child_generation"`
		InitializeEpoch     uint64 `json:"initialize_epoch"`
		ServerDiscoverEpoch uint64 `json:"server_discover_epoch"`
		Initialize          struct {
			OK bool `json:"ok"`
		} `json:"initialize"`
		ServerDiscover *struct {
			OK                bool     `json:"ok"`
			SupportedVersions []string `json:"supported_versions"`
			CapabilityNames   []string `json:"capability_names"`
		} `json:"server_discover"`
		ToolsList struct {
			OK        bool     `json:"ok"`
			Complete  bool     `json:"complete"`
			ToolNames []string `json:"tool_names"`
		} `json:"tools_list"`
	} `json:"details"`
}

// TestRuntimeStdioModernDiscoveryHealthCompatibility verifies that every
// shipped host binary derives health from the real modern stdio exchange while
// keeping the legacy initialization gate closed.
func TestRuntimeStdioModernDiscoveryHealthCompatibility(t *testing.T) {
	runtimeSkipUnixSignals(t)
	t.Parallel()

	subjects := runtimeSubjectsWithBinaries(t, runtimeFullSubject(), runtimeCustomerSubject(), runtimeCloudflaredSubject())
	for _, subject := range subjects {
		t.Run(subject.name, func(t *testing.T) {
			t.Parallel()
			discoverGate := make(chan struct{})
			toolsGate := make(chan struct{})
			var discoverOnce, toolsOnce sync.Once
			t.Cleanup(func() {
				discoverOnce.Do(func() { close(discoverGate) })
				toolsOnce.Do(func() { close(toolsGate) })
			})
			modernCommand := func(requestID, method string, gate <-chan struct{}) mocktunnelservice.CommandResponse {
				payload, err := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      requestID,
					"method":  method,
					"params": map[string]any{"_meta": map[string]any{
						"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
						"io.modelcontextprotocol/clientCapabilities": map[string]any{},
					}},
				})
				require.NoError(t, err)
				return mocktunnelservice.CommandResponse{
					Command:      mocktunnelservice.NewCommand(requestID, payload, nil),
					DeliverAfter: gate,
					ExpectedResponses: []mocktunnelservice.ExpectedResponse{{
						RequestID: requestID,
					}},
				}
			}
			controlPlane := mocktunnelservice.NewMockTunnelService(
				mocktunnelservice.WithAPIKey(runtimeArtifactAPIKey),
				mocktunnelservice.WithTunnelID(runtimeArtifactTunnelID),
				mocktunnelservice.WithCommandResponses(
					modernCommand("runtime-modern-discover", "server/discover", discoverGate),
					modernCommand("runtime-modern-tools", "tools/list", toolsGate),
				),
			)
			controlPlane.Start(t)

			healthURLFile := filepath.Join(t.TempDir(), "health.url")
			messageLog := filepath.Join(t.TempDir(), "mcp.messages")
			stdioArgs := mockmcpserver.StdioServerCommand(t)
			commandParts := make([]string, len(stdioArgs))
			for i, arg := range stdioArgs {
				commandParts[i] = runtimeArtifactCommandQuote(arg)
			}
			proc := startRuntimeArtifactWithEnv(
				t,
				subject.binary,
				map[string]string{"MOCK_MCP_RAW_MESSAGE_LOG": messageLog},
				runtimeArtifactStdioArgs(controlPlane, healthURLFile, strings.Join(commandParts, " "))...,
			)
			healthBaseURL := waitForRuntimeArtifactHealthURL(t, proc, healthURLFile)
			waitForRuntimeArtifactOutput(t, proc, "stdio readiness", runtimeArtifactStdioReadySignal)
			if len(subject.startupSignals) > 0 {
				waitForRuntimeArtifactOutput(t, proc, "completed startup", subject.startupSignals...)
			}

			client := &http.Client{Timeout: 2 * time.Second}
			defer client.CloseIdleConnections()
			readHealth := func() runtimeStdioMCPHealth {
				t.Helper()
				status, body := runtimeArtifactResponse(t, client, healthBaseURL+"/health/mcp")
				require.Equalf(t, http.StatusOK, status, "MCP health response: %s\n%s", body, proc.output.String())
				var snapshot runtimeStdioMCPHealth
				require.NoError(t, json.Unmarshal([]byte(body), &snapshot))
				return snapshot
			}
			before := readHealth()
			require.Equal(t, "unknown", before.Status)
			require.False(t, before.Details.Initialize.OK)

			ctx, cancel := context.WithTimeout(t.Context(), runtimeArtifactSignalTimeout)
			defer cancel()
			discoverOnce.Do(func() { close(discoverGate) })
			require.NoErrorf(t, controlPlane.WaitForResponses(ctx, 1), "modern discovery did not complete: %s", proc.output.String())
			discovered := readHealth()
			require.Equal(t, "ok", discovered.Status)
			require.Equal(t, "server_discovered", discovered.State)
			require.NotEmpty(t, discovered.Details.ChildGeneration)
			require.Zero(t, discovered.Details.InitializeEpoch)
			require.False(t, discovered.Details.Initialize.OK)
			require.Equal(t, uint64(1), discovered.Details.ServerDiscoverEpoch)
			require.NotNil(t, discovered.Details.ServerDiscover)
			require.True(t, discovered.Details.ServerDiscover.OK)
			require.Equal(t, []string{"2026-07-28"}, discovered.Details.ServerDiscover.SupportedVersions)
			require.Equal(t, []string{"tools"}, discovered.Details.ServerDiscover.CapabilityNames)
			require.False(t, discovered.Details.ToolsList.OK)

			toolsOnce.Do(func() { close(toolsGate) })
			require.NoErrorf(t, controlPlane.WaitForResponses(ctx, 2), "modern tools/list did not complete: %s", proc.output.String())
			catalog := readHealth()
			require.Equal(t, "ok", catalog.Status)
			require.Equal(t, "discovered", catalog.State)
			require.Equal(t, discovered.Details.ChildGeneration, catalog.Details.ChildGeneration)
			require.Zero(t, catalog.Details.InitializeEpoch)
			require.False(t, catalog.Details.Initialize.OK)
			require.True(t, catalog.Details.ToolsList.OK)
			require.True(t, catalog.Details.ToolsList.Complete)
			require.Equal(t, []string{"hello"}, catalog.Details.ToolsList.ToolNames)

			messages, err := os.ReadFile(messageLog)
			require.NoError(t, err)
			var methods []string
			for line := range strings.SplitSeq(strings.TrimSpace(string(messages)), "\n") {
				var request struct {
					Method string `json:"method"`
				}
				require.NoError(t, json.Unmarshal([]byte(line), &request))
				methods = append(methods, request.Method)
			}
			require.Equal(t, []string{"server/discover", "tools/list"}, methods)
			require.Empty(t, controlPlane.ReceivedResponses(mocktunnelservice.ResponseMatchUnexpected))
			require.NoErrorf(t, proc.stop(), "%s did not shut down cleanly; output:\n%s", subject.name, proc.output.String())
		})
	}
}

func TestRuntimeStdioCommandKeepsShellMetacharactersLiteral(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stdio test helper uses bash")
	}
	t.Parallel()

	controlPlane := newRuntimeArtifactStdioControlPlane(t)
	binary := buildRuntimeArtifact(t, "./cmd/client-runtime", "tunnel-client-runtime", "runtime")
	healthURLFile := filepath.Join(t.TempDir(), "health.url")
	markerPath := filepath.Join(t.TempDir(), "shell-marker")
	stdioArgs := mockmcpserver.StdioServerCommand(t)
	rawCommand := strings.Join([]string{
		runtimeArtifactCommandQuote(stdioArgs[0]),
		runtimeArtifactCommandQuote(stdioArgs[1]),
		";",
		"touch",
		runtimeArtifactCommandQuote(markerPath),
	}, " ")

	proc := startRuntimeArtifact(t, binary, runtimeArtifactStdioArgs(controlPlane, healthURLFile, rawCommand)...)
	healthBaseURL := waitForRuntimeArtifactHealthURL(t, proc, healthURLFile)
	waitForRuntimeArtifactIdle(t, proc, controlPlane)
	assertRuntimeArtifactHealthSurface(t, proc, healthBaseURL, runtimeArtifactStdioReadySignal)
	assertRuntimeArtifactStdioToolCall(t, controlPlane)

	_, err := os.Stat(markerPath)
	require.ErrorIs(t, err, os.ErrNotExist, "stdio command metacharacters must remain literal argv")
	_ = proc.stop()
}

func TestRuntimeCloudflared(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake cloudflared wrapper uses a POSIX shell")
	}
	t.Parallel()

	controlPlane, mcpServer := newRuntimeArtifactMocks(t)
	binary := buildRuntimeArtifact(t, "./cmd/client-runtime-cloudflared", "tunnel-client-runtime-cloudflared", "runtime-cloudflared")
	healthURLFile := filepath.Join(t.TempDir(), "health.url")
	exitFile := filepath.Join(t.TempDir(), "cloudflared.exit")
	startedFile := filepath.Join(t.TempDir(), "cloudflared.started")
	cloudflaredPath := writeRuntimeArtifactCloudflaredWrapper(t)

	args := append(runtimeArtifactArgs(controlPlane, mcpServer, healthURLFile),
		"--cloudflared.path", cloudflaredPath,
	)
	proc := startRuntimeArtifactWithEnv(t, binary, map[string]string{
		"CLOUDFLARED_TUNNEL_TOKEN":           "runtime-artifact-cloudflared-token",
		"GO_WANT_RUNTIME_CLOUDFLARED_HELPER": "1",
		"RUNTIME_E2E_HELPER_BINARY":          os.Args[0],
		"RUNTIME_CLOUDFLARED_EXIT_FILE":      exitFile,
		"RUNTIME_CLOUDFLARED_STARTED_FILE":   startedFile,
	}, args...)

	waitForRuntimeArtifactOutput(t, proc, "cloudflared readiness", runtimeArtifactCloudflaredReadySignal)
	_, err := os.Stat(startedFile)
	require.NoError(t, err, "fake cloudflared startup marker should exist after readiness")
	healthBaseURL := waitForRuntimeArtifactHealthURL(t, proc, healthURLFile)
	waitForRuntimeArtifactIdle(t, proc, controlPlane)
	assertRuntimeArtifactHealthSurface(
		t,
		proc,
		healthBaseURL,
		runtimeArtifactMCPReadySignal,
		runtimeArtifactOAuthReadySignal,
		runtimeArtifactCloudflaredReadySignal,
	)
	assertRuntimeArtifactToolCall(t, controlPlane, mcpServer)

	require.NoError(t, os.WriteFile(exitFile, []byte("exit\n"), 0o600))
	err, ok := proc.wait(10 * time.Second)
	require.Truef(t, ok, "runtime-cloudflared did not observe fake companion exit; output:\n%s", proc.output.String())
	require.Error(t, err)
	require.Contains(t, proc.output.String(), "cloudflared supervision failed")
}

func newRuntimeArtifactMocks(t *testing.T) (*mocktunnelservice.MockTunnelService, *mockmcpserver.MockMCPServer) {
	t.Helper()

	return newRuntimeArtifactMocksWithMCPOptions(t)
}

// newRuntimeArtifactMocksWithMCPOptions keeps the standard host-binary fixture
// script canonical while allowing compatibility scenarios to vary only the MCP
// transport surface under test (for example TLS or required headers).
func newRuntimeArtifactMocksWithMCPOptions(
	t *testing.T,
	extraMCPOptions ...mockmcpserver.Option,
) (*mocktunnelservice.MockTunnelService, *mockmcpserver.MockMCPServer) {
	t.Helper()

	mcpOptions := []mockmcpserver.Option{
		mockmcpserver.WithOAuthDiscoveryResources(),
		mockmcpserver.WithCalls(mockmcpserver.Call{
			Tool:   "echo",
			Result: json.RawMessage("{\"ok\":true}"),
		}),
	}
	mcpOptions = append(mcpOptions, extraMCPOptions...)
	mcpServer := mockmcpserver.NewMockMCPServer(mcpOptions...)
	mcpServer.Start(t)

	toolCommand := mocktunnelservice.CommandResponse{
		Command: mocktunnelservice.NewCommand(
			"runtime-artifact-tool",
			json.RawMessage("{\"jsonrpc\":\"2.0\",\"id\":\"runtime-artifact-call\",\"method\":\"tools/call\",\"params\":{\"name\":\"echo\",\"arguments\":{\"name\":\"Ada\"}}}"),
			nil,
		),
		ExpectedResponses: []mocktunnelservice.ExpectedResponse{{
			RequestID: "runtime-artifact-tool",
			Assert: func(tb testing.TB, response mocktunnelservice.ReceivedResponse) {
				target := tb
				if target == nil {
					target = t
				}
				if response.ResponseType != string(wiretypes.ResponsePayloadJSONRPC) {
					target.Fatalf("tool response type = %q, want %q", response.ResponseType, wiretypes.ResponsePayloadJSONRPC)
				}
				if response.ResponseCode != http.StatusOK {
					target.Fatalf("tool response code = %d, want %d", response.ResponseCode, http.StatusOK)
				}
				if len(response.JSONResponse) == 0 {
					target.Fatal("tool response missing JSON-RPC payload")
				}
			},
		}},
	}
	controlPlane := mocktunnelservice.NewMockTunnelService(
		mocktunnelservice.WithAPIKey(runtimeArtifactAPIKey),
		mocktunnelservice.WithTunnelID(runtimeArtifactTunnelID),
		mocktunnelservice.WithSessionHeaderPropagation(),
		mocktunnelservice.WithInitializationPhaseCommands(),
		mocktunnelservice.WithCommandResponses(toolCommand),
	)
	controlPlane.Start(t)
	return controlPlane, mcpServer
}

func newRuntimeArtifactStdioControlPlane(t *testing.T) *mocktunnelservice.MockTunnelService {
	t.Helper()

	toolCommand := mocktunnelservice.CommandResponse{
		Command: mocktunnelservice.NewCommand(
			"runtime-artifact-stdio-tool",
			json.RawMessage("{\"jsonrpc\":\"2.0\",\"id\":\"runtime-artifact-stdio-call\",\"method\":\"tools/call\",\"params\":{\"name\":\"hello\",\"arguments\":{\"name\":\"Ada\"}}}"),
			nil,
		),
		ExpectedResponses: []mocktunnelservice.ExpectedResponse{{
			RequestID: "runtime-artifact-stdio-tool",
			Assert: func(tb testing.TB, response mocktunnelservice.ReceivedResponse) {
				target := tb
				if target == nil {
					target = t
				}
				if response.ResponseType != string(wiretypes.ResponsePayloadJSONRPC) {
					target.Fatalf("stdio tool response type = %q, want %q", response.ResponseType, wiretypes.ResponsePayloadJSONRPC)
				}
				if response.ResponseCode != http.StatusOK {
					target.Fatalf("stdio tool response code = %d, want %d", response.ResponseCode, http.StatusOK)
				}
			},
		}},
	}
	controlPlane := mocktunnelservice.NewMockTunnelService(
		mocktunnelservice.WithAPIKey(runtimeArtifactAPIKey),
		mocktunnelservice.WithTunnelID(runtimeArtifactTunnelID),
		mocktunnelservice.WithInitializationPhaseCommandsWithoutSessionHeaders(),
		mocktunnelservice.WithCommandResponses(toolCommand),
	)
	controlPlane.Start(t)
	return controlPlane
}

func runtimeArtifactOAuthCommand(t *testing.T) mocktunnelservice.CommandResponse {
	t.Helper()
	const requestID = "runtime-artifact-oauth"
	return mocktunnelservice.CommandResponse{
		Command: mocktunnelservice.NewOAuthDiscoveryCommand(requestID, nil),
		ExpectedResponses: []mocktunnelservice.ExpectedResponse{{
			RequestID: requestID,
			Assert: func(tb testing.TB, response mocktunnelservice.ReceivedResponse) {
				target := tb
				if target == nil {
					target = t
				}
				if response.ResponseType != string(wiretypes.ResponsePayloadOAuth) {
					target.Fatalf("OAuth response type = %q, want %q", response.ResponseType, wiretypes.ResponsePayloadOAuth)
				}
				if response.ResponseCode != http.StatusOK {
					target.Fatalf("OAuth response code = %d, want %d", response.ResponseCode, http.StatusOK)
				}
				var payload map[string]any
				if err := json.Unmarshal(response.JSONResponse, &payload); err != nil {
					target.Fatalf("decode OAuth response: %v", err)
				}
				if payload["resource"] == "" {
					target.Fatalf("OAuth response is missing resource metadata: %v", payload)
				}
			},
		}},
	}
}

func runtimeArtifactChannelCommandResponse(
	t *testing.T,
	requestID string,
	channel string,
	payload json.RawMessage,
	responseType string,
) mocktunnelservice.CommandResponse {
	t.Helper()
	return mocktunnelservice.CommandResponse{
		Command: runtimeArtifactChannelCommand(requestID, channel, payload),
		ExpectedResponses: []mocktunnelservice.ExpectedResponse{{
			RequestID: requestID,
			Assert: func(tb testing.TB, response mocktunnelservice.ReceivedResponse) {
				target := tb
				if target == nil {
					target = t
				}
				if response.ResponseType != responseType {
					target.Fatalf("response type for %s = %q, want %q", requestID, response.ResponseType, responseType)
				}
				if responseType == string(wiretypes.ResponsePayloadNotifyAck) {
					if response.ResponseCode != http.StatusOK && response.ResponseCode != http.StatusNoContent {
						target.Fatalf(
							"notification response code for %s = %d, want %d or %d",
							requestID,
							response.ResponseCode,
							http.StatusOK,
							http.StatusNoContent,
						)
					}
					return
				}
				if response.ResponseCode != http.StatusOK {
					target.Fatalf("response code for %s = %d, want %d", requestID, response.ResponseCode, http.StatusOK)
				}
			},
		}},
	}
}

func runtimeArtifactChannelCommand(requestID, channel string, payload json.RawMessage) json.RawMessage {
	command := map[string]any{
		"command_type": "jsonrpc",
		"request_id":   requestID,
		"jsonrpc":      payload,
		"created_at":   time.Now().UTC().Format(time.RFC3339),
		"shard_token":  requestID,
		"channel":      channel,
	}
	encoded, _ := json.Marshal(command)
	return json.RawMessage(encoded)
}

func runtimeArtifactInitializePayload(id string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"jsonrpc":"2.0","id":%q,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"runtime-e2e","version":"0.0.1"}}}`,
		id,
	))
}

func runtimeArtifactInitializedPayload() json.RawMessage {
	return json.RawMessage(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)
}

func runtimeArtifactYAMLScalar(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func runtimeArtifactArgs(controlPlane *mocktunnelservice.MockTunnelService, mcpServer *mockmcpserver.MockMCPServer, healthURLFile string) []string {
	return []string{
		"run",
		"--control-plane.base-url", controlPlane.BaseURL().String(),
		"--control-plane.tunnel-id", runtimeArtifactTunnelID,
		"--mcp.server-url", mcpServer.BaseURL().String(),
		"--health.listen-addr", "127.0.0.1:0",
		"--health.url-file", healthURLFile,
		"--log.level", "info",
		"--log.format", "struct-text",
	}
}

func runtimeArtifactStdioArgs(controlPlane *mocktunnelservice.MockTunnelService, healthURLFile, command string) []string {
	return []string{
		"run",
		"--control-plane.base-url", controlPlane.BaseURL().String(),
		"--control-plane.tunnel-id", runtimeArtifactTunnelID,
		"--mcp.command", command,
		"--health.listen-addr", "127.0.0.1:0",
		"--health.url-file", healthURLFile,
		"--log.level", "debug",
		"--log.format", "struct-text",
	}
}

func runtimeArtifactCommandQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func buildRuntimeArtifact(t *testing.T, packagePath, binaryName, flavor string) string {
	t.Helper()

	if binaryPath := runtimeArtifactBazelBinary(t, packagePath); binaryPath != "" {
		return binaryPath
	}

	runtimeArtifactBuilds.Lock()
	defer runtimeArtifactBuilds.Unlock()
	key := runtimeArtifactBuildKey{packagePath: packagePath, binaryName: binaryName, flavor: flavor}
	if binaryPath := runtimeArtifactBuilds.paths[key]; binaryPath != "" {
		return binaryPath
	}

	buildDir, err := os.MkdirTemp("", "tunnel-client-runtime-build-")
	require.NoError(t, err)
	runtimeArtifactBuilds.dirs = append(runtimeArtifactBuilds.dirs, buildDir)
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(buildDir, binaryName)
	cmd := exec.Command(
		"go",
		"build",
		"-trimpath",
		"-buildvcs=false",
		"-ldflags",
		"-X github.com/openai/tunnel-client/pkg/version.Flavor="+flavor,
		"-o",
		binaryPath,
		packagePath,
	)
	cmd.Dir = runtimeArtifactModuleRoot(t)
	// Keep the caller's build cache across temporary test checkouts.
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	output, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "build %s:\n%s", packagePath, output)
	runtimeArtifactBuilds.paths[key] = binaryPath
	return binaryPath
}

func runtimeArtifactBazelBinary(t *testing.T, packagePath string) string {
	t.Helper()

	testSrcDir := os.Getenv("TEST_SRCDIR")
	if testSrcDir == "" {
		return ""
	}

	targetName := map[string]string{
		"./cmd/client":                     "client_public",
		"./cmd/client-runtime":             "client_runtime",
		"./cmd/client-runtime-cloudflared": "client_runtime_cloudflared",
	}[packagePath]
	require.NotEmptyf(t, targetName, "missing Bazel runtime artifact mapping for %q", packagePath)

	workspaces := []string{os.Getenv("TEST_WORKSPACE"), "_main"}
	for _, workspace := range workspaces {
		if workspace == "" {
			continue
		}
		binaryPath := filepath.Join(
			testSrcDir,
			workspace,
			"api",
			"tunnel-client",
			strings.TrimPrefix(packagePath, "./"),
			targetName,
		)
		if runtime.GOOS == "windows" {
			binaryPath += ".exe"
		}
		if info, err := os.Stat(binaryPath); err == nil && info.Mode().IsRegular() {
			return binaryPath
		}
	}

	t.Fatalf("Bazel runtime artifact for %s was not present in test runfiles", packagePath)
	return ""
}

func runtimeArtifactModuleRoot(t *testing.T) string {
	t.Helper()
	// Go runs tests from the package directory.
	root, err := filepath.Abs("..")
	require.NoError(t, err)
	return root
}

type runtimeArtifactProcess struct {
	cmd    *exec.Cmd
	output *runtimeArtifactOutput
	done   chan struct{}

	mu      sync.Mutex
	waitErr error
}

func startRuntimeArtifact(t *testing.T, binary string, args ...string) *runtimeArtifactProcess {
	t.Helper()
	return startRuntimeArtifactWithEnv(t, binary, nil, args...)
}

func startRuntimeArtifactWithEnv(t *testing.T, binary string, overrides map[string]string, args ...string) *runtimeArtifactProcess {
	t.Helper()

	// The full client warms up its Codex bridge on startup. Give every process
	// its own protocol fixture instead of launching a developer's installed
	// Codex against shared configuration while compatibility tests run in parallel.
	overrides = copyRuntimeEnvironment(overrides)
	_, explicitCommand := overrides["TUNNEL_CLIENT_CODEX_APP_SERVER_COMMAND"]
	_, explicitExecutable := overrides["TUNNEL_CLIENT_CODEX_APP_SERVER_CMD"]
	if !explicitCommand && !explicitExecutable {
		helper, err := os.Executable()
		require.NoError(t, err)
		overrides["TUNNEL_CLIENT_CODEX_APP_SERVER_CMD"] = helper
		overrides["TUNNEL_CLIENT_CODEX_APP_SERVER_ARGS"] = "-test.run=^TestRuntimeCodexAppServerHelperProcess$"
		overrides["TUNNEL_CLIENT_CODEX_APP_SERVER_CWD"] = t.TempDir()
		overrides["GO_WANT_RUNTIME_CODEX_APP_SERVER_HELPER"] = "1"
	}

	output := newRuntimeArtifactOutput()
	cmd := exec.Command(binary, args...)
	cmd.Env = runtimeArtifactEnvironment(overrides)
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoErrorf(t, cmd.Start(), "start %s", binary)

	proc := &runtimeArtifactProcess{
		cmd:    cmd,
		output: output,
		done:   make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		proc.mu.Lock()
		proc.waitErr = err
		proc.mu.Unlock()
		close(proc.done)
	}()
	t.Cleanup(func() {
		_ = proc.stop()
	})
	return proc
}

func runtimeArtifactEnvironment(overrides map[string]string) []string {
	blocked := map[string]struct{}{
		"ADMIN_UI_BASE_PATH":                     {},
		"ADMIN_UI_ENABLED":                       {},
		"ADMIN_UI_LOG_BUFFER_EVENTS":             {},
		"ADMIN_UI_PUBLIC_ORIGIN":                 {},
		"ALLOW_REMOTE_UI":                        {},
		"CLOUDFLARED_MANAGED":                    {},
		"CLOUDFLARED_PATH":                       {},
		"CLOUDFLARED_READY_TIMEOUT":              {},
		"CLOUDFLARED_TUNNEL_TOKEN":               {},
		"CONTROL_PLANE_API_KEY":                  {},
		"CONTROL_PLANE_EXIT_ON_REQUIRED_UPGRADE": {},
		"CONTROL_PLANE_TLS_MIN_VERSION":          {},
		"HARPOON_CAPTURE_PAYLOADS":               {},
		"HARPOON_TLS_MIN_VERSION":                {},
		"LOG_FILE":                               {},
		"LOG_FORMAT":                             {},
		"LOG_LEVEL":                              {},
		"MCP_FORWARD_TRACE_CONTEXT":              {},
		"MCP_STDIO_FAILURE_POLICY":               {},
		"MCP_TLS_MIN_VERSION":                    {},
		"OPEN_WEB_UI":                            {},
		"OPENAI_API_KEY":                         {},
		"ALL_PROXY":                              {},
		"all_proxy":                              {},
		"HTTP_PROXY":                             {},
		"http_proxy":                             {},
		"HTTPS_PROXY":                            {},
		"https_proxy":                            {},
		"NO_PROXY":                               {},
		"no_proxy":                               {},
		"PROXY_CHECK_INTERVAL":                   {},
		"RUNTIME_COMPAT_CONTROL_PLANE_URL":       {},
		"RUNTIME_COMPAT_MCP_URL":                 {},
		"TUNNEL_CLIENT_CONFIG":                   {},
		"TUNNEL_CLIENT_CODEX_APP_SERVER_COMMAND": {},
		"TUNNEL_CLIENT_CODEX_APP_SERVER_CMD":     {},
		"TUNNEL_CLIENT_CODEX_APP_SERVER_ARGS":    {},
		"TUNNEL_CLIENT_CODEX_APP_SERVER_CWD":     {},
		"TUNNEL_CLIENT_PROFILE":                  {},
		"TUNNEL_CLIENT_PROFILE_FILE":             {},
		"TUNNEL_CLIENT_TLS_MIN_VERSION":          {},
		"TUNNEL_CLIENT_TLS_WARN_BELOW":           {},
	}
	for key := range overrides {
		blocked[key] = struct{}{}
	}
	env := make([]string, 0, len(os.Environ())+len(overrides)+3)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, drop := blocked[key]; drop {
			continue
		}
		env = append(env, entry)
	}
	if _, ok := overrides["CONTROL_PLANE_API_KEY"]; !ok {
		env = append(env, "CONTROL_PLANE_API_KEY="+runtimeArtifactAPIKey)
	}
	if _, ok := overrides["NO_PROXY"]; !ok {
		env = append(env, "NO_PROXY=127.0.0.1,localhost")
	}
	if _, ok := overrides["no_proxy"]; !ok {
		env = append(env, "no_proxy=127.0.0.1,localhost")
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

func (p *runtimeArtifactProcess) wait(timeout time.Duration) (error, bool) {
	if p == nil {
		return nil, true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.err(), true
	case <-timer.C:
		return nil, false
	}
}

func (p *runtimeArtifactProcess) err() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

func (p *runtimeArtifactProcess) stop() error {
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return p.err()
	default:
	}
	if p.cmd != nil && p.cmd.Process != nil {
		if runtime.GOOS != "windows" {
			_ = p.cmd.Process.Signal(os.Interrupt)
			if err, ok := p.wait(5 * time.Second); ok {
				return err
			}
		}
		_ = p.cmd.Process.Kill()
	}
	<-p.done
	return p.err()
}

type runtimeArtifactOutput struct {
	mu      sync.Mutex
	b       strings.Builder
	updated chan struct{}
}

func newRuntimeArtifactOutput() *runtimeArtifactOutput {
	return &runtimeArtifactOutput{updated: make(chan struct{}, 1)}
}

func (o *runtimeArtifactOutput) Write(payload []byte) (int, error) {
	o.mu.Lock()
	n, err := o.b.Write(payload)
	o.mu.Unlock()
	if n > 0 {
		select {
		case o.updated <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (o *runtimeArtifactOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.b.String()
}

func waitForRuntimeArtifactHealthURL(t *testing.T, proc *runtimeArtifactProcess, path string) string {
	t.Helper()
	waitForRuntimeArtifactOutput(
		t,
		proc,
		"health URL file",
		runtimeArtifactHealthListeningSignal,
	)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	healthURL := strings.TrimSpace(string(data))
	require.NotEmpty(t, healthURL)
	return healthURL
}

func waitForRuntimeArtifactOutput(t *testing.T, proc *runtimeArtifactProcess, description string, signals ...string) {
	t.Helper()
	require.NotEmpty(t, signals)

	timer := time.NewTimer(runtimeArtifactSignalTimeout)
	defer timer.Stop()
	for {
		if runtimeArtifactOutputContainsAll(proc.output.String(), signals) {
			return
		}
		select {
		case <-proc.output.updated:
		case <-proc.done:
			if runtimeArtifactOutputContainsAll(proc.output.String(), signals) {
				return
			}
			t.Fatalf(
				"runtime artifact exited before %s signal %q; err=%v output:\n%s",
				description,
				signals,
				proc.err(),
				proc.output.String(),
			)
		case <-timer.C:
			if runtimeArtifactOutputContainsAll(proc.output.String(), signals) {
				return
			}
			t.Fatalf(
				"timed out waiting for %s signal %q; output:\n%s",
				description,
				signals,
				proc.output.String(),
			)
		}
	}
}

func runtimeArtifactOutputContainsAll(output string, signals []string) bool {
	for _, signal := range signals {
		if !strings.Contains(output, signal) {
			return false
		}
	}
	return true
}

func waitForRuntimeArtifactIdle(t *testing.T, proc *runtimeArtifactProcess, controlPlane *mocktunnelservice.MockTunnelService) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := controlPlane.WaitUntilIdle(ctx)
	require.NoErrorf(t, err, "runtime artifact did not drain control-plane script; output:\n%s", proc.output.String())
}

func assertRuntimeArtifactHealthSurface(
	t *testing.T,
	proc *runtimeArtifactProcess,
	baseURL string,
	readinessSignals ...string,
) {
	t.Helper()
	if len(readinessSignals) > 0 {
		waitForRuntimeArtifactOutput(t, proc, "readiness", readinessSignals...)
	}
	client := &http.Client{Timeout: 2 * time.Second}

	readyStatus, readyBody := runtimeArtifactResponse(t, client, baseURL+"/readyz")
	require.Equalf(t, http.StatusOK, readyStatus, "runtime artifact never became ready; body=%q output:\n%s", readyBody, proc.output.String())
	require.Equal(t, http.StatusOK, runtimeArtifactStatus(t, client, baseURL+"/healthz"))
	require.Equal(t, http.StatusOK, runtimeArtifactStatus(t, client, baseURL+"/metrics"))
	require.Equal(t, http.StatusNotFound, runtimeArtifactStatus(t, client, baseURL+"/ui"))
}

func runtimeArtifactStatus(t *testing.T, client *http.Client, url string) int {
	t.Helper()
	status, _ := runtimeArtifactResponse(t, client, url)
	return status
}

func runtimeArtifactResponse(t *testing.T, client *http.Client, url string) (int, string) {
	t.Helper()
	response, err := client.Get(url)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func assertRuntimeArtifactToolCall(t *testing.T, controlPlane *mocktunnelservice.MockTunnelService, mcpServer *mockmcpserver.MockMCPServer) {
	t.Helper()
	responses := controlPlane.ReceivedResponses(mocktunnelservice.ResponseMatchMatched)
	require.Len(t, responses, 3, "initialize, initialized, and tool responses should all be matched")
	requests := mcpServer.ReceivedRequests()
	require.Len(t, requests, 1)
	require.Equal(t, "echo", requests[0].Tool)
}

func assertRuntimeArtifactStdioToolCall(t *testing.T, controlPlane *mocktunnelservice.MockTunnelService) {
	t.Helper()
	responses := controlPlane.ReceivedResponses(mocktunnelservice.ResponseMatchMatched)
	require.Len(t, responses, 3, "initialize, initialized, and stdio tool responses should all be matched")
}

func writeRuntimeArtifactCloudflaredWrapper(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cloudflared")
	script := strings.Join([]string{
		"#!/bin/sh",
		"exec \"$RUNTIME_E2E_HELPER_BINARY\" -test.run '^TestRuntimeCloudflaredHelperProcess$' -- \"$@\"",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700))
	return path
}

// TestRuntimeCodexAppServerHelperProcess implements the startup protocol needed
// by the full client's admin UI. It owns no files, user configuration or network
// listeners, and exits when the bridge closes stdin or signals shutdown.
func TestRuntimeCodexAppServerHelperProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv("GO_WANT_RUNTIME_CODEX_APP_SERVER_HELPER") != "1" {
		return
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		encoder := json.NewEncoder(os.Stdout)
		for scanner.Scan() {
			var request struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
				done <- err
				return
			}
			if len(request.ID) == 0 {
				continue
			}
			var result any
			switch request.Method {
			case "initialize":
				result = map[string]any{"userAgent": "runtime-e2e-codex-fixture"}
			case "getAuthStatus":
				result = map[string]any{"requiresOpenaiAuth": false}
			case "account/read":
				result = map[string]any{"account": nil, "requiresOpenaiAuth": false}
			default:
				done <- fmt.Errorf("unexpected Codex fixture method %q", request.Method)
				return
			}
			if err := encoder.Encode(map[string]any{"id": request.ID, "result": result}); err != nil {
				done <- err
				return
			}
		}
		done <- scanner.Err()
	}()
	select {
	case <-signals:
	case err := <-done:
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func TestRuntimeCloudflaredHelperProcess(t *testing.T) {
	t.Parallel()

	if os.Getenv("GO_WANT_RUNTIME_CLOUDFLARED_HELPER") != "1" {
		return
	}

	metricsAddr := runtimeArtifactArgValue(os.Args, "--metrics")
	if metricsAddr == "" {
		_, _ = fmt.Fprintln(os.Stderr, "missing --metrics")
		os.Exit(2)
	}
	listener, err := mockcloudflared.MetricsListener(metricsAddr)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		os.Exit(2)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ready", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	})
	server := &http.Server{Handler: mux}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt)
	defer signal.Stop(signals)

	// Publish the startup marker only after the interrupt handler is armed,
	// and do it before /ready can be observed. Under -race the old order left
	// a window where the parent saw readiness and interrupted the helper before
	// it could write the shutdown marker.
	if startedFile := os.Getenv("RUNTIME_CLOUDFLARED_STARTED_FILE"); startedFile != "" {
		if err := os.WriteFile(startedFile, []byte("started\n"), 0o600); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err.Error())
			os.Exit(2)
		}
	}
	go func() { _ = server.Serve(listener) }()

	exitFile := os.Getenv("RUNTIME_CLOUDFLARED_EXIT_FILE")
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		if exitFile != "" {
			if _, err := os.Stat(exitFile); err == nil {
				_ = server.Close()
				os.Exit(23)
			}
		}
		select {
		case <-signals:
			if signalFile := os.Getenv("RUNTIME_CLOUDFLARED_SIGNAL_FILE"); signalFile != "" {
				if err := os.WriteFile(signalFile, []byte("signal\n"), 0o600); err != nil {
					_, _ = fmt.Fprintln(os.Stderr, err.Error())
					os.Exit(2)
				}
			}
			_ = server.Close()
			os.Exit(0)
		case <-deadline.C:
			_ = server.Close()
			os.Exit(24)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func runtimeArtifactArgValue(args []string, key string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == key {
			return args[i+1]
		}
	}
	return ""
}
