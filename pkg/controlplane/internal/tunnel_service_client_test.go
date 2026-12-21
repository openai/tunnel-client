package internal

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	noopmetric "go.opentelemetry.io/otel/metric/noop"

	"github.com/openai/tunnel-client/pkg/config"
	"github.com/openai/tunnel-client/pkg/controlplane"
	wiretypes "github.com/openai/tunnel-client/pkg/controlplane/wiretypes"
	"github.com/openai/tunnel-client/pkg/tlsconfig"
	"github.com/openai/tunnel-client/pkg/tunnelctx"
	"github.com/openai/tunnel-client/pkg/types"
	"github.com/openai/tunnel-client/pkg/version"
)

var testMeterProvider = noopmetric.NewMeterProvider()

func TestPollAndResponseUseRotatedBearerToken(t *testing.T) {
	t.Parallel()
	var current string
	rotate := func(token string) { current = token }
	rotate("first.payload.signature")
	seen := make(chan string, 4)
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		endpoint, auth := filepath.Base(r.URL.Path), r.Header.Get("Authorization")
		seen <- endpoint + " " + auth
		switch {
		case endpoint == "response":
			w.WriteHeader(http.StatusOK)
		case endpoint == "poll" && auth == "Bearer redirect.payload.signature":
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := NewTunnelServiceClient(t.Context(), &config.ControlPlaneConfig{
		BaseURL: mustParseURL(t, server.URL), TunnelID: "test-tunnel", TokenProvider: func(context.Context) (string, error) { return current, nil },
	}, nil, logger, &config.LoggingConfig{HTTPRawUnsafe: true}, testMeterProvider)
	require.NoError(t, err)

	_, _, err = client.Poll(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, "poll Bearer first.payload.signature", <-seen)

	rotate("second.payload.signature")
	ctx := tunnelctx.ContextWithChannel(tunnelctx.ContextWithShardToken(t.Context(), "shard"), types.DefaultChannel)
	_, err = client.PostResponse(ctx, "request", types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
	require.NoError(t, err)
	require.Equal(t, "response Bearer second.payload.signature", <-seen)
	require.NotContains(t, logs.String(), "payload.signature")

	rotate("invalid secret")
	_, _, err = client.Poll(t.Context(), 1)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "invalid secret")
	require.Empty(t, seen, "a failed rotation must not send the old token")

	rotate("third.payload.signature")
	_, _, err = client.Poll(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, "poll Bearer third.payload.signature", <-seen)

	rotate("redirect.payload.signature")
	_, _, err = client.Poll(t.Context(), 1)
	require.Error(t, err)
	require.Equal(t, "poll Bearer redirect.payload.signature", <-seen)
	require.Empty(t, seen, "redirect destination must not receive a bearer token")
}

func TestTunnelServiceClientPreservesExternalTunnelID(t *testing.T) {
	t.Parallel()

	for _, tunnelID := range []string{
		"tunnel_0123456789abcdef0123456789abcdef",
		"tunnel_extn_0123456789abcdef0123456789abcdef",
		"tunnel_ab12_zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		"tunnel_0000_0123456789abcdef0123456789abcdef",
	} {
		t.Run(tunnelID, func(t *testing.T) {
			t.Parallel()
			server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer test-api-key", r.Header.Get("Authorization"))
				assert.Equal(t, r.URL.Path, r.URL.EscapedPath())
				switch r.URL.Path {
				case "/v1/tunnels/" + tunnelID:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"id":"` + tunnelID + `","name":"test","description":"test"}`))
				case "/v1/tunnels/" + tunnelID + "/poll":
					w.WriteHeader(http.StatusNoContent)
				case "/v1/tunnels/" + tunnelID + "/response":
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			client, err := NewTunnelServiceClient(t.Context(), &config.ControlPlaneConfig{
				BaseURL: mustParseURL(t, server.URL), TunnelID: types.TunnelID(tunnelID),
				APIKey: "test-api-key", PollTimeout: time.Second,
			}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
			require.NoError(t, err)
			metadata, err := client.FetchTunnelMetadata(t.Context())
			require.NoError(t, err)
			require.Equal(t, tunnelID, metadata.ID)
			_, _, err = client.Poll(t.Context(), 1)
			require.NoError(t, err)
			ctx := tunnelctx.ContextWithShardToken(t.Context(), "test-shard")
			ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
			_, err = client.PostResponse(ctx, types.RequestID("test-request"), types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
			require.NoError(t, err)
		})
	}
}

func encodeResponse(t *testing.T, resp *jsonrpc.Response) json.RawMessage {
	t.Helper()

	encoded, err := jsonrpc.EncodeMessage(resp)
	assert.NoError(t, err, "encode jsonrpc response")
	return json.RawMessage(encoded)
}

func TestTunnelServiceClientPollSuccess(t *testing.T) {
	t.Parallel()

	const (
		tunnelID  = "cli-tunnel"
		apiKey    = "test-api-key"
		requestID = "dc7427fd-eeab-4128-a3a6-aee876de182c"
		createdAt = "2025-10-29T23:08:09Z"
		limit     = 5
	)

	const jsonrpcPayload = `
{
  "commands":
        [
          {
                "command_type": "jsonrpc",
                "request_id": "dc7427fd-eeab-4128-a3a6-aee876de182c",
                "shard_token": "shard-123",
                "jsonrpc": {
                  "jsonrpc": "2.0",
                  "id": 0,
                  "method": "initialize",
		  "params": {
			"protocolVersion": "2025-06-18",
			"capabilities": {
			  "sampling": {},
			  "elicitation": {},
			  "roots": {
				"listChanged": true
			  }
			},
			"clientInfo": {
			  "name": "inspector-client",
			  "version": "0.17.2"
			}
		  }
        },
        "created_at": "2025-10-29T23:08:09Z",
        "meta": {}
      }
    ]
}

`

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantPath := "/v1/tunnels/" + url.PathEscape(tunnelID) + "/poll"
		assert.Equal(t, wantPath, r.URL.Path, "unexpected path")
		assert.Equal(t, strconv.Itoa(limit), r.URL.Query().Get("limit"), "unexpected limit")
		assert.Equal(t, "1000", r.URL.Query().Get("timeout_ms"), "unexpected timeout_ms")
		assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"), "unexpected Authorization header")
		assert.Empty(t, r.Header.Get("X-Tunnel-ID"), "X-Tunnel-ID header should be omitted")
		assert.Equal(t, "application/json", r.Header.Get("Accept"), "unexpected Accept header")
		assert.Equal(t, version.UserAgent, r.Header.Get("User-Agent"), "unexpected User-Agent header")
		assert.Equal(t, version.ClientName, r.Header.Get(headerTunnelClientName), "unexpected tunnel client name header")
		assert.Equal(t, version.Version, r.Header.Get(headerTunnelClientVersion), "unexpected tunnel client version header")

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(jsonrpcPayload))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID(tunnelID),
		APIKey:      apiKey,
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	commands, _, err := client.Poll(ctx, limit)
	if !assert.NoError(t, err, "Poll failed") {
		return
	}
	if !assert.Len(t, commands, 1, "expected 1 command") {
		return
	}

	cmd := commands[0]
	assert.Equal(t, requestID, cmd.RequestID().String(), "unexpected request ID")
	assert.Equal(t, "shard-123", cmd.ShardToken(), "unexpected shard token")

	type hasMessage interface{ Message() jsonrpc.Message }
	rpcCmd, ok := cmd.(hasMessage)
	if !assert.True(t, ok, "expected JsonRpcCommand") {
		return
	}
	msg := rpcCmd.Message()
	req, ok := msg.(*jsonrpc.Request)
	if assert.True(t, ok, "expected JSON-RPC request message") {
		assert.Equal(t, "initialize", req.Method, "unexpected method")
		var params map[string]any
		if assert.NoError(t, json.Unmarshal(req.Params, &params), "unmarshal params") {
			assert.NotEmpty(t, params, "params should not be empty")
		}
	}

	wantEnqueuedAt, err := time.Parse(time.RFC3339, createdAt)
	if !assert.NoError(t, err, "parse enqueuedAt") {
		return
	}
	assert.Truef(t, cmd.EnqueuedAt().Equal(wantEnqueuedAt), "unexpected enqueued_at: got %s want %s", cmd.EnqueuedAt().Format(time.RFC3339), wantEnqueuedAt.Format(time.RFC3339))

}

func TestTunnelServiceClientPollSerializesConfiguredChannels(t *testing.T) {
	t.Parallel()
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"harpoon", "main"}, r.URL.Query()["channel"])
		w.WriteHeader(http.StatusNoContent)
	}))
	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:                mustParseURL(t, server.URL),
		TunnelID:               types.TunnelID("cli-tunnel"),
		APIKey:                 "test-api-key",
		PollTimeout:            time.Second,
		PollChannelsConfigured: true,
		PollChannels:           []types.Channel{types.ChannelHarpoon, types.DefaultChannel},
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	assert.NoError(t, err)
	_, _, err = client.Poll(context.Background(), 1)
	assert.NoError(t, err)
}

func TestTunnelServiceClientPollOmitsUnsetChannels(t *testing.T) {
	t.Parallel()
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NotContains(t, r.URL.Query(), "channel")
		w.WriteHeader(http.StatusNoContent)
	}))
	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	assert.NoError(t, err)
	_, _, err = client.Poll(context.Background(), 1)
	assert.NoError(t, err)
}

func TestTunnelServiceClientPollRecordsReceiptBeforeRawLoggingReadsBody(t *testing.T) {
	t.Parallel()

	receivedAt := time.Now()
	payload := `{"commands":[{
		"command_type":"jsonrpc",
		"request_id":"req-timeout-1",
		"shard_token":"shard-timeout",
		"response_timeout":"4500ms",
		"jsonrpc":{"jsonrpc":"2.0","id":"rpc-1","method":"tools/list"}
	},{
		"command_type":"oauth_discovery",
		"request_id":"req-timeout-2",
		"shard_token":"shard-timeout",
		"response_timeout":"4500ms"
	},{
		"command_type":"session_termination",
		"request_id":"req-timeout-3",
		"shard_token":"shard-timeout",
		"headers":{"Mcp-Session-Id":["session-1"]},
		"response_timeout":"4500ms"
	}]}`
	requestReceived := make(chan struct{})
	releaseHeaders := make(chan struct{})
	headersFlushed := make(chan struct{})
	releaseBody := make(chan struct{})
	var releaseBodyOnce sync.Once
	releaseResponseBody := func() {
		releaseBodyOnce.Do(func() { close(releaseBody) })
	}
	defer releaseResponseBody()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(requestReceived)
		<-releaseHeaders
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(headersFlushed)
		<-releaseBody
		_, _ = w.Write([]byte(payload))
	}))
	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{HTTPRawUnsafe: true}, testMeterProvider)
	require.NoError(t, err)

	receiptCaptured := make(chan struct{})
	nowCalls := 0
	client.now = func() time.Time {
		nowCalls++
		close(receiptCaptured)
		return receivedAt
	}

	type pollResult struct {
		commands []controlplane.PolledCommand
		err      error
	}
	result := make(chan pollResult, 1)
	go func() {
		commands, _, err := client.Poll(context.Background(), 3)
		result <- pollResult{commands: commands, err: err}
	}()

	select {
	case <-requestReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("poll request was not received")
	}
	select {
	case <-receiptCaptured:
		t.Fatal("poll receipt time was captured before the real response headers arrived")
	default:
	}
	close(releaseHeaders)

	select {
	case <-headersFlushed:
	case <-time.After(5 * time.Second):
		t.Fatal("poll response headers were not flushed")
	}
	select {
	case <-receiptCaptured:
	case <-time.After(5 * time.Second):
		t.Fatal("poll receipt time was not captured while raw logging waited for the response body")
	}

	releaseResponseBody()
	var got pollResult
	select {
	case got = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("Poll did not return after the response body was released")
	}
	require.NoError(t, got.err)
	require.Equal(t, 1, nowCalls, "poll response receipt time must be captured once")
	require.Len(t, got.commands, 3)
	for _, command := range got.commands {
		deadline, ok := command.(controlplane.ResponseDeadlineProvider).ResponseDeadline()
		require.True(t, ok)
		require.Equal(t, 4500*time.Millisecond, deadline.Sub(receivedAt))
		require.True(t, command.PolledAt().Equal(receivedAt))
	}
}

func TestTunnelServiceClientPollSuccessWithControlPlaneURLPath(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/chatgpttunnelgateway/dev/us/v1/tunnels/cli-tunnel/poll", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"commands":[]}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL+"/"),
		URLPath:     "/chatgpttunnelgateway/dev/us",
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	_, _, err = client.Poll(context.Background(), 1)
	require.NoError(t, err)
}

func TestTunnelServiceClientPollUsesConfiguredUnixSocketPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sockets are unavailable on Windows")
	}
	t.Parallel()

	// Keep the socket path below Unix limits even when the test temp root is long.
	socketDir, err := os.MkdirTemp("/tmp", "tc-control-")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, os.RemoveAll(socketDir))
	})
	socketPath := filepath.Join(socketDir, "control.sock")
	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err, "bind Unix control-plane listener")
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/tunnels/cli-tunnel/poll", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"commands":[]}`))
	})}
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	})

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:        mustParseURL(t, "http://127.0.0.1:1"),
		UnixSocketPath: socketPath,
		TunnelID:       types.TunnelID("cli-tunnel"),
		APIKey:         "test-api-key",
		PollTimeout:    time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	_, _, err = client.Poll(context.Background(), 1)
	require.NoError(t, err)
}

func TestTunnelServiceClientPollIgnoresLegacyBaseURLPath(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/tunnels/cli-tunnel/poll", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"commands":[]}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL+"/v1/tunnel"),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	_, _, err = client.Poll(context.Background(), 1)
	require.NoError(t, err)
}

func TestTunnelServiceClientPollSkipsInvalidCommands(t *testing.T) {
	t.Parallel()

	const payload = `
{
  "commands":
	[
          {
                "command_type": "jsonrpc",
                "request_id": "",
                "shard_token": "shard-missing-id",
                "jsonrpc": {
                  "method": "invalid"
                }
          },
          {
                "command_type": "jsonrpc",
                "request_id": "valid",
                "shard_token": "shard-valid",
                "jsonrpc": {
                  "jsonrpc": "2.0",
                  "id": 1,
		  "method": "ping"
		},
		"created_at": "2024-01-01T00:00:00Z"
	  }
	]
}
`

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	commands, _, err := client.Poll(context.Background(), 2)
	if assert.NoError(t, err, "Poll failed") {
		if assert.Len(t, commands, 1, "expected 1 valid command") {
			assert.Equal(t, "valid", commands[0].RequestID().String(), "unexpected command ID")
		}
	}
}

func TestTunnelServiceClientPollWithNonPositiveLimit(t *testing.T) {
	t.Parallel()

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, "https://example.com"),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	cmds, _, pollErr := client.Poll(context.Background(), 0)
	assert.NoError(t, pollErr, "Poll should not error")
	assert.Nil(t, cmds, "expected nil result for non-positive limit")
}

func TestNewTunnelServiceClientUsesConfiguredPollDeadlineGuardrail(t *testing.T) {
	t.Parallel()

	const (
		pollTimeout   = 500 * time.Millisecond
		pollGuardrail = 500 * time.Millisecond
	)

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:               mustParseURL(t, "https://example.com"),
		TunnelID:              types.TunnelID("cli-tunnel"),
		APIKey:                "test-api-key",
		PollTimeout:           pollTimeout,
		PollDeadlineGuardrail: pollGuardrail,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	require.Equal(t, pollTimeout, client.pollTimeout)
	require.Equal(t, pollGuardrail, client.pollGuardrail)
	require.Equal(t, pollTimeout+pollGuardrail, client.client.Timeout)
}

func TestTunnelServiceClientOnlyShortensFirstPollWait(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name               string
		pollTimeout        time.Duration
		initialPollTimeout time.Duration
		firstTimeoutMS     string
		firstFails         bool
	}{
		{"default normal wait", 30 * time.Second, 0, "30000", false},
		{"default initial wait caps a longer normal wait", 35 * time.Second, 0, "30000", false},
		{"short timeout succeeds", 100 * time.Millisecond, 0, "100", false},
		{"short timeout fails", 100 * time.Millisecond, 0, "100", true},
		{"long timeout succeeds", 35 * time.Second, 500 * time.Millisecond, "500", false},
		{"long timeout fails", 35 * time.Second, 500 * time.Millisecond, "500", true},
		{"configured first wait succeeds", 35 * time.Second, 100 * time.Millisecond, "100", false},
		{"configured first wait fails", 35 * time.Second, 100 * time.Millisecond, "100", true},
		{"configured first wait keeps shorter normal wait", 100 * time.Millisecond, time.Second, "100", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
				BaseURL:               mustParseURL(t, "https://api.openai.com"),
				TunnelID:              types.TunnelID("cli-tunnel"),
				APIKey:                "test-api-key",
				PollTimeout:           tc.pollTimeout,
				InitialPollTimeout:    tc.initialPollTimeout,
				PollDeadlineGuardrail: 5 * time.Second,
				HTTPProxy:             mustParseURL(t, "http://proxy.example:8080"),
			}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
			require.NoError(t, err)
			require.True(t, client.usesProxy)
			require.Equal(t, tc.pollTimeout+5*time.Second, client.client.Timeout)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			parentDeadline, _ := ctx.Deadline()
			var observedTimeouts []string
			client.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				observedTimeouts = append(observedTimeouts, req.URL.Query().Get("timeout_ms"))
				if tc.pollTimeout == 35*time.Second {
					// Older servers can clamp the requested wait upward. Keep the
					// full HTTP budget, bounded here by the parent's earlier deadline.
					deadline, ok := req.Context().Deadline()
					require.True(t, ok)
					require.Equal(t, parentDeadline, deadline)
				}
				trace := httptrace.ContextClientTrace(req.Context())
				require.NotNil(t, trace)
				require.NotNil(t, trace.WroteRequest)
				trace.WroteRequest(httptrace.WroteRequestInfo{})
				if tc.firstFails && len(observedTimeouts) == 1 {
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Header: make(http.Header)}, nil
			})
			client.pollElapsedSince = func(time.Time) time.Duration { return 30 * time.Second }

			commands, _, err := client.Poll(ctx, 0)
			require.NoError(t, err)
			require.Nil(t, commands)
			require.Empty(t, observedTimeouts, "an invalid limit must not consume the first poll")

			_, _, err = client.Poll(ctx, 1)
			if tc.firstFails {
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.pollTimeout, client.effectivePollTimeout(), "a startup failure must not teach a proxy idle cutoff")

			commands, _, err = client.Poll(ctx, 1)
			require.NoError(t, err)
			require.Nil(t, commands)
			require.Equal(t, []string{tc.firstTimeoutMS, strconv.FormatInt(tc.pollTimeout.Milliseconds(), 10)}, observedTimeouts)
			require.Equal(t, tc.pollTimeout+5*time.Second, client.client.Timeout)
		})
	}
}

func TestControlPlaneUsesProxy(t *testing.T) {
	t.Parallel()

	baseConfig := config.ControlPlaneConfig{
		BaseURL: mustParseURL(t, "https://api.openai.com"),
	}
	explicitProxyConfig := baseConfig
	explicitProxyConfig.HTTPProxy = mustParseURL(t, "http://proxy.example:8080")
	explicitProxyConfig.HTTPProxySource = config.ProxySource("control-plane.http-proxy")
	unixSocketConfig := explicitProxyConfig
	unixSocketConfig.UnixSocketPath = "/tmp/tunnel-service.sock"

	testCases := []struct {
		name             string
		cfg              config.ControlPlaneConfig
		env              map[string]string
		environmentProxy *url.URL
		proxyErr         error
		want             bool
	}{
		{
			name: "direct route",
			cfg:  baseConfig,
		},
		{
			name: "explicit proxy",
			cfg:  explicitProxyConfig,
			want: true,
		},
		{
			name:             "environment proxy",
			cfg:              baseConfig,
			environmentProxy: mustParseURL(t, "http://proxy.example:8080"),
			want:             true,
		},
		{
			name: "environment resolver direct result",
			cfg:  baseConfig,
		},
		{
			name:     "environment proxy resolution error",
			cfg:      baseConfig,
			proxyErr: errors.New("invalid proxy"),
		},
		{
			name: "configured unix socket bypasses proxy",
			cfg:  unixSocketConfig,
		},
		{
			name: "integration unix socket bypasses proxy",
			cfg:  explicitProxyConfig,
			env:  map[string]string{"TUNNEL_INTEGRATION_TUNNEL_SERVICE_SOCKET_PATH": "/tmp/tunnel-service.sock"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			lookupEnv := func(key string) (string, bool) {
				value, ok := tc.env[key]
				return value, ok
			}
			proxyFromEnvironment := func(*http.Request) (*url.URL, error) {
				return tc.environmentProxy, tc.proxyErr
			}
			require.Equal(t, tc.want, controlPlaneUsesProxy(&tc.cfg, proxyFromEnvironment, lookupEnv))
		})
	}
}

func TestLearnedProxyPollTimeoutFromDisconnect(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		elapsed          time.Duration
		attemptedTimeout time.Duration
		guardrail        time.Duration
		want             time.Duration
	}{
		{
			name:             "thirty second cutoff learns twenty five seconds",
			elapsed:          30 * time.Second,
			attemptedTimeout: 35 * time.Second,
			guardrail:        5 * time.Second,
			want:             25 * time.Second,
		},
		{
			name:             "fifteen second cutoff learns ten seconds",
			elapsed:          15 * time.Second,
			attemptedTimeout: 35 * time.Second,
			guardrail:        5 * time.Second,
			want:             10 * time.Second,
		},
		{
			name:             "cutoff after requested wait but before deadline still learns",
			elapsed:          31 * time.Second,
			attemptedTimeout: 30 * time.Second,
			guardrail:        5 * time.Second,
			want:             26 * time.Second,
		},
		{
			name:             "small deadline guardrail keeps minimum proxy margin",
			elapsed:          30 * time.Second,
			attemptedTimeout: 35 * time.Second,
			guardrail:        500 * time.Millisecond,
			want:             25 * time.Second,
		},
		{
			name:             "large deadline guardrail still learns short cutoff",
			elapsed:          8 * time.Second,
			attemptedTimeout: 35 * time.Second,
			guardrail:        10 * time.Second,
			want:             minimumAdaptiveProxyPollTimeout,
		},
		{
			name:             "near floor cutoff clamps to service minimum",
			elapsed:          6 * time.Second,
			attemptedTimeout: 35 * time.Second,
			guardrail:        5 * time.Second,
			want:             minimumAdaptiveProxyPollTimeout,
		},
		{
			name:             "disconnect at minimum observation window is ignored",
			elapsed:          5 * time.Second,
			attemptedTimeout: 35 * time.Second,
			guardrail:        5 * time.Second,
		},
		{
			name:             "disconnect at poll deadline is ignored",
			elapsed:          40 * time.Second,
			attemptedTimeout: 35 * time.Second,
			guardrail:        5 * time.Second,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, learnedProxyPollTimeoutFromDisconnect(tc.elapsed, tc.attemptedTimeout, tc.guardrail))
		})
	}
}

func TestTunnelServiceClientMaybeLearnsProxyPollTimeout(t *testing.T) {
	t.Parallel()

	const (
		configuredTimeout = 35 * time.Second
		guardrail         = 5 * time.Second
	)
	testCases := []struct {
		name            string
		usesProxy       bool
		elapsed         time.Duration
		receivedHeaders bool
		err             error
		cancelParent    bool
		cancelPoll      bool
		want            time.Duration
	}{
		{
			name:      "proxied EOF learns cutoff",
			usesProxy: true,
			elapsed:   30 * time.Second,
			err:       io.EOF,
			want:      25 * time.Second,
		},
		{
			name:      "proxied unexpected EOF learns cutoff",
			usesProxy: true,
			elapsed:   30 * time.Second,
			err:       io.ErrUnexpectedEOF,
			want:      25 * time.Second,
		},
		{
			name:      "wrapped reset does not learn",
			usesProxy: true,
			elapsed:   30 * time.Second,
			err:       &url.Error{Op: "Get", URL: "https://example.com", Err: syscall.ECONNRESET},
			want:      configuredTimeout,
		},
		{
			name:    "direct route does not learn",
			elapsed: 30 * time.Second,
			err:     io.EOF,
			want:    configuredTimeout,
		},
		{
			name:            "response headers do not learn",
			usesProxy:       true,
			elapsed:         30 * time.Second,
			receivedHeaders: true,
			err:             io.EOF,
			want:            configuredTimeout,
		},
		{
			name:      "early EOF does not learn",
			usesProxy: true,
			elapsed:   guardrail,
			err:       io.EOF,
			want:      configuredTimeout,
		},
		{
			name:         "canceled parent does not learn",
			usesProxy:    true,
			elapsed:      30 * time.Second,
			err:          io.EOF,
			cancelParent: true,
			want:         configuredTimeout,
		},
		{
			name:       "expired poll context does not learn",
			usesProxy:  true,
			elapsed:    30 * time.Second,
			err:        io.EOF,
			cancelPoll: true,
			want:       configuredTimeout,
		},
		{
			name:      "unrelated transport error does not learn",
			usesProxy: true,
			elapsed:   30 * time.Second,
			err:       errors.New("dial failed"),
			want:      configuredTimeout,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			parentCtx, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()
			pollCtx, cancelPoll := context.WithCancel(parentCtx)
			defer cancelPoll()
			if tc.cancelParent {
				cancelParent()
			}
			if tc.cancelPoll {
				cancelPoll()
			}

			client := &TunnelServiceClient{
				pollTimeout:   configuredTimeout,
				pollGuardrail: guardrail,
				usesProxy:     tc.usesProxy,
				logger:        newDiscardLogger(),
			}
			client.maybeLearnProxyPollTimeout(parentCtx, pollCtx, configuredTimeout, tc.elapsed, tc.receivedHeaders, tc.err)
			require.Equal(t, tc.want, client.effectivePollTimeout())
		})
	}
}

func TestTunnelServiceClientOnlyLowersLearnedProxyPollTimeout(t *testing.T) {
	t.Parallel()

	client := &TunnelServiceClient{
		pollTimeout:   35 * time.Second,
		pollGuardrail: 5 * time.Second,
		usesProxy:     true,
		logger:        newDiscardLogger(),
	}
	ctx := context.Background()

	client.maybeLearnProxyPollTimeout(ctx, ctx, 35*time.Second, 30*time.Second, false, io.EOF)
	require.Equal(t, 25*time.Second, client.effectivePollTimeout())

	client.maybeLearnProxyPollTimeout(ctx, ctx, 35*time.Second, 32*time.Second, false, io.EOF)
	require.Equal(t, 25*time.Second, client.effectivePollTimeout())

	client.maybeLearnProxyPollTimeout(ctx, ctx, 25*time.Second, 15*time.Second, false, io.EOF)
	require.Equal(t, 10*time.Second, client.effectivePollTimeout())
}

func TestTunnelServiceClientDoesNotLearnProxyTimeoutBeforeRequestWrite(t *testing.T) {
	t.Parallel()

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, "https://api.openai.com"),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: 35 * time.Second,
		HTTPProxy:   mustParseURL(t, "http://proxy.example:8080"),
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	client.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		// A transport failure before WroteRequest fires can include slow proxy
		// setup time, but it is not evidence of a long-poll idle cutoff.
		return nil, io.ErrUnexpectedEOF
	})
	client.pollElapsedSince = func(time.Time) time.Duration { return 30 * time.Second }

	_, _, err = client.Poll(context.Background(), 1)
	require.Error(t, err)
	require.Equal(t, 35*time.Second, client.effectivePollTimeout())
}

func TestPollDeadlineTimeoutUsesRequestedPollTimeout(t *testing.T) {
	t.Parallel()

	require.Equal(
		t,
		1*time.Second,
		(config.ControlPlaneConfig{
			PollTimeout:           500 * time.Millisecond,
			PollDeadlineGuardrail: 500 * time.Millisecond,
		}).PollDeadlineTimeoutOrDefault(),
	)
}

func TestPollTimeoutMillisecondsRoundsPositiveSubMillisecondDurationUp(t *testing.T) {
	t.Parallel()

	require.EqualValues(t, 1, pollTimeoutMilliseconds(time.Nanosecond))
}

func TestTunnelServiceClientPollSurfacesAPIErrorCode(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tunnels/"+url.PathEscape(tunnelID)+"/poll" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Fatalf("unexpected auth header: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "req_certificate_required")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Your request must be made with a client certificate in addition to your API key.","type":"invalid_request_error","code":"certificate_required"}}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	_, requestID, err := client.Poll(context.Background(), 1)
	if !assert.Error(t, err, "expected error for mTLS-required poll request without certificate") {
		return
	}
	assert.Equal(t, types.TunnelServiceRequestID("req_certificate_required"), requestID)
	assert.ErrorContains(t, err, "unexpected status 401")
	assert.ErrorContains(t, err, "certificate_required")
	var statusErr *APIStatusError
	if !assert.ErrorAs(t, err, &statusErr) {
		return
	}
	assert.Equal(t, http.StatusUnauthorized, statusErr.StatusCode())
	assert.Equal(t, "certificate_required", statusErr.Code())
}

func TestTunnelServiceClientPollAddsMitigationForTunnelServiceErrorCode(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Access denied: this tunnel requires an active organization context.","type":"invalid_request_error","code":"tunnel_active_organization_required"}}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	_, _, err = client.Poll(context.Background(), 1)
	if !assert.Error(t, err, "expected organization-context error") {
		return
	}
	assert.ErrorContains(t, err, "tunnel_active_organization_required")
	assert.ErrorContains(t, err, "control_plane.organization_id")
	var statusErr *APIStatusError
	if !assert.ErrorAs(t, err, &statusErr) {
		return
	}
	assert.Contains(t, statusErr.Mitigation(), "CONTROL_PLANE_ORGANIZATION_ID")
}

func TestTunnelServiceClientControlPlaneMTLS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		minimum, serverMax uint16
	}{
		{"default", 0, tls.VersionTLS12},
		{"require TLS 1.3", tls.VersionTLS13, tls.VersionTLS13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testControlPlaneMTLS(t, tc.minimum, tc.serverMax)
		})
	}
}

func testControlPlaneMTLS(t *testing.T, minimum, serverMax uint16) {
	t.Helper()
	const (
		tunnelID = "tunnel_0123456789abcdef0123456789abcdef"
		apiKey   = "test-api-key"
	)

	material := newControlPlaneMTLSTestMaterial(t)

	var (
		mu       sync.Mutex
		seenPath = map[string]int{}
	)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "missing client certificate", http.StatusUnauthorized)
			return
		}
		assert.Equal(t, serverMax, r.TLS.Version)
		if got := r.TLS.PeerCertificates[0].Subject.CommonName; got != "control-plane-client" {
			http.Error(w, "unexpected client certificate", http.StatusUnauthorized)
			return
		}

		mu.Lock()
		seenPath[r.URL.Path]++
		mu.Unlock()

		switch r.URL.Path {
		case "/v1/tunnels/" + url.PathEscape(tunnelID):
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"` + tunnelID + `","name":"mtls-test","description":"fake tunnel-service"}`))
		case "/v1/tunnels/" + url.PathEscape(tunnelID) + "/poll":
			assert.Equal(t, http.MethodGet, r.Method)
			assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusNoContent)
		case "/v1/tunnels/" + url.PathEscape(tunnelID) + "/response":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"))
			assert.Equal(t, "shard-mtls", r.Header.Get("X-Tunnel-Shard-Token"))
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{material.serverCertificate},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    material.caPool,
		MinVersion:   tls.VersionTLS12,
		MaxVersion:   serverMax,
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:           mustParseURL(t, server.URL),
		TunnelID:          types.TunnelID(tunnelID),
		APIKey:            apiKey,
		PollTimeout:       time.Second,
		ClientCertificate: material.clientCertificate,
		TLSPolicy:         tlsconfig.Policy{MinVersion: minimum},
	}, &tlsconfig.Bundle{RootCAs: material.caPool}, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	metadata, err := client.FetchTunnelMetadata(context.Background())
	require.NoError(t, err)
	require.Equal(t, tunnelID, metadata.ID)

	commands, _, err := client.Poll(context.Background(), 1)
	require.NoError(t, err)
	require.Nil(t, commands)

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-mtls")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	_, err = client.PostResponse(ctx, types.RequestID("req-mtls"), types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, seenPath["/v1/tunnels/"+url.PathEscape(tunnelID)])
	require.Equal(t, 1, seenPath["/v1/tunnels/"+url.PathEscape(tunnelID)+"/poll"])
	require.Equal(t, 1, seenPath["/v1/tunnels/"+url.PathEscape(tunnelID)+"/response"])
}

func TestControlPlaneTLSMinimumCoversRuntimeAndManagedCredentials(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	server.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	newClient := func(minimum uint16) *TunnelServiceClient {
		client, err := NewTunnelServiceClient(t.Context(), &config.ControlPlaneConfig{
			BaseURL:   mustParseURL(t, server.URL),
			TunnelID:  "test-tunnel",
			APIKey:    "fixture-key",
			TLSPolicy: tlsconfig.Policy{MinVersion: minimum},
		}, &tlsconfig.Bundle{RootCAs: roots}, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
		require.NoError(t, err)
		client.managedCloudflareRetryAttempts = 1
		client.responseRetryAttempts = 1
		return client
	}

	_, _, err := newClient(0).Poll(t.Context(), 1)
	require.NoError(t, err, "the default transport should still negotiate TLS 1.2")
	require.Equal(t, int32(1), requests.Load())

	strict := newClient(tls.VersionTLS13)
	_, _, err = strict.Poll(t.Context(), 1)
	require.Error(t, err)
	_, err = strict.FetchTunnelMetadata(t.Context())
	require.Error(t, err)
	ctx := tunnelctx.ContextWithChannel(tunnelctx.ContextWithShardToken(t.Context(), "fixture-shard"), types.DefaultChannel)
	_, err = strict.PostResponse(ctx, "request", types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
	require.Error(t, err)
	_, err = strict.FetchManagedCloudflareTunnel(t.Context())
	require.Error(t, err)
	require.Equal(t, int32(1), requests.Load(), "no authenticated request should reach the TLS 1.2 peer under a 1.3 minimum")
}

func TestResidencyControlPlaneOperationsRejectRedirects(t *testing.T) {
	t.Parallel()
	forwarded := make(chan string, 10)
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded <- r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(destination.Close)
	observed := make(chan string, 4)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observed <- r.URL.Path
		http.Redirect(w, r, destination.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)
	client, err := NewTunnelServiceClient(t.Context(), &config.ControlPlaneConfig{
		Residency: "eu", BaseURL: mustParseURL(t, origin.URL),
		TunnelID: types.TunnelID("tunnel_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), APIKey: "fixture-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)
	client.responseRetryAttempts = 1
	client.managedCloudflareRetryAttempts = 1
	_, err = client.FetchTunnelMetadata(t.Context())
	require.Error(t, err)
	_, _, err = client.Poll(t.Context(), 1)
	require.Error(t, err)
	ctx := tunnelctx.ContextWithShardToken(t.Context(), "fixture-shard")
	_, err = client.PostResponse(ctx, types.RequestID("fixture-command"), types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
	require.Error(t, err)
	_, err = client.FetchManagedCloudflareTunnel(t.Context())
	require.Error(t, err)
	require.Len(t, observed, 4, "every operation must reach the original endpoint before redirect rejection")
	require.Empty(t, forwarded, "a redirect must never receive a request, credential, or command token")
}

func TestTunnelServiceClientPostResponseSuccess(t *testing.T) {
	t.Parallel()

	const (
		tunnelID   = "cli-tunnel"
		apiKey     = "test-api-key"
		requestID  = "req-123"
		shardToken = "shard-post-success"
	)

	var (
		seenMethod string
		seenPath   string
		seenBody   []byte
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.Path

		assert.Equal(t, "Bearer "+apiKey, r.Header.Get("Authorization"), "unexpected Authorization header")
		assert.Empty(t, r.Header.Get("X-Tunnel-ID"), "X-Tunnel-ID header should be omitted")
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"), "unexpected Content-Type header")
		assert.Equal(t, version.UserAgent, r.Header.Get("User-Agent"), "unexpected User-Agent header")
		assert.Equal(t, version.ClientName, r.Header.Get(headerTunnelClientName), "unexpected tunnel client name header")
		assert.Equal(t, version.Version, r.Header.Get(headerTunnelClientVersion), "unexpected tunnel client version header")

		var err error
		seenBody, err = io.ReadAll(r.Body)
		assert.NoError(t, err, "read request body")

		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	id, err := jsonrpc.MakeID("1")
	if !assert.NoError(t, err, "MakeID failed") {
		return
	}

	response := &jsonrpc.Response{
		ID:     id,
		Result: json.RawMessage(`{"ok":true}`),
	}
	rawResponse := encodeResponse(t, response)

	ctx := tunnelctx.ContextWithShardToken(context.Background(), shardToken)
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)

	headers := http.Header{
		"Mcp-Session-Id": {"abc123"},
	}

	resp := types.NewTunnelResponse(types.DefaultChannel, rawResponse, http.StatusOK, headers)
	_, err = client.PostResponse(
		ctx,
		types.RequestID(requestID),
		resp,
	)
	if !assert.NoError(t, err, "PostResponse failed") {
		return
	}

	assert.Equal(t, http.MethodPost, seenMethod, "unexpected HTTP method")
	assert.Equal(t, "/v1/tunnels/"+url.PathEscape(tunnelID)+"/response", seenPath, "unexpected request path")

	var payload struct {
		RequestID   string          `json:"request_id"`
		Channel     string          `json:"channel"`
		RPCResp     json.RawMessage `json:"resp_json"`
		RespHeaders http.Header     `json:"resp_headers"`
		RespCode    int             `json:"resp_code"`
		RespType    string          `json:"resp_type"`
	}

	if assert.NoError(t, json.Unmarshal(seenBody, &payload), "unmarshal request payload") {
		assert.Equal(t, requestID, payload.RequestID, "unexpected request_id")
		assert.Equal(t, types.DefaultChannel.String(), payload.Channel, "unexpected channel")
		assert.JSONEq(t, `{"jsonrpc":"2.0","id":"1","result":{"ok":true}}`, string(payload.RPCResp), "unexpected rpc_resp")
		assert.Equal(t, headers, payload.RespHeaders, "unexpected resp_headers")
		assert.Equal(t, http.StatusOK, payload.RespCode, "unexpected resp_code")
		assert.Equal(t, string(wiretypes.ResponsePayloadJSONRPC), payload.RespType, "unexpected resp_type")
	}
}

func TestTunnelServiceClientPostResponseSanitizesResponseHeaders(t *testing.T) {
	t.Parallel()

	requestHeaders := http.Header{
		"Access-Control-Expose-Headers": {"Mcp-Protocol-Version"},
		"Connection":                    {" Content-Type, Mcp-Session-Id "},
		"Content-Type":                  {"application/json"},
		"Last-Event-ID":                 {"event-secret"},
		"Mcp-Protocol-Version":          {"2025-03-26"},
		"Mcp-Session-Id":                {"session-secret"},
		"Set-Cookie":                    {"target-session=secret"},
		"WWW-Authenticate":              {`Bearer realm="first"`, "", `Bearer realm="second"`},
		"X-Internal-Response":           {"internal-secret"},
		"x-ReQuEsT-iD":                  {"upstream-id"},
		"X-Tunnel-Mcp-Request-Id":       {"ignored-alias"},
		"cOnNeCtIoN":                    {" Last-Event-ID, X-Internal-Response "},
		"mcp-protocol-version":          {"", "2025-06-18"},
		"wWw-aUtHeNtIcAtE":              {`Bearer realm="third"`},
	}
	wantHeaders := http.Header{
		"Access-Control-Expose-Headers": {"Mcp-Protocol-Version"},
		"Mcp-Protocol-Version":          {"2025-03-26", "2025-06-18"},
		"Www-Authenticate":              {`Bearer realm="first"`, `Bearer realm="second"`, `Bearer realm="third"`},
		"X-Tunnel-Mcp-Request-Id":       {"upstream-id"},
	}

	tests := []struct {
		name         string
		responseType wiretypes.ResponsePayloadType
		response     func() *types.TunnelResponse
	}{
		{
			name:         "jsonrpc response",
			responseType: wiretypes.ResponsePayloadJSONRPC,
			response: func() *types.TunnelResponse {
				return types.NewTunnelResponse(
					types.DefaultChannel,
					json.RawMessage(`{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"failed"}}`),
					http.StatusBadGateway,
					requestHeaders,
				)
			},
		},
		{
			name:         "jsonrpc notification",
			responseType: wiretypes.ResponsePayloadJSONRPCNotify,
			response: func() *types.TunnelResponse {
				return types.NewJSONRPCNotification(
					types.ChannelHarpoon,
					json.RawMessage(`{"jsonrpc":"2.0","method":"notifications/progress"}`),
					http.StatusOK,
					requestHeaders,
				)
			},
		},
		{
			name:         "notification acknowledgment",
			responseType: wiretypes.ResponsePayloadNotifyAck,
			response: func() *types.TunnelResponse {
				return types.NewNotificationAck(types.DefaultChannel, http.StatusAccepted, requestHeaders)
			},
		},
		{
			name:         "session termination",
			responseType: wiretypes.ResponsePayloadSessionTermination,
			response: func() *types.TunnelResponse {
				return types.NewSessionTerminationResponse(types.DefaultChannel, http.StatusNoContent, requestHeaders)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var seenBody []byte
			server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var err error
				seenBody, err = io.ReadAll(r.Body)
				require.NoError(t, err)
				w.WriteHeader(http.StatusOK)
			}))

			client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
				BaseURL:  mustParseURL(t, server.URL),
				TunnelID: types.TunnelID("response-header-boundary"),
				APIKey:   "test-api-key",
			}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
			require.NoError(t, err)

			ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-response-header-boundary")
			_, err = client.PostResponse(ctx, types.RequestID("request-response-header-boundary"), tc.response())
			require.NoError(t, err)

			var payload struct {
				ResponseHeaders http.Header                   `json:"resp_headers"`
				ResponseType    wiretypes.ResponsePayloadType `json:"resp_type"`
			}
			require.NoError(t, json.Unmarshal(seenBody, &payload))
			require.Equal(t, tc.responseType, payload.ResponseType)
			require.Equal(t, wantHeaders, payload.ResponseHeaders)
			require.Equal(t, `Bearer realm="first"`, payload.ResponseHeaders.Get("WWW-Authenticate"))
		})
	}
}

func TestSanitizeMCPResponseHeadersPreservesCanonicalAllowlist(t *testing.T) {
	t.Parallel()

	input := http.Header{
		"access-control-expose-headers": {"Mcp-Session-Id"},
		"content-type":                  {"application/json"},
		"last-event-id":                 {"event-1"},
		"mcp-protocol-version":          {"2025-06-18"},
		"mcp-session-id":                {"session-1"},
		"www-authenticate":              {`Bearer realm="mcp"`},
	}
	want := http.Header{
		"Access-Control-Expose-Headers": {"Mcp-Session-Id"},
		"Content-Type":                  {"application/json"},
		"Last-Event-Id":                 {"event-1"},
		"Mcp-Protocol-Version":          {"2025-06-18"},
		"Mcp-Session-Id":                {"session-1"},
		"Www-Authenticate":              {`Bearer realm="mcp"`},
	}

	wireBytes, err := json.Marshal(sanitizeMCPResponseHeaders(input))
	require.NoError(t, err)
	var roundTripped http.Header
	require.NoError(t, json.Unmarshal(wireBytes, &roundTripped))
	require.Equal(t, want, roundTripped)
	for name, values := range want {
		require.Equal(t, values, roundTripped.Values(name), name)
		require.NotEmpty(t, roundTripped.Get(name), name)
	}
}

func TestSanitizeMCPResponseHeadersDropsConnectionNominatedRequestID(t *testing.T) {
	t.Parallel()
	headers := http.Header{"X-Request-Id": {"upstream-id"}}
	headers.Set("Connection", "X-REQUEST-ID")
	require.Empty(t, sanitizeMCPResponseHeaders(headers))
}

func TestTunnelServiceClientPostResponseOAuthDiscovery(t *testing.T) {
	t.Parallel()

	const (
		tunnelID   = "cli-tunnel"
		apiKey     = "test-api-key"
		requestID  = "req-oauth"
		shardToken = "shard-oauth"
	)

	var (
		seenMethod string
		seenPath   string
		seenBody   []byte
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.Path
		body, _ := io.ReadAll(r.Body)
		seenBody = body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err, "NewTunnelServiceClient failed")

	ctx := tunnelctx.ContextWithShardToken(context.Background(), shardToken)
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	headers := http.Header{
		"Cache-Control":    {"no-store"},
		"Content-Type":     {"application/json"},
		"Location":         {"https://example.com/authorize"},
		"Pragma":           {"no-cache"},
		"Retry-After":      {"30"},
		"WWW-Authenticate": {`Bearer realm="oauth"`},
		"X-Preserved":      {"local-oauth-contract"},
	}
	resp := types.NewOAuthDiscoveryResponse(
		types.DefaultChannel,
		json.RawMessage(`{"resource":"https://example.com"}`),
		http.StatusOK,
		headers,
	)

	_, err = client.PostResponse(ctx, types.RequestID(requestID), resp)
	require.NoError(t, err, "PostResponse failed")

	require.Equal(t, http.MethodPost, seenMethod, "unexpected HTTP method")
	require.Equal(t, "/v1/tunnels/"+url.PathEscape(tunnelID)+"/response", seenPath, "unexpected request path")

	var payload struct {
		RequestID   string          `json:"request_id"`
		Channel     string          `json:"channel"`
		RPCResp     json.RawMessage `json:"resp_json"`
		RespHeaders http.Header     `json:"resp_headers"`
		RespCode    int             `json:"resp_code"`
		RespType    string          `json:"resp_type"`
	}

	require.NoError(t, json.Unmarshal(seenBody, &payload), "unmarshal request payload")
	require.Equal(t, requestID, payload.RequestID, "unexpected request_id")
	require.Equal(t, types.DefaultChannel.String(), payload.Channel, "unexpected channel")
	require.JSONEq(t, `{"resource":"https://example.com"}`, string(payload.RPCResp), "unexpected payload")
	require.Equal(t, http.StatusOK, payload.RespCode, "unexpected resp_code")
	require.Equal(t, string(wiretypes.ResponsePayloadOAuth), payload.RespType, "unexpected resp_type")
	require.Equal(t, headers, payload.RespHeaders)
}

func TestTunnelServiceClientPostResponsePrefersResponseChannel(t *testing.T) {
	t.Parallel()

	const (
		tunnelID   = "cli-tunnel"
		apiKey     = "test-api-key"
		requestID  = "req-channel-response"
		shardToken = "shard-channel-response"
		channel    = types.ChannelHarpoon
	)

	var seenBody []byte

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seenBody = body
		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err, "NewTunnelServiceClient failed")

	ctx := tunnelctx.ContextWithShardToken(context.Background(), shardToken)
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)

	resp := types.NewNotificationAck(channel, http.StatusOK, http.Header{})
	_, err = client.PostResponse(ctx, types.RequestID(requestID), resp)
	require.NoError(t, err, "PostResponse failed")

	var payload struct {
		RequestID string `json:"request_id"`
		Channel   string `json:"channel"`
	}
	require.NoError(t, json.Unmarshal(seenBody, &payload), "unmarshal request payload")
	require.Equal(t, requestID, payload.RequestID)
	require.Equal(t, channel.String(), payload.Channel)
}

func TestTunnelServiceClientPostResponsePropagatesClientRequestID(t *testing.T) {
	t.Parallel()

	const (
		controlPlaneRequestID = "ctl-req-123"
		tunnelID              = "cli-tunnel"
		apiKey                = "test-api-key"
		requestID             = "req-123"
		shardToken            = "shard-client-request"
	)

	var seenClientRequestID string

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenClientRequestID = r.Header.Get("X-Client-Request-Id")
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	id, err := jsonrpc.MakeID("1")
	if !assert.NoError(t, err, "MakeID failed") {
		return
	}

	ctx := tunnelctx.ContextWithShardToken(context.Background(), shardToken)
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	ctx = tunnelctx.ContextWithControlPlaneCommandRequestID(ctx, types.ControlPlaneRequestID(controlPlaneRequestID))
	response := &jsonrpc.Response{
		ID:     id,
		Result: json.RawMessage(`{"ok":true}`),
	}
	rawResponse := encodeResponse(t, response)

	resp := types.NewTunnelResponse(types.DefaultChannel, rawResponse, http.StatusOK, nil)
	_, err = client.PostResponse(
		ctx,
		types.RequestID(requestID),
		resp,
	)
	if !assert.NoError(t, err, "PostResponse failed") {
		return
	}

	assert.Equal(t, controlPlaneRequestID, seenClientRequestID, "expected X-Client-Request-Id header to propagate")
}

func TestTunnelServiceClientPostResponsePropagatesShardToken(t *testing.T) {
	t.Parallel()

	const (
		shardToken = "shard-xyz"
		tunnelID   = "cli-tunnel"
		apiKey     = "test-api-key"
		requestID  = "req-123"
	)

	var seenShardToken string

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenShardToken = r.Header.Get("X-Tunnel-Shard-Token")
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	id, err := jsonrpc.MakeID("1")
	if !assert.NoError(t, err, "MakeID failed") {
		return
	}

	ctx := tunnelctx.ContextWithShardToken(context.Background(), shardToken)
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	response := &jsonrpc.Response{
		ID:     id,
		Result: json.RawMessage(`{"ok":true}`),
	}
	rawResponse := encodeResponse(t, response)

	resp := types.NewTunnelResponse(types.DefaultChannel, rawResponse, http.StatusOK, nil)
	_, err = client.PostResponse(
		ctx,
		types.RequestID(requestID),
		resp,
	)
	if !assert.NoError(t, err, "PostResponse failed") {
		return
	}

	assert.Equal(t, shardToken, seenShardToken, "expected X-Tunnel-Shard-Token header to propagate")
}

func TestPostResponseRoutingCompatibility(t *testing.T) {
	t.Parallel()
	for _, base := range []string{"/v1/tunnels", "/v2/tunnels"} {
		for _, tc := range []struct {
			name, command, initial, progress, final string
		}{
			{"legacy", "old/+=", "", "", ""},
			{"poll-only", "other.+/=", "first~", "", ""},
			{"refresh", strings.Repeat("x", wiretypes.MaxRoutingTokenBytes+1), "first~", "next/+=", "last.!"},
		} {
			t.Run(tc.name+base, func(t *testing.T) {
				t.Parallel()
				steps := []struct {
					method, path, sent, hint string
					payload                  wiretypes.ResponsePayloadType
				}{
					{"GET", "/poll", "", tc.initial, ""},
					{"POST", "/response", tc.command, tc.progress, wiretypes.ResponsePayloadJSONRPCNotify},
					{"GET", "/poll", cmp.Or(tc.progress, tc.initial), tc.progress, ""},
					{"POST", "/response", tc.command, tc.final, wiretypes.ResponsePayloadJSONRPC},
					{"GET", "/poll", cmp.Or(tc.final, tc.progress, tc.initial), "", ""},
				}
				var calls atomic.Int32
				server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					i := int(calls.Add(1)) - 1
					if !assert.Less(t, i, len(steps)) {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					step := steps[i]
					assert.Equal(t, step.method, r.Method)
					assert.Equal(t, base+"/tunnel"+step.path, r.URL.Path)
					values := r.Header.Values(wiretypes.ShardTokenHeader)
					if step.sent == "" {
						assert.Zero(t, len(values))
					} else {
						assert.True(t, len(values) == 1 && values[0] == step.sent, "wrong token at step %d", i+1)
					}
					if step.hint != "" {
						w.Header().Set(wiretypes.ShardTokenHeader, step.hint)
					}
					switch {
					case i == 0:
						_, _ = io.WriteString(w, `{"commands":[{"request_id":"req","shard_token":"`+tc.command+`","command_type":"jsonrpc","jsonrpc":{"jsonrpc":"2.0","id":1,"method":"tools/list"}}]}`)
					case step.payload != "":
						var payload wiretypes.TunnelResponsePayload
						assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
						assert.Equal(t, "req", payload.RequestID)
						assert.Equal(t, step.payload, payload.ResponseType)
						w.WriteHeader(http.StatusOK)
					default:
						w.WriteHeader(http.StatusNoContent)
					}
				}))
				client, err := NewTunnelServiceClient(t.Context(), &config.ControlPlaneConfig{
					BaseURL: mustParseURL(t, server.URL), TunnelBasePath: base, TunnelID: "tunnel", APIKey: "fixture-api-key",
				}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
				require.NoError(t, err)
				commands, _, err := client.Poll(t.Context(), 1)
				require.NoError(t, err)
				require.Equal(t, 1, len(commands))
				cmd := commands[0]
				ctx := routingCommandContext(t, cmd)
				for _, response := range []*types.TunnelResponse{
					types.NewJSONRPCNotification(cmd.Channel(), json.RawMessage(`{"jsonrpc":"2.0","method":"notifications/progress"}`), http.StatusOK, nil),
					types.NewTunnelResponse(cmd.Channel(), json.RawMessage(`{"jsonrpc":"2.0","id":1,"result":{}}`), http.StatusOK, nil),
				} {
					_, err := client.PostResponse(ctx, cmd.RequestID(), response)
					require.NoError(t, err)
					_, _, err = client.Poll(t.Context(), 1)
					require.NoError(t, err)
				}
				require.Equal(t, len(steps), int(calls.Load()))
			})
		}
	}
}

func TestTunnelServiceClientPostResponseRequiresShardToken(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("request should not be sent without shard token")
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	id, err := jsonrpc.MakeID("missing-shard")
	if !assert.NoError(t, err, "MakeID failed") {
		return
	}

	response := &jsonrpc.Response{
		ID:     id,
		Result: json.RawMessage(`{"ok":true}`),
	}
	rawResponse := encodeResponse(t, response)

	resp := types.NewTunnelResponse(types.DefaultChannel, rawResponse, http.StatusOK, nil)
	_, err = client.PostResponse(
		tunnelctx.ContextWithChannel(context.Background(), types.DefaultChannel),
		types.RequestID("req-missing-shard"),
		resp,
	)
	assert.Error(t, err, "PostResponse should require a shard token")
}

func TestTunnelServiceClientPostResponseTreatsNotFoundAsSuccess(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	response := &jsonrpc.Response{
		Result: json.RawMessage(`{"ok":true}`),
	}
	rawResponse := encodeResponse(t, response)

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-404")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)

	resp := types.NewTunnelResponse(types.DefaultChannel, rawResponse, http.StatusOK, nil)
	_, err = client.PostResponse(
		ctx,
		types.RequestID("request-404"),
		resp,
	)
	assert.NoError(t, err, "PostResponse should treat 404 as success")
}

func TestTunnelServiceClientPostResponseSurfacingNonSuccess(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-502")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	rawResponse := encodeResponse(t, &jsonrpc.Response{
		Result: json.RawMessage(`{"ok":true}`),
	})

	resp := types.NewTunnelResponse(types.DefaultChannel, rawResponse, http.StatusOK, nil)
	_, err = client.PostResponse(
		ctx,
		types.RequestID("request-502"),
		resp,
	)
	assert.Error(t, err, "PostResponse should propagate non-200/404 errors")
	assert.ErrorContains(t, err, "unexpected status 502")
}

func TestTunnelServiceClientPostResponseSurfacesAPIErrorCode(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Your request must be made with a client certificate in addition to your API key.","type":"invalid_request_error","code":"certificate_required"}}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-401")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	rawResponse := encodeResponse(t, &jsonrpc.Response{
		Result: json.RawMessage(`{"ok":true}`),
	})

	resp := types.NewTunnelResponse(types.DefaultChannel, rawResponse, http.StatusOK, nil)
	_, err = client.PostResponse(ctx, types.RequestID("request-401"), resp)
	if !assert.Error(t, err, "PostResponse should propagate mTLS auth errors") {
		return
	}
	assert.ErrorContains(t, err, "unexpected status 401")
	assert.ErrorContains(t, err, "certificate_required")
	var statusErr *APIStatusError
	if !assert.ErrorAs(t, err, &statusErr) {
		return
	}
	assert.Equal(t, http.StatusUnauthorized, statusErr.StatusCode())
	assert.Equal(t, "certificate_required", statusErr.Code())
}

func TestTunnelServiceClientPostResponseNotificationAck(t *testing.T) {
	t.Parallel()

	var seenBody []byte
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		seenBody, err = io.ReadAll(r.Body)
		assert.NoError(t, err, "read request body")
		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-notif")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	notificationAck := types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{})

	_, err = client.PostResponse(
		ctx,
		types.RequestID("notif-req"),
		notificationAck,
	)
	assert.NoError(t, err, "PostResponse should allow notification acknowledgements")

	var payload map[string]any
	if assert.NoError(t, json.Unmarshal(seenBody, &payload), "unmarshal request payload") {
		assert.Equal(t, "notif-req", payload["request_id"])
		_, hasResponse := payload["rpc_resp"]
		assert.False(t, hasResponse, "rpc_resp should be omitted for notification acks")
		assert.Equal(t, string(wiretypes.ResponsePayloadNotifyAck), payload["resp_type"])
		assert.Equal(t, float64(http.StatusOK), payload["resp_code"])
	}
}

func TestTunnelServiceClientPostResponseJSONRPCNotification(t *testing.T) {
	t.Parallel()

	var seenBody []byte
	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		seenBody, err = io.ReadAll(r.Body)
		assert.NoError(t, err, "read request body")
		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID("cli-tunnel"),
		APIKey:   "test-api-key",
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	rawNotification, err := jsonrpc.EncodeMessage(&jsonrpc.Request{Method: "notifications/progress"})
	if !assert.NoError(t, err, "EncodeMessage failed") {
		return
	}

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-notify-jsonrpc")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	headers := http.Header{"Content-Type": []string{"application/json"}}

	resp := types.NewJSONRPCNotification(types.DefaultChannel, rawNotification, http.StatusOK, headers)
	_, err = client.PostResponse(
		ctx,
		types.RequestID("notif-jsonrpc"),
		resp,
	)
	assert.NoError(t, err, "PostResponse should allow JSON-RPC notifications")

	var payload struct {
		RequestID   string          `json:"request_id"`
		RPCResp     json.RawMessage `json:"resp_json"`
		RespHeaders http.Header     `json:"resp_headers"`
		RespCode    int             `json:"resp_code"`
		RespType    string          `json:"resp_type"`
	}
	if assert.NoError(t, json.Unmarshal(seenBody, &payload), "unmarshal request payload") {
		assert.Equal(t, "notif-jsonrpc", payload.RequestID)
		assert.JSONEq(t, `{"jsonrpc":"2.0","method":"notifications/progress"}`, string(payload.RPCResp))
		assert.Equal(t, headers, payload.RespHeaders)
		assert.Equal(t, http.StatusOK, payload.RespCode)
		assert.Equal(t, string(wiretypes.ResponsePayloadJSONRPCNotify), payload.RespType)
	}
}

func TestTunnelServiceClientExtraHeadersAreSent(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "true", r.Header.Get("extra-header"), "expected extra header to be sent")
		w.WriteHeader(http.StatusNoContent)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:      mustParseURL(t, server.URL),
		TunnelID:     types.TunnelID(tunnelID),
		APIKey:       apiKey,
		ExtraHeaders: map[string]string{"extra-header": "true"},
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	_, _, err = client.Poll(context.Background(), 1)
	assert.NoError(t, err, "Poll should succeed with extra headers enabled")
}

func TestTunnelServiceClientTunnelBasePath(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, urlPath, tunnelBasePath, want string
	}{
		{name: "default", want: "/v1/tunnels"},
		{name: "existing URL path", urlPath: "/gateway/", want: "/gateway/v1/tunnels"},
		{name: "custom path", tunnelBasePath: "/custom/tunnels", want: "/custom/tunnels"},
		{name: "both paths", urlPath: "/gateway/", tunnelBasePath: "/custom/tunnels/", want: "/gateway/custom/tunnels"},
		{name: "root", urlPath: "/gateway/", tunnelBasePath: "/", want: "/gateway"},
		{name: "escaped path", urlPath: "/with space/", tunnelBasePath: "/custom%2Ftunnels//nested%25/", want: "/with%20space/custom%2Ftunnels//nested%25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The released client puts the escaped tunnel ID in URL.Path.
			want := tc.want + "/id%252Fwith%2520space"
			server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer test-api-key", r.Header.Get("Authorization"))
				assert.Equal(t, []string{"example"}, r.Header.Values("X-Example-Header"))
				assert.False(t, r.URL.Query().Has("ignored"))
				switch r.Method + " " + r.URL.EscapedPath() {
				case "GET " + want:
					_, _ = io.WriteString(w, `{"id":"id/with space"}`)
				case "GET " + want + "/poll":
					w.WriteHeader(http.StatusNoContent)
				case "POST " + want + "/response":
					w.WriteHeader(http.StatusOK)
				case "GET " + want + "/cloudflare/runtime":
					_, _ = io.WriteString(w, `{"cloudflare_tunnel":{"tunnel_id":"id","name":"test","account_id":"account"},"runtime_token":"test-token"}`)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
					http.NotFound(w, r)
				}
			}))
			client, err := NewTunnelServiceClient(t.Context(), &config.ControlPlaneConfig{
				BaseURL: mustParseURL(t, server.URL+"/legacy?ignored=1"), URLPath: tc.urlPath,
				TunnelBasePath: tc.tunnelBasePath, TunnelID: "id/with space", APIKey: "test-api-key",
				ExtraHeaders: map[string]string{"X-Example-Header": "example"},
			}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
			require.NoError(t, err)

			metadata, err := client.FetchTunnelMetadata(t.Context())
			require.NoError(t, err)
			require.Equal(t, "id/with space", metadata.ID)
			_, _, err = client.Poll(t.Context(), 1)
			require.NoError(t, err)
			ctx := tunnelctx.ContextWithChannel(tunnelctx.ContextWithShardToken(t.Context(), "shard"), types.DefaultChannel)
			_, err = client.PostResponse(ctx, "request", types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
			require.NoError(t, err)
			_, err = client.FetchManagedCloudflareTunnel(t.Context())
			require.NoError(t, err)
		})
	}
}

func TestNewTunnelServiceClientRejectsInvalidExtraHeaders(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		headers map[string]string
		wantErr string
	}{
		{
			name: "conflicting case variants",
			headers: map[string]string{
				"X-Proxy-Auth": "first",
				"x-proxy-auth": "second",
			},
			wantErr: "conflicting values for case-insensitive HTTP header",
		},
		{name: "invalid name", headers: map[string]string{"Bad Header": "value"}, wantErr: "invalid HTTP header name"},
		{name: "invalid value", headers: map[string]string{"X-Test": "bad\x00value"}, wantErr: "invalid HTTP header value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
				BaseURL:      mustParseURL(t, "http://127.0.0.1:1"),
				TunnelID:     types.TunnelID("cli-tunnel"),
				APIKey:       "test-api-key",
				ExtraHeaders: tc.headers,
			}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

type warnCaptureHandler struct {
	seenOverride bool
	header       string
}

func (h *warnCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *warnCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn && (r.Message == "control-plane extra header overrides existing header" ||
		r.Message == "control-plane extra header cannot override protected header") {
		h.seenOverride = true
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "header" {
				h.header = a.Value.String()
			}
			return true
		})
	}
	return nil
}

func (h *warnCaptureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *warnCaptureHandler) WithGroup(string) slog.Handler        { return h }

func TestTunnelServiceClientExtraHeadersCannotOverrideProtectedHeaders(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Fatalf("expected protected Accept header to be preserved, got %q", got)
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	handler := &warnCaptureHandler{}
	logger := slog.New(handler)

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:      mustParseURL(t, server.URL),
		TunnelID:     types.TunnelID(tunnelID),
		APIKey:       apiKey,
		ExtraHeaders: map[string]string{"Accept": "application/problem+json"},
	}, nil, logger, &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	_, _, err = client.Poll(context.Background(), 1)
	assert.NoError(t, err, "Poll should succeed with extra headers enabled")
	assert.True(t, handler.seenOverride, "expected warning when extra header attempts to override a protected header")
	assert.Equal(t, "Accept", handler.header, "expected warning for Accept header")
}

func TestTunnelServiceClientFetchTunnelMetadata(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tunnels/"+url.PathEscape(tunnelID) {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Fatalf("unexpected auth header: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"tunnel_123", "name":"Demo tunnel", "description":"demo",
			"residency":"eu", "control_plane_url":"https://eu.api.openai.com",
			"client_release":{
				"latest_stable":{"version":"0.0.21","released_at":"2026-11-14T18:25:22Z"},
				"current":{"version":"0.0.10","released_at":"2026-07-02T18:28:29Z"},
				"upgrade":"required"
			}
		}`)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	metadata, err := client.FetchTunnelMetadata(context.Background())
	if !assert.NoError(t, err, "FetchTunnelMetadata failed") {
		return
	}
	assert.Equal(t, "tunnel_123", metadata.ID)
	assert.Equal(t, "Demo tunnel", metadata.Name)
	assert.Equal(t, "demo", metadata.Description)
	require.Equal(t, &controlplane.ClientReleaseGuidance{
		LatestStable: controlplane.ClientRelease{Version: "0.0.21", ReleasedAt: "2026-11-14T18:25:22Z"},
		Current:      &controlplane.ClientRelease{Version: "0.0.10", ReleasedAt: "2026-07-02T18:28:29Z"},
		Upgrade:      "required",
	}, metadata.ClientRelease)
}

func TestTunnelMetadataReleaseCompatibility(t *testing.T) {
	var fromLegacyService TunnelMetadata
	require.NoError(t, json.Unmarshal([]byte(`{"id":"tunnel_123"}`), &fromLegacyService))
	require.Nil(t, fromLegacyService.ClientRelease)

	for _, upgrade := range []string{"", "recommended", "required", "future-policy"} {
		release := map[string]any{
			"latest_stable": map[string]string{"version": "0.0.21", "released_at": "2026-11-14T18:25:22Z"},
		}
		if upgrade != "" {
			release["upgrade"] = upgrade
		}
		body, err := json.Marshal(map[string]any{"id": "tunnel_123", "client_release": release})
		require.NoError(t, err)
		var metadata TunnelMetadata
		require.NoError(t, json.Unmarshal(body, &metadata))
		require.NotNil(t, metadata.ClientRelease)
		require.Nil(t, metadata.ClientRelease.Current)
		require.Equal(t, upgrade, metadata.ClientRelease.Upgrade)
	}
}

func TestTunnelServiceClientFetchTunnelMetadataStatusError(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Fatalf("unexpected auth header: %q", got)
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"detail":"missing permission"}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	_, err = client.FetchTunnelMetadata(context.Background())
	if !assert.Error(t, err, "expected error for non-2xx status") {
		return
	}
	var statusErr *MetadataStatusError
	if !assert.ErrorAs(t, err, &statusErr) {
		return
	}
	assert.Equal(t, http.StatusForbidden, statusErr.StatusCode())
	assert.Equal(t, "403 Forbidden", statusErr.Status())
}

func TestTunnelServiceClientFetchManagedCloudflareTunnelUsesSecretSafeTransport(t *testing.T) {
	t.Parallel()

	const (
		tunnelID     = "cli-tunnel"
		apiKey       = "test-api-key"
		runtimeToken = "managed-runtime-secret-token"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/v1/tunnels/"+url.PathEscape(tunnelID)+"/cloudflare/runtime"; got != want {
			t.Fatalf("unexpected path: got %q want %q", got, want)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Fatalf("unexpected auth header: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"cloudflare_tunnel": {
				"tunnel_id": "provider-tunnel-id",
				"name": "managed-provider-name",
				"account_id": "provider-account-id",
				"created_at": "2026-07-31T00:00:00Z"
			},
			"runtime_token": "` + runtimeToken + `"
		}`))
	}))

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, logger, &config.LoggingConfig{HTTPRawUnsafe: true}, testMeterProvider)
	require.NoError(t, err)

	runtime, err := client.FetchManagedCloudflareTunnel(context.Background())
	require.NoError(t, err)
	require.NotNil(t, runtime)
	require.Equal(t, "provider-tunnel-id", runtime.CloudflareTunnel.TunnelID)
	require.Equal(t, "managed-provider-name", runtime.CloudflareTunnel.Name)
	require.Equal(t, "provider-account-id", runtime.CloudflareTunnel.AccountID)
	require.Equal(t, runtimeToken, runtime.RuntimeToken)
	require.NotContains(t, logs.String(), runtimeToken)
	require.NotContains(t, logs.String(), "raw http response")
}

func TestTunnelServiceClientFetchManagedCloudflareTunnelStatusErrorDoesNotReadSecretBody(t *testing.T) {
	t.Parallel()

	const (
		tunnelID     = "cli-tunnel"
		runtimeToken = "managed-runtime-secret-token"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"` + runtimeToken + `"}}`))
	}))

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   "test-api-key",
	}, nil, logger, &config.LoggingConfig{HTTPRawUnsafe: true}, testMeterProvider)
	require.NoError(t, err)

	_, err = client.FetchManagedCloudflareTunnel(context.Background())
	require.Error(t, err)
	var statusErr *APIStatusError
	require.ErrorAs(t, err, &statusErr)
	require.Equal(t, http.StatusNotFound, statusErr.StatusCode())
	require.NotContains(t, err.Error(), runtimeToken)
	require.NotContains(t, logs.String(), runtimeToken)
}

type errorReadCloser struct {
	err error
}

func (r errorReadCloser) Read(_ []byte) (int, error) {
	return 0, r.err
}

func (errorReadCloser) Close() error {
	return nil
}

func TestNewAPIStatusErrorDrainsOversizedErrorBody(t *testing.T) {
	t.Parallel()

	resp := &http.Response{
		StatusCode: http.StatusBadGateway,
		Status:     "502 Bad Gateway",
		Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", maxControlPlaneErrorBodySize+17))),
	}

	statusErr := newAPIStatusError("controlplane client: unexpected status", resp, time.Now())

	assert.Equal(t, http.StatusBadGateway, statusErr.StatusCode())
	remainder, err := io.ReadAll(resp.Body)
	assert.NoError(t, err)
	assert.Empty(t, remainder)
}

func TestNewAPIStatusErrorTruncatesInvalidErrorBody(t *testing.T) {
	t.Parallel()

	resp := &http.Response{
		StatusCode: http.StatusBadGateway,
		Status:     "502 Bad Gateway",
		Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", maxControlPlaneErrorBodySize+17))),
	}

	statusErr := newAPIStatusError("controlplane client: unexpected status", resp, time.Now())

	assert.Equal(t, http.StatusBadGateway, statusErr.StatusCode())
	assert.Empty(t, statusErr.Code())
	assert.Empty(t, statusErr.Message())
	assert.Len(t, statusErr.Detail(), 1027)
	assert.True(t, strings.HasSuffix(statusErr.Detail(), "..."))
}

func TestNewAPIStatusErrorHandlesBodyReadFailure(t *testing.T) {
	t.Parallel()

	resp := &http.Response{
		StatusCode: http.StatusBadGateway,
		Status:     "502 Bad Gateway",
		Body:       errorReadCloser{err: errors.New("boom")},
	}

	statusErr := newAPIStatusError("controlplane client: unexpected status", resp, time.Now())

	assert.Equal(t, http.StatusBadGateway, statusErr.StatusCode())
	assert.Empty(t, statusErr.Code())
	assert.Equal(t, "read error body: boom", statusErr.Message())
	assert.Equal(t, "read error body: boom", statusErr.Detail())
}

func TestPopulateAPIStatusErrorDefensiveParsing(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		body        string
		wantCode    string
		wantType    string
		wantMessage string
		wantDetail  string
	}{
		{
			name: "empty body",
			body: " \n\t ",
		},
		{
			name:       "malformed json",
			body:       `{"error":`,
			wantDetail: `{"error":`,
		},
		{
			name:        "top-level api error",
			body:        `{"message":"missing cert","type":"invalid_request_error","code":"certificate_required"}`,
			wantCode:    "certificate_required",
			wantType:    "invalid_request_error",
			wantMessage: "missing cert",
			wantDetail:  "certificate_required: missing cert",
		},
		{
			name:        "nested api error",
			body:        `{"error":{"message":"missing cert","type":"invalid_request_error","code":"certificate_required"}}`,
			wantCode:    "certificate_required",
			wantType:    "invalid_request_error",
			wantMessage: "missing cert",
			wantDetail:  "certificate_required: missing cert",
		},
		{
			name:        "detail string",
			body:        `{"detail":"missing cert"}`,
			wantMessage: "missing cert",
			wantDetail:  "missing cert",
		},
		{
			name:        "detail object",
			body:        `{"detail":{"reason":"certificate_required"}}`,
			wantMessage: `{"reason":"certificate_required"}`,
			wantDetail:  `{"reason":"certificate_required"}`,
		},
		{
			name:       "unexpected json shape",
			body:       `["not","an","object"]`,
			wantDetail: `["not","an","object"]`,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			statusErr := &APIStatusError{}

			populateAPIStatusError(statusErr, []byte(testCase.body))

			assert.Equal(t, testCase.wantCode, statusErr.Code())
			assert.Equal(t, testCase.wantType, statusErr.Type())
			assert.Equal(t, testCase.wantMessage, statusErr.Message())
			assert.Equal(t, testCase.wantDetail, statusErr.Detail())
		})
	}
}

func TestTunnelServiceClientFetchTunnelMetadataSurfacesAPIErrorCode(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Fatalf("unexpected auth header: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Your request must be made with a client certificate in addition to your API key.","type":"invalid_request_error","code":"certificate_required"}}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:  mustParseURL(t, server.URL),
		TunnelID: types.TunnelID(tunnelID),
		APIKey:   apiKey,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	_, err = client.FetchTunnelMetadata(context.Background())
	if !assert.Error(t, err, "expected error for mTLS-required metadata request without certificate") {
		return
	}
	assert.ErrorContains(t, err, "certificate_required")
	assert.ErrorContains(t, err, "client certificate")
	var statusErr *MetadataStatusError
	if !assert.ErrorAs(t, err, &statusErr) {
		return
	}
	assert.Equal(t, http.StatusUnauthorized, statusErr.StatusCode())
	assert.Equal(t, "certificate_required", statusErr.Code())
	assert.Equal(t, "invalid_request_error", statusErr.Type())
	assert.Contains(t, statusErr.Message(), "client certificate")
}

func TestTunnelServiceClientWarnsWhenServerExceedsLimit(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	// Prepare a poll payload with 3 commands while we'll request limit=1.
	const body = `{
  "commands": [
    {
      "command_type": "jsonrpc",
      "request_id": "cmd-1",
      "shard_token": "sh-1",
      "jsonrpc": {"jsonrpc":"2.0","id":1,"method":"initialize"},
      "created_at": "2025-10-29T23:08:09Z",
      "headers": {"X": ["y"]}
    },
    {
      "command_type": "jsonrpc",
      "request_id": "cmd-2",
      "shard_token": "sh-2",
      "jsonrpc": {"jsonrpc":"2.0","id":2,"method":"noop"},
      "created_at": "2025-10-29T23:08:10Z",
      "headers": {"X": ["y"]}
    },
    {
      "command_type": "jsonrpc",
      "request_id": "cmd-3",
      "shard_token": "sh-3",
      "jsonrpc": {"jsonrpc":"2.0","id":3,"method":"noop"},
      "created_at": "2025-10-29T23:08:11Z",
      "headers": {"X": ["y"]}
    }
  ]
}`

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tunnels/"+url.PathEscape(tunnelID)+"/poll" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))

	// Capture warnings/errors.
	var cap dropWarnCapture
	logger := slog.New(&dropWarnHandler{cap: &cap})

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID(tunnelID),
		APIKey:      apiKey,
		PollTimeout: time.Second,
	}, nil, logger, &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cmds, _, err := client.Poll(ctx, 1)
	if !assert.NoError(t, err, "Poll failed") {
		return
	}
	// Server returning more than requested should be logged, but we should not drop commands.
	assert.Len(t, cmds, 3)

	assert.True(t, cap.seen, "expected warning/error when server returns more than requested limit")
	assert.Equal(t, 1, cap.limit)
	assert.Equal(t, 3, cap.total)
}

type dropWarnHandler struct {
	cap *dropWarnCapture
}

func (h *dropWarnHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return true
}

func (h *dropWarnHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == "control-plane returned more commands than requested limit" {
		h.cap.seen = true
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "limit":
				if v, ok := a.Value.Any().(int); ok {
					h.cap.limit = v
				} else if a.Value.Kind() == slog.KindInt64 {
					h.cap.limit = int(a.Value.Int64())
				}
			case "total":
				if v, ok := a.Value.Any().(int); ok {
					h.cap.total = v
				} else if a.Value.Kind() == slog.KindInt64 {
					h.cap.total = int(a.Value.Int64())
				}
			}
			return true
		})
	}
	return nil
}

func (h *dropWarnHandler) WithAttrs(attrs []slog.Attr) slog.Handler { return h }
func (h *dropWarnHandler) WithGroup(name string) slog.Handler       { return h }

type dropWarnCapture struct {
	seen  bool
	limit int
	total int
}

func TestTunnelServiceClientUsesProxy(t *testing.T) {
	t.Parallel()

	const (
		tunnelID = "cli-tunnel"
		apiKey   = "test-api-key"
	)

	targetCalled := make(chan struct{}, 1)
	targetServer := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalled <- struct{}{}
		http.Error(w, "unexpected direct request", http.StatusBadGateway)
	}))

	proxyCalled := make(chan struct{}, 1)
	proxyServer := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyCalled <- struct{}{}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"commands":[]}`))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, targetServer.URL),
		TunnelID:    types.TunnelID(tunnelID),
		APIKey:      apiKey,
		PollTimeout: time.Second,
		HTTPProxy:   mustParseURL(t, proxyServer.URL),
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if err != nil {
		t.Fatalf("NewTunnelServiceClient failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_, _, err = client.Poll(ctx, 1)
	if err != nil {
		t.Fatalf("Poll failed: %v", err)
	}

	select {
	case <-proxyCalled:
	default:
		t.Fatalf("expected proxy to receive request")
	}
	select {
	case <-targetCalled:
		t.Fatalf("expected target server not to be called directly")
	default:
	}
}

type idleCloseRecorder struct {
	http.RoundTripper
	closes int
}

func (r *idleCloseRecorder) CloseIdleConnections() { r.closes++ }

func TestPollClosesIdleConnectionsOnlyOnRetryAfterWrittenTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		written    bool
		err        error
		wantCloses int
	}{
		{"sent timeout", true, context.DeadlineExceeded, 1},
		{"dial timeout", false, context.DeadlineExceeded, 0},
		{"canceled", true, context.Canceled, 0},
		{"disconnect", true, io.ErrUnexpectedEOF, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := newResponseRetryTestClient(t)
			var polls, uploads int
			transport := &idleCloseRecorder{RoundTripper: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost {
					uploads++
					return testHTTPResponse(req, http.StatusOK, nil), nil
				}
				polls++
				if polls == 1 {
					if tc.written {
						httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
					}
					return nil, tc.err
				}
				return testHTTPResponse(req, http.StatusNoContent, nil), nil
			})}
			client.client.Transport = transport
			_, _, err := client.Poll(t.Context(), 1)
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, 1, polls)
			_, err = client.PostResponse(responseContext(t.Context(), "shard", ""), "request",
				types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
			require.NoError(t, err)
			require.Equal(t, 1, uploads)
			require.Zero(t, transport.closes)
			for range 2 {
				_, _, err = client.Poll(t.Context(), 1)
				require.NoError(t, err)
				require.Equal(t, tc.wantCloses, transport.closes)
			}
			require.Equal(t, 3, polls)
			require.Equal(t, 1, uploads)
		})
	}
}

func TestRetiredPollConnectionsCloseAfterLastRequest(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	finish := make(chan struct{})
	closed := make(chan string, 8)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Peer", r.RemoteAddr)
		if r.Method == http.MethodPost {
			w.(http.Flusher).Flush()
			select {
			case <-finish:
				_, _ = io.WriteString(w, "ack")
			case <-r.Context().Done():
			}
		}
	}))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- conn.RemoteAddr().String():
			case <-ctx.Done():
			}
		}
	}
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer cancel()

	template := server.Client().Transport.(*http.Transport).Clone()
	template.IdleConnTimeout = 0
	client := &http.Client{Transport: newRecoveringTransport(template)}
	defer client.CloseIdleConnections()
	do := func(ctx context.Context, method string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL, nil)
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.Equal(t, 2, resp.ProtoMajor)
		return resp
	}
	poll := func() (string, *connectionPool) {
		t.Helper()
		receipt := newResponseReceiptRecorder(time.Now)
		resp := do(contextWithResponseReceiptRecorder(ctx, receipt), http.MethodGet)
		require.NoError(t, resp.Body.Close())
		return resp.Header.Get("Peer"), receipt.pool
	}
	expectClosed := func(addr string) {
		t.Helper()
		select {
		case got := <-closed:
			require.Equal(t, addr, got)
		case <-ctx.Done():
			t.Fatalf("retired connection %s stayed open", addr)
		}
	}

	peer, pool := poll()
	retire := func(uploadCtx context.Context) *http.Response {
		t.Helper()
		upload := do(uploadCtx, http.MethodPost)
		require.Equal(t, peer, upload.Header.Get("Peer"))
		old := pool
		old.timedOut.Store(true)
		peer, pool = poll()
		require.NotEqual(t, upload.Header.Get("Peer"), peer)

		// A late timeout from that same peer must spare the healthy pool.
		old.timedOut.Store(true)
		reused, _ := poll()
		require.Equal(t, peer, reused)
		return upload
	}

	pending := retire(ctx)
	uploadCtx, cancelUpload := context.WithCancel(ctx)
	defer cancelUpload()
	canceled := retire(uploadCtx)
	require.NotEqual(t, pending.Header.Get("Peer"), peer)
	cancelUpload()
	expectClosed(canceled.Header.Get("Peer"))
	_ = canceled.Body.Close()

	close(finish)
	ack, err := io.ReadAll(pending.Body)
	require.NoError(t, err)
	require.Equal(t, "ack", string(ack))
	require.NoError(t, pending.Body.Close())
	expectClosed(pending.Header.Get("Peer"))
}

func TestRetiredPollPoolCancelsPendingDial(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                     string
		uploadExpiresBeforeRetry bool
	}{
		{"upload deadline before retry", true},
		{"upload deadline after retry", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				var uploadDial context.Context
				retryDialErr := errors.New("retry dial")
				transport := newRecoveringTransport(&http.Transport{
					DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
						if uploadDial != nil {
							return nil, retryDialErr
						}
						uploadDial = ctx
						<-ctx.Done()
						return nil, ctx.Err()
					},
				})
				old := transport.current
				defer old.transport.CloseIdleConnections() // Unblock the fake dial if the test fails.
				client := newResponseRetryTestClient(t)
				client.client.Transport = transport

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				uploadDone := make(chan error, 1)
				go func() {
					_, err := client.PostResponse(responseContext(ctx, "shard", ""), "request",
						types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{}))
					uploadDone <- err
				}()
				synctest.Wait()
				require.NotNil(t, uploadDial)
				if tc.uploadExpiresBeforeRetry {
					<-ctx.Done()
					synctest.Wait()
				}
				require.NoError(t, uploadDial.Err(), "the current pool can still reuse the dial")

				old.timedOut.Store(true)
				_, _, err := client.Poll(t.Context(), 1)
				require.ErrorIs(t, err, retryDialErr)
				synctest.Wait()
				if !tc.uploadExpiresBeforeRetry {
					require.NoError(t, uploadDial.Err(), "the upload is still waiting for the dial")
				}
				require.ErrorIs(t, <-uploadDone, context.DeadlineExceeded)
				synctest.Wait()
				require.ErrorIs(t, uploadDial.Err(), context.Canceled, "dial outlived the drained pool")
			})
		})
	}
}

func TestTunnelServiceClientLearnsProxyIdleCutoffForHTTPSPoll(t *testing.T) {
	t.Parallel()

	const (
		tunnelID          = "cli-tunnel"
		apiKey            = "test-api-key"
		requestedPollWait = 35 * time.Second
	)
	const learnedPollWait = 25 * time.Second
	requestedPollWaitMS := strconv.FormatInt(requestedPollWait.Milliseconds(), 10)
	learnedPollWaitMS := strconv.FormatInt(learnedPollWait.Milliseconds(), 10)

	material := newControlPlaneMTLSTestMaterial(t)
	longPollStarted := make(chan struct{})
	proxyDone := make(chan struct{})
	t.Cleanup(func() { close(proxyDone) })

	var (
		serverMu         sync.Mutex
		observedTimeouts []string
	)
	controlPlane := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tunnels/"+url.PathEscape(tunnelID)+"/poll" {
			http.NotFound(w, r)
			return
		}

		timeoutMS := r.URL.Query().Get("timeout_ms")
		serverMu.Lock()
		observedTimeouts = append(observedTimeouts, timeoutMS)
		serverMu.Unlock()

		// Model an intermediary that closes a silent CONNECT tunnel before a
		// long poll above its idle budget can return response headers. The next
		// poll should use the process-local timeout learned from that EOF.
		if timeoutMS == requestedPollWaitMS {
			select {
			case longPollStarted <- struct{}{}:
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
			return
		}

		if timeoutMS != learnedPollWaitMS {
			http.Error(w, "unexpected timeout", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	controlPlane.TLS = &tls.Config{
		Certificates: []tls.Certificate{material.serverCertificate},
		MinVersion:   tls.VersionTLS12,
	}
	controlPlane.StartTLS()
	t.Cleanup(controlPlane.Close)

	controlPlaneURL := mustParseURL(t, controlPlane.URL)
	var (
		proxyMu      sync.Mutex
		connectHosts []string
	)
	proxyServer := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "expected CONNECT", http.StatusMethodNotAllowed)
			return
		}

		proxyMu.Lock()
		connectHosts = append(connectHosts, r.Host)
		proxyMu.Unlock()

		upstreamConn, err := net.Dial("tcp", controlPlaneURL.Host)
		if err != nil {
			http.Error(w, "proxy dial failed", http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = upstreamConn.Close()
			http.Error(w, "proxy hijack unsupported", http.StatusBadGateway)
			return
		}
		clientConn, _, err := hijacker.Hijack()
		if err != nil {
			_ = upstreamConn.Close()
			return
		}
		if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
			_ = clientConn.Close()
			_ = upstreamConn.Close()
			return
		}

		var closeOnce sync.Once
		closeTunnel := func() {
			closeOnce.Do(func() {
				_ = clientConn.Close()
				_ = upstreamConn.Close()
			})
		}
		go func() {
			select {
			case <-longPollStarted:
			case <-proxyDone:
			}
			closeTunnel()
		}()
		go func() {
			_, _ = io.Copy(upstreamConn, clientConn)
			closeTunnel()
		}()
		go func() {
			_, _ = io.Copy(clientConn, upstreamConn)
			closeTunnel()
		}()
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:            controlPlaneURL,
		TunnelID:           types.TunnelID(tunnelID),
		APIKey:             apiKey,
		PollTimeout:        requestedPollWait,
		InitialPollTimeout: requestedPollWait,
		HTTPProxy:          mustParseURL(t, proxyServer.URL),
	}, &tlsconfig.Bundle{RootCAs: material.caPool}, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)
	require.Equal(t, requestedPollWait, client.pollTimeout)
	require.True(t, client.usesProxy)
	require.Equal(t, requestedPollWait+5*time.Second, client.client.Timeout)
	client.pollElapsedSince = func(time.Time) time.Duration { return 30 * time.Second }
	t.Cleanup(client.client.CloseIdleConnections)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, _, err = client.Poll(ctx, 1)
	require.Error(t, err)
	require.True(t, isProxyIdleDisconnectError(err), "first poll error should be an EOF-style proxy disconnect: %v", err)
	require.Equal(t, learnedPollWait, client.effectivePollTimeout())

	commands, _, err := client.Poll(ctx, 1)
	require.NoError(t, err)
	require.Nil(t, commands)

	serverMu.Lock()
	require.GreaterOrEqual(t, len(observedTimeouts), 2)
	require.Equal(t, requestedPollWaitMS, observedTimeouts[0])
	require.Equal(t, learnedPollWaitMS, observedTimeouts[len(observedTimeouts)-1])
	serverMu.Unlock()

	proxyMu.Lock()
	require.GreaterOrEqual(t, len(connectHosts), 2)
	for _, connectHost := range connectHosts {
		require.Equal(t, controlPlaneURL.Host, connectHost)
	}
	proxyMu.Unlock()
}

func newDiscardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newHTTPTestServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			t.Skipf("skipping test: unable to bind listener: %v", err)
		}
		t.Fatalf("failed to create listener: %v", err)
	}

	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return server
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse URL %q: %v", raw, err)
	}
	return parsed
}

func TestTunnelServiceClientPollWithExplicitCommandTypeJSONRPC(t *testing.T) {
	t.Parallel()

	const (
		tunnelID  = "cli-tunnel"
		apiKey    = "test-api-key"
		requestID = "cmd-jsonrpc-explicit"
		limit     = 3
	)

	const payload = `
{
  "commands": [
    {
      "command_type": "jsonrpc",
      "request_id": "cmd-jsonrpc-explicit",
      "shard_token": "shard-explicit",
      "jsonrpc": {
        "jsonrpc": "2.0",
        "id": 1,
        "method": "initialize"
      },
      "created_at": "2025-10-29T23:08:09Z",
      "headers": {"X-Test": ["true"]}
    }
  ]
}
`

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID(tunnelID),
		APIKey:      apiKey,
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	cmds, _, err := client.Poll(context.Background(), limit)
	if !assert.NoError(t, err, "Poll failed") {
		return
	}
	if !assert.Len(t, cmds, 1, "expected exactly one command") {
		return
	}
	assert.Equal(t, requestID, cmds[0].RequestID().String())
	assert.Equal(t, "shard-explicit", cmds[0].ShardToken())
}

func TestTunnelServiceClientPollSkipsUnknownCommandType(t *testing.T) {
	t.Parallel()

	const (
		tunnelID  = "cli-tunnel"
		apiKey    = "test-api-key"
		requestID = "cmd-known"
		limit     = 5
	)

	const payload = `
{
  "commands": [
    {
      "command_type": "totally_unknown",
      "request_id": "cmd-unknown",
      "shard_token": "shard-unknown",
      "jsonrpc": {"jsonrpc": "2.0", "id": 1, "method": "noop"},
      "created_at": "2025-10-29T23:08:09Z",
      "headers": {}
    },
    {
      "request_id": "cmd-known",
      "shard_token": "shard-known",
      "command_type": "jsonrpc",
      "jsonrpc": {"jsonrpc": "2.0", "id": 2, "method": "initialize"},
      "created_at": "2025-10-29T23:08:09Z",
      "headers": {}
    }
  ]
}
`

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID(tunnelID),
		APIKey:      apiKey,
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	cmds, _, err := client.Poll(context.Background(), limit)
	if !assert.NoError(t, err, "Poll failed") {
		return
	}
	if !assert.Len(t, cmds, 1, "expected only the known JSON-RPC command to be processed") {
		return
	}
	assert.Equal(t, requestID, cmds[0].RequestID().String())
	assert.Equal(t, "shard-known", cmds[0].ShardToken())
}

func TestTunnelServiceClientPollReturnsOauthDiscoveryCommand(t *testing.T) {
	t.Parallel()

	const (
		tunnelID  = "cli-tunnel"
		apiKey    = "test-api-key"
		requestID = "cmd-oauth"
		limit     = 1
	)

	const payload = `
{
  "commands": [
    {
      "command_type": "oauth_discovery",
      "request_id": "cmd-oauth",
      "shard_token": "shard-oauth",
      "created_at": "2025-10-29T23:08:09Z",
      "headers": {"X-Test": ["true"]}
    }
  ]
}
`

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID(tunnelID),
		APIKey:      apiKey,
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	cmds, _, err := client.Poll(context.Background(), limit)
	if !assert.NoError(t, err, "Poll failed") {
		return
	}
	if !assert.Len(t, cmds, 1, "expected exactly one command") {
		return
	}

	cmd := cmds[0]
	assert.Equal(t, requestID, cmd.RequestID().String())
	assert.Equal(t, "shard-oauth", cmd.ShardToken())

	type hasMessage interface{ Message() jsonrpc.Message }
	_, ok := cmd.(hasMessage)
	assert.False(t, ok, "oauth discovery command should not expose Message()")
}

func TestTunnelServiceClientPollReturnsSessionTerminationCommand(t *testing.T) {
	t.Parallel()

	const (
		tunnelID  = "cli-tunnel"
		apiKey    = "test-api-key"
		requestID = "cmd-terminate"
		limit     = 1
	)

	const payload = `
{
  "commands": [
    {
      "command_type": "session_termination",
      "request_id": "cmd-terminate",
      "shard_token": "shard-terminate",
      "created_at": "2025-10-29T23:08:09Z",
      "headers": {"Mcp-Session-Id": ["session-123"]}
    }
  ]
}
`

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID(tunnelID),
		APIKey:      apiKey,
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	if !assert.NoError(t, err, "NewTunnelServiceClient failed") {
		return
	}

	cmds, _, err := client.Poll(context.Background(), limit)
	if !assert.NoError(t, err, "Poll failed") {
		return
	}
	if !assert.Len(t, cmds, 1, "expected exactly one command") {
		return
	}

	cmd, ok := cmds[0].(controlplane.SessionTerminationCommand)
	require.True(t, ok, "expected session termination command")
	assert.Equal(t, requestID, cmd.RequestID().String())
	assert.Equal(t, "shard-terminate", cmd.ShardToken())
	sessionID, hasSessionID := cmd.SessionID()
	assert.True(t, hasSessionID)
	assert.Equal(t, "session-123", sessionID)
}

func TestNewTunnelServiceClientValidatesInputs(t *testing.T) {
	t.Parallel()

	baseURL := mustParseURL(t, "https://example.com")
	logger := newDiscardLogger()

	t.Run("NilConfig", func(t *testing.T) {
		t.Parallel()

		_, err := NewTunnelServiceClient(context.Background(), nil, nil, logger, &config.LoggingConfig{}, testMeterProvider)
		require.ErrorIs(t, err, errMissingConfig)
	})

	t.Run("MissingBaseURL", func(t *testing.T) {
		t.Parallel()

		_, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
			BaseURL:  nil,
			TunnelID: "tunnel",
			APIKey:   "key",
		}, nil, logger, &config.LoggingConfig{}, testMeterProvider)
		require.Error(t, err)
		require.Contains(t, err.Error(), "control-plane.base-url is required")
	})

	t.Run("MissingTunnelID", func(t *testing.T) {
		t.Parallel()

		_, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
			BaseURL: baseURL,
			APIKey:  "key",
		}, nil, logger, &config.LoggingConfig{}, testMeterProvider)
		require.Error(t, err)
		require.Contains(t, err.Error(), "control-plane.tunnel-id is required")
	})

	t.Run("MissingAPIKey", func(t *testing.T) {
		t.Parallel()

		_, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
			BaseURL:  baseURL,
			TunnelID: "tunnel",
		}, nil, logger, &config.LoggingConfig{}, testMeterProvider)
		require.Error(t, err)
		require.Contains(t, err.Error(), "control-plane.api-key is required")
	})

	t.Run("MalformedAPIKey", func(t *testing.T) {
		t.Parallel()

		const malformedKey = "bad key"
		_, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
			BaseURL:  baseURL,
			TunnelID: "tunnel",
			APIKey:   malformedKey,
		}, nil, logger, &config.LoggingConfig{}, testMeterProvider)
		require.Error(t, err)
		require.Contains(t, err.Error(), "control plane API key is malformed")
		require.NotContains(t, err.Error(), malformedKey)
	})

	t.Run("NilMeterProvider", func(t *testing.T) {
		t.Parallel()

		_, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
			BaseURL:  baseURL,
			TunnelID: "tunnel",
			APIKey:   "key",
		}, nil, logger, &config.LoggingConfig{}, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "meter provider is required")
	})

	t.Run("NilLogger", func(t *testing.T) {
		t.Parallel()

		_, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
			BaseURL:  baseURL,
			TunnelID: "tunnel",
			APIKey:   "key",
		}, nil, nil, &config.LoggingConfig{}, testMeterProvider)
		require.Error(t, err)
		require.Contains(t, err.Error(), "logger is required")
	})
}

func TestTunnelServiceClientPostResponseValidatesArgs(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("server should not be called")
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-required")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)

	_, err = client.PostResponse(ctx, "", &types.TunnelResponse{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "requestID is required")

	_, err = client.PostResponse(ctx, types.RequestID("req"), nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "response is required")

	resp := types.NewNotificationAck("", http.StatusOK, http.Header{})
	_, err = client.PostResponse(tunnelctx.ContextWithShardToken(context.Background(), "shard-required"), types.RequestID("req"), resp)
	require.Error(t, err)
	require.Contains(t, err.Error(), "channel is required")
}

func TestTunnelServiceClientPostResponseErrorsWithoutShardToken(t *testing.T) {
	t.Parallel()

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatalf("server should not be called")
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	resp := types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{})
	ctx := tunnelctx.ContextWithChannel(context.Background(), types.DefaultChannel)
	_, err = client.PostResponse(ctx, types.RequestID("req"), resp)
	require.Error(t, err)
	require.Contains(t, err.Error(), "shard token is required")
}

func TestTunnelServiceClientPostResponseReturnsTunnelServiceRequestIDFromHeader(t *testing.T) {
	t.Parallel()

	const wantTSRID = "tsrid-123"

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", wantTSRID)
		w.WriteHeader(http.StatusOK)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	ctx := tunnelctx.ContextWithShardToken(context.Background(), "shard-token")
	ctx = tunnelctx.ContextWithChannel(ctx, types.DefaultChannel)
	resp := types.NewNotificationAck(types.DefaultChannel, http.StatusOK, http.Header{})

	got, err := client.PostResponse(ctx, types.RequestID("req"), resp)
	require.NoError(t, err)
	require.Equal(t, types.TunnelServiceRequestID(wantTSRID), got)
}

func TestTunnelServiceClientPollReturnsTunnelServiceRequestIDFromHeader(t *testing.T) {
	t.Parallel()

	const wantTSRID = "tsrid-poll-1"

	server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-Id", wantTSRID)
		w.WriteHeader(http.StatusNoContent)
	}))

	client, err := NewTunnelServiceClient(context.Background(), &config.ControlPlaneConfig{
		BaseURL:     mustParseURL(t, server.URL),
		TunnelID:    types.TunnelID("cli-tunnel"),
		APIKey:      "test-api-key",
		PollTimeout: time.Second,
	}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
	require.NoError(t, err)

	cmds, gotTSRID, err := client.Poll(context.Background(), 1)
	require.NoError(t, err)
	require.Nil(t, cmds)
	require.Equal(t, types.TunnelServiceRequestID(wantTSRID), gotTSRID)
}

type controlPlaneMTLSTestMaterial struct {
	caPool            *x509.CertPool
	serverCertificate tls.Certificate
	clientCertificate *tlsconfig.ClientCertificate
}

func newControlPlaneMTLSTestMaterial(t *testing.T) controlPlaneMTLSTestMaterial {
	t.Helper()

	caCert, caKey, caPEM := generateControlPlaneTestCA(t)
	serverCert := generateControlPlaneSignedLeaf(t, caCert, caKey, "control-plane-server", []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	clientCert, clientCertPath, clientKeyPath := generateControlPlaneSignedClientCertificate(t, caCert, caKey)

	pool := x509.NewCertPool()
	if ok := pool.AppendCertsFromPEM(caPEM); !ok {
		t.Fatalf("failed to append CA cert to pool")
	}

	return controlPlaneMTLSTestMaterial{
		caPool:            pool,
		serverCertificate: serverCert,
		clientCertificate: &tlsconfig.ClientCertificate{
			CertPath:    clientCertPath,
			KeyPath:     clientKeyPath,
			Certificate: clientCert,
		},
	}
}

func generateControlPlaneTestCA(t *testing.T) (*x509.Certificate, *rsa.PrivateKey, []byte) {
	t.Helper()

	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(101),
		Subject:               pkix.Name{CommonName: "control-plane-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(2 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	if caPEM == nil {
		t.Fatalf("encode CA certificate PEM")
	}
	return caCert, caKey, caPEM
}

func generateControlPlaneSignedLeaf(t *testing.T, caCert *x509.Certificate, caKey *rsa.PrivateKey, commonName string, extKeyUsage []x509.ExtKeyUsage) tls.Certificate {
	t.Helper()

	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(102),
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(2 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  extKeyUsage,
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	if leafPEM == nil {
		t.Fatalf("encode leaf certificate PEM")
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(leafKey)})
	if keyPEM == nil {
		t.Fatalf("encode leaf key PEM")
	}
	pair, err := tls.X509KeyPair(leafPEM, keyPEM)
	if err != nil {
		t.Fatalf("load leaf key pair: %v", err)
	}
	return pair
}

func generateControlPlaneSignedClientCertificate(t *testing.T, caCert *x509.Certificate, caKey *rsa.PrivateKey) (tls.Certificate, string, string) {
	t.Helper()

	clientKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	clientTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(103),
		Subject:      pkix.Name{CommonName: "control-plane-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(2 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	clientDER, err := x509.CreateCertificate(rand.Reader, clientTemplate, caCert, &clientKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create client certificate: %v", err)
	}
	clientPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: clientDER})
	if clientPEM == nil {
		t.Fatalf("encode client certificate PEM")
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(clientKey)})
	if keyPEM == nil {
		t.Fatalf("encode client key PEM")
	}
	clientPair, err := tls.X509KeyPair(clientPEM, keyPEM)
	if err != nil {
		t.Fatalf("load client key pair: %v", err)
	}
	dir := t.TempDir()
	clientCertPath := filepath.Join(dir, "control-plane-client.crt")
	clientKeyPath := filepath.Join(dir, "control-plane-client.key")
	if err := os.WriteFile(clientCertPath, clientPEM, 0o600); err != nil {
		t.Fatalf("write client cert: %v", err)
	}
	if err := os.WriteFile(clientKeyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}
	return clientPair, clientCertPath, clientKeyPath
}

func TestControlPlaneRichHeaderPrivacySuppressesBothRawDirections(t *testing.T) {
	t.Parallel()
	const requestSecret = "synthetic-rich-request-secret"
	const responseSecret = "synthetic-rich-response-secret"
	for _, suppress := range []bool{false, true} {
		t.Run(strconv.FormatBool(suppress), func(t *testing.T) {
			t.Parallel()
			server := newHTTPTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				require.Contains(t, string(body), requestSecret)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"nested_result":"` + responseSecret + `"}`))
			}))
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			transport, err := buildControlPlaneHTTPTransport(&config.ControlPlaneConfig{
				BaseURL: mustParseURL(t, server.URL), TunnelID: types.TunnelID("cli-tunnel"), APIKey: "runtime-key",
				SuppressRawHTTPLogging: suppress,
			}, nil, logger, &config.LoggingConfig{HTTPRawUnsafe: true}, testMeterProvider)
			require.NoError(t, err)
			req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/tunnels/cli-tunnel/response", strings.NewReader(`{"headers":{"Authorization":"Bearer `+requestSecret+`"}}`))
			require.NoError(t, err)
			response, err := transport.RoundTrip(req)
			require.NoError(t, err)
			defer func() { require.NoError(t, response.Body.Close()) }()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Contains(t, string(body), responseSecret)
			for _, marker := range []string{requestSecret, responseSecret, "raw http request", "raw http response"} {
				if suppress {
					require.NotContains(t, logs.String(), marker)
				} else {
					require.Contains(t, logs.String(), marker, "legacy unsafe logging must remain unchanged")
				}
			}
		})
	}
}
