package mocktunnelservice

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wiretypes "github.com/openai/tunnel-client/pkg/controlplane/wiretypes"
	"github.com/openai/tunnel-client/pkg/types"
)

const (
	defaultAPIKey                    = "mock-api-key"
	defaultTunnelID                  = "mock-tunnel"
	defaultPollWaitLimit             = 30 * time.Millisecond
	sessionHeaderKey                 = "Mcp-Session-Id"
	initializationCommandRequestID   = "initialization::initialize"
	initializedNotificationRequestID = "initialization::notifications/initialized"
	initializationAcceptHeader       = "application/json, text/event-stream"
)

// Option configures a MockTunnelService instance.
type Option func(*MockTunnelService)

// WithAPIKey overrides the randomly generated API key used by the mock.
func WithAPIKey(key string) Option {
	return func(m *MockTunnelService) {
		m.apiKey = key
	}
}

// WithTunnelID overrides the tunnel identifier the mock expects in request paths.
func WithTunnelID(id string) Option {
	trimmed := strings.TrimSpace(id)
	return func(mock *MockTunnelService) {
		mock.tunnelID = trimmed
	}
}

// WithPollWaitLimit overrides the amount of time GET /poll should block
// before returning an empty command list.
func WithPollWaitLimit(limit time.Duration) Option {
	return func(mock *MockTunnelService) {
		mock.pollWaitLimit = limit
	}
}

// WithPollHandler installs test-only behavior after authentication and before
// queue access. Returning true means the handler wrote the complete response;
// false continues normal command delivery. The handler must be concurrency-safe.
func WithPollHandler(handler func(http.ResponseWriter, *http.Request) bool) Option {
	return func(mock *MockTunnelService) {
		mock.pollHandler = handler
	}
}

// WithSessionHeaderPropagation enables automatic propagation of MCP session headers between
// responses and subsequent commands.
func WithSessionHeaderPropagation() Option {
	return func(mock *MockTunnelService) {
		mock.autoSessionMutators = true
	}
}

// WithAllowPendingCommands skips strict pending command/response assertions on Close.
func WithAllowPendingCommands() Option {
	return func(mock *MockTunnelService) {
		mock.allowPending = true
	}
}

// WithUnixSocketPath makes the mock serve HTTP over the provided Unix-domain socket.
func WithUnixSocketPath(path string) Option {
	return func(mock *MockTunnelService) {
		mock.unixSocketPath = path
	}
}

// ExpectedResponse defines one expected POST /v1/tunnels/{tunnel_id}/response payload.
type ExpectedResponse struct {
	RequestID   string
	Headers     http.Header
	Assert      func(testing.TB, ReceivedResponse)
	PostProcess ResponsePostProcessor
}

// ReceivedResponse captures a single payload posted to the mock tunnel-service.
type ReceivedResponse struct {
	RequestID       string
	JSONResponse    json.RawMessage
	ResponseHeaders http.Header
	ResponseCode    int
	ResponseType    string
	ResponseTiming  *types.ResponseTiming
	MatchedCommand  bool
}

// IncomingHTTPRequest captures an HTTP request received by the mock tunnel service.
type IncomingHTTPRequest struct {
	Method   string
	Path     string
	RawQuery string
	Headers  http.Header
}

// CommandMutator can modify a command payload before it is delivered to the client.
type CommandMutator func(json.RawMessage, SharedStorage) json.RawMessage

// ResponsePostProcessor captures data from a received response into shared storage.
type ResponsePostProcessor func(ReceivedResponse, SharedStorage)

// SharedStorage exposes a concurrency-safe map that command and response processors can use.
type SharedStorage interface {
	Get(key string) (string, bool)
	Set(key, value string)
	Delete(key string)
}

// ResponseMatchFilter controls which received responses are returned when querying the mock.
type ResponseMatchFilter int

const (
	// ResponseMatchAll returns every received response regardless of whether it matched a command.
	ResponseMatchAll ResponseMatchFilter = iota
	// ResponseMatchUnexpected returns only responses that did not correspond to a delivered command.
	ResponseMatchUnexpected
	// ResponseMatchMatched returns only responses that matched an existing command.
	ResponseMatchMatched
)

func (f ResponseMatchFilter) includes(matched bool) bool {
	switch f {
	case ResponseMatchMatched:
		return matched
	case ResponseMatchUnexpected:
		return !matched
	case ResponseMatchAll:
		fallthrough
	default:
		return true
	}
}

type sharedStorage struct {
	mu   sync.RWMutex
	data map[string]string
}

func newSharedStorage() *sharedStorage {
	return &sharedStorage{
		data: make(map[string]string),
	}
}

func (s *sharedStorage) Get(key string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	val, ok := s.data[key]
	return val, ok
}

func (s *sharedStorage) Set(key string, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
}

func (s *sharedStorage) Delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
}

func (s *sharedStorage) Snapshot() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string, len(s.data))
	maps.Copy(out, s.data)
	return out
}

type polledCommandEnvelope struct {
	Commands []json.RawMessage `json:"commands"`
}

// CommandResponse ties a polled command to the response the mock expects.
type CommandResponse struct {
	Command           json.RawMessage
	CommandMutator    CommandMutator
	DeliverAfter      <-chan struct{}
	ExpectedResponses []ExpectedResponse
	// NoResponseExpected marks the command complete as soon as it is delivered.
	// Use it for paths where the client intentionally does not POST a response,
	// such as a dispatcher connection TTL expiring while a request is in flight.
	NoResponseExpected bool
}

type scriptedCommand struct {
	command            json.RawMessage
	expected           []ExpectedResponse
	responseIndex      int
	mutator            CommandMutator
	deliverAfter       <-chan struct{}
	noResponseExpected bool
	delivered          bool
	completed          bool
}

func (s *scriptedCommand) remainingResponses() int {
	if s.completed {
		return 0
	}
	if s.responseIndex >= len(s.expected) {
		return 0
	}
	return len(s.expected) - s.responseIndex
}

// MockTunnelService simulates the subset of tunnel-service endpoints the control-plane client calls.
type MockTunnelService struct {
	apiKey   string
	tunnelID string

	mu                  sync.Mutex
	script              []*scriptedCommand
	received            []ReceivedResponse
	httpSeen            []IncomingHTTPRequest
	activePolls         map[uint64]IncomingHTTPRequest
	nextActivePollID    uint64
	delivered           []json.RawMessage
	stateCh             chan struct{}
	pollWaitLimit       time.Duration
	server              *httptest.Server
	baseURL             *url.URL
	unixSocketPath      string
	closeOnce           sync.Once
	storage             *sharedStorage
	autoSessionMutators bool
	allowPending        bool
	tunnelMetadata      string
	pollStatus          int
	pollFailures        int
	pollHandler         func(http.ResponseWriter, *http.Request) bool

	tb atomic.Value // testing.TB
}

// NewMockTunnelService constructs a mock with optional configuration overrides.
func NewMockTunnelService(opts ...Option) *MockTunnelService {
	mock := &MockTunnelService{
		apiKey:        defaultAPIKey,
		tunnelID:      defaultTunnelID,
		stateCh:       make(chan struct{}),
		pollWaitLimit: defaultPollWaitLimit,
		storage:       newSharedStorage(),
		activePolls:   make(map[uint64]IncomingHTTPRequest),
	}
	for _, opt := range opts {
		opt(mock)
	}
	return mock
}

// WithCommandResponses appends scripted command/response pairs to the queue using the Option pattern.
func WithCommandResponses(commands ...CommandResponse) Option {
	return func(mock *MockTunnelService) {
		mock.appendCommandResponses(commands...)
	}
}

// WithInitializationPhaseCommands pre-populates the mock with the standard MCP
// initialization handshake commands (initialize + notifications/initialized)
// and asserts the responses comply with the protocol. The MCP session id
// captured in the initialize response is persisted into shared storage so it
// can be propagated to subsequent commands via WithSessionHeaderPropagation.
func WithInitializationPhaseCommands() Option {
	return func(mock *MockTunnelService) {
		if mock == nil {
			return
		}
		commands := mock.initializationPhaseCommandResponses(true)
		if len(commands) == 0 {
			return
		}
		count := len(commands)
		mock.appendCommandResponses(commands...)
		mock.mu.Lock()
		defer mock.mu.Unlock()
		total := len(mock.script)
		if total < count {
			return
		}
		start := total - count
		reordered := make([]*scriptedCommand, 0, total)
		reordered = append(reordered, mock.script[start:]...)
		reordered = append(reordered, mock.script[:start]...)
		mock.script = reordered
	}
}

// WithInitializationPhaseCommandsWithoutSessionHeaders pre-populates the mock with the standard MCP
// initialization handshake commands (initialize + notifications/initialized) but skips asserting
// session header propagation in the initialize response.
func WithInitializationPhaseCommandsWithoutSessionHeaders() Option {
	return func(mock *MockTunnelService) {
		if mock == nil {
			return
		}
		commands := mock.initializationPhaseCommandResponses(false)
		if len(commands) == 0 {
			return
		}
		count := len(commands)
		mock.appendCommandResponses(commands...)
		mock.mu.Lock()
		defer mock.mu.Unlock()
		total := len(mock.script)
		if total < count {
			return
		}
		start := total - count
		reordered := make([]*scriptedCommand, 0, total)
		reordered = append(reordered, mock.script[start:]...)
		reordered = append(reordered, mock.script[:start]...)
		mock.script = reordered
	}
}

func (m *MockTunnelService) appendCommandResponses(commands ...CommandResponse) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, entry := range commands {
		cmd := cloneJSON(entry.Command)
		if cmd == nil {
			m.failf("command payload must be non-nil")
		}
		expectedResponses := entry.ExpectedResponses
		if entry.NoResponseExpected && len(expectedResponses) != 0 {
			m.failf("no-response command must not include expected responses")
		}
		if !entry.NoResponseExpected && len(expectedResponses) == 0 {
			m.failf("expected responses must be non-empty")
		}
		mutator := entry.CommandMutator
		if m.autoSessionMutators {
			if mutator == nil {
				mutator = m.defaultSessionCommandMutator()
			}
		}
		normalizedExpected := make([]ExpectedResponse, len(expectedResponses))
		for i, resp := range expectedResponses {
			expected := resp
			if m.autoSessionMutators && expected.PostProcess == nil {
				expected.PostProcess = m.defaultSessionPostProcessor()
			}
			if expected.Headers != nil {
				expected.Headers = cloneHeader(expected.Headers)
			}
			normalizedExpected[i] = expected
		}
		slot := &scriptedCommand{
			command:            cmd,
			expected:           normalizedExpected,
			mutator:            mutator,
			deliverAfter:       entry.DeliverAfter,
			noResponseExpected: entry.NoResponseExpected,
		}
		m.script = append(m.script, slot)
	}
	m.signalStateChangeLocked()
}

// NewCommand builds a raw tunnel command payload with the supplied JSON-RPC request and headers.
func NewCommand(requestID string, jsonrpc json.RawMessage, headers http.Header) json.RawMessage {
	command := map[string]any{
		"command_type": "jsonrpc",
		"request_id":   requestID,
		"jsonrpc":      jsonrpc,
		"created_at":   time.Now().UTC().Format(time.RFC3339),
		"shard_token":  requestID,
	}
	if hdrs := cloneHeader(headers); hdrs != nil {
		command["headers"] = hdrs
	}
	data, _ := json.Marshal(command)
	return json.RawMessage(data)
}

// NewOAuthDiscoveryCommand builds a raw tunnel command payload for OAuth discovery.
func NewOAuthDiscoveryCommand(requestID string, headers http.Header) json.RawMessage {
	command := map[string]any{
		"command_type": "oauth_discovery",
		"request_id":   requestID,
		"created_at":   time.Now().UTC().Format(time.RFC3339),
		"shard_token":  requestID,
	}
	if hdrs := cloneHeader(headers); hdrs != nil {
		command["headers"] = hdrs
	}
	data, _ := json.Marshal(command)
	return json.RawMessage(data)
}

// NewSessionTerminationCommand builds a raw tunnel command payload for explicit MCP session close.
func NewSessionTerminationCommand(requestID string, headers http.Header) json.RawMessage {
	command := map[string]any{
		"command_type": "session_termination",
		"request_id":   requestID,
		"created_at":   time.Now().UTC().Format(time.RFC3339),
		"shard_token":  requestID,
	}
	if hdrs := cloneHeader(headers); hdrs != nil {
		command["headers"] = hdrs
	}
	data, _ := json.Marshal(command)
	return json.RawMessage(data)
}

// Start launches the underlying httptest.Server and registers cleanup with t.
func (m *MockTunnelService) Start(t testing.TB) {
	t.Helper()
	m.mu.Lock()
	if m.server != nil {
		m.mu.Unlock()
		t.Fatalf("mock tunnel-service already started")
		return
	}
	handler := http.NewServeMux()
	handler.HandleFunc("/v1/tunnels/", m.handleTunnel)
	network := "tcp4"
	address := "127.0.0.1:0"
	if m.unixSocketPath != "" {
		network = "unix"
		address = m.unixSocketPath
	}
	listener, err := net.Listen(network, address)
	if err != nil {
		m.mu.Unlock()
		t.Skipf("mock tunnel-service listener unavailable: %v", err)
		return
	}
	server := &httptest.Server{
		Listener: listener,
		Config:   &http.Server{Handler: handler},
	}
	server.Start()
	baseURL := server.URL
	if m.unixSocketPath != "" {
		baseURL = "http://localhost"
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		m.mu.Unlock()
		server.Close()
		t.Fatalf("parse mock server URL: %v", err)
		return
	}
	m.server = server
	m.baseURL = parsed
	m.mu.Unlock()
	m.tb.Store(t)
	t.Cleanup(m.Close)
}

// Close stops the server and asserts all commands and expected responses were consumed.
func (m *MockTunnelService) Close() {
	m.closeOnce.Do(func() {
		var (
			server       *httptest.Server
			socketPath   string
			remainingCmd int
			remainingExp int
		)
		m.mu.Lock()
		server = m.server
		socketPath = m.unixSocketPath
		m.server = nil
		if server != nil {
			m.baseURL = nil
		}
		for _, slot := range m.script {
			if !slot.delivered {
				remainingCmd++
			}
			if !slot.completed {
				remainingExp += slot.remainingResponses()
			}
		}
		m.script = nil
		m.mu.Unlock()
		if server != nil {
			server.Close()
		}
		if socketPath != "" {
			_ = os.Remove(socketPath)
		}
		if remainingCmd != 0 && !m.allowPending {
			m.failf("mock tunnel-service stopped with %d pending command(s)", remainingCmd)
		}
		if remainingExp != 0 && !m.allowPending {
			m.failf("mock tunnel-service stopped after missing %d expected response(s)", remainingExp)
		}
	})
}

// AllowPending enables skipping pending command assertions on shutdown.
func (m *MockTunnelService) AllowPending() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.allowPending = true
}

// SetPollStatus makes subsequent poll requests fail with status until reset to
// zero. Tests use this to inject a deterministic, recoverable control-plane
// outage without racing server restart or listener replacement.
func (m *MockTunnelService) SetPollStatus(status int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pollStatus = status
	m.signalStateChangeLocked()
}

// SetTunnelMetadata serves the given JSON for the startup tunnel metadata GET.
func (m *MockTunnelService) SetTunnelMetadata(body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tunnelMetadata = body
}

// PollFailures returns the number of poll requests served with an injected
// failure status.
func (m *MockTunnelService) PollFailures() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pollFailures
}

// WaitForPollFailures blocks until at least n poll requests have been served
// with an injected failure status, or until ctx expires.
func (m *MockTunnelService) WaitForPollFailures(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	for {
		m.mu.Lock()
		count := m.pollFailures
		state := m.stateCh
		m.mu.Unlock()
		if count >= n {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state:
		}
	}
}

// BaseURL returns the base URL the client should target.
func (m *MockTunnelService) BaseURL() *url.URL {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.baseURL == nil {
		return nil
	}
	copyURL := *m.baseURL
	return &copyURL
}

// APIKey exposes the API key the client should send in Authorization headers.
func (m *MockTunnelService) APIKey() string {
	return m.apiKey
}

// WaitForResponses blocks until at least n responses have been observed or ctx expires.
func (m *MockTunnelService) WaitForResponses(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	for {
		m.mu.Lock()
		count := len(m.received)
		state := m.stateCh
		m.mu.Unlock()
		if count >= n {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state:
		}
	}
}

// WaitForHTTPRequests blocks until at least n recorded HTTP requests satisfy predicate.
func (m *MockTunnelService) WaitForHTTPRequests(
	ctx context.Context,
	n int,
	predicate func(IncomingHTTPRequest) bool,
) error {
	if n <= 0 {
		return nil
	}
	for {
		m.mu.Lock()
		count := 0
		for _, req := range m.httpSeen {
			if predicate == nil || predicate(req) {
				count++
			}
		}
		state := m.stateCh
		m.mu.Unlock()
		if count >= n {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state:
		}
	}
}

// WaitForActivePollRequests blocks until at least one in-flight GET /poll
// handler matches predicate, or until ctx expires.
func (m *MockTunnelService) WaitForActivePollRequests(
	ctx context.Context,
	predicate func(IncomingHTTPRequest) bool,
) error {
	for {
		m.mu.Lock()
		active := m.activePollRequestCountLocked(predicate)
		state := m.stateCh
		m.mu.Unlock()
		if active > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state:
		}
	}
}

// WaitForNoActivePollRequests blocks until no in-flight GET /poll handlers
// match predicate, or until ctx expires. Callers should first stop the
// corresponding client poller so the zero-active state cannot immediately
// become stale.
func (m *MockTunnelService) WaitForNoActivePollRequests(
	ctx context.Context,
	predicate func(IncomingHTTPRequest) bool,
) error {
	for {
		m.mu.Lock()
		active := m.activePollRequestCountLocked(predicate)
		state := m.stateCh
		m.mu.Unlock()
		if active == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state:
		}
	}
}

func (m *MockTunnelService) activePollRequestCountLocked(predicate func(IncomingHTTPRequest) bool) int {
	active := 0
	for _, req := range m.activePolls {
		if predicate == nil || predicate(req) {
			active++
		}
	}
	return active
}

// WaitUntilIdle blocks until every scripted command has been delivered and all
// expected responses have been observed, or until ctx expires.
func (m *MockTunnelService) WaitUntilIdle(ctx context.Context) error {
	for {
		m.mu.Lock()
		pendingCmd, pendingResp := m.pendingWorkLocked()
		state := m.stateCh
		m.mu.Unlock()
		if pendingCmd == 0 && pendingResp == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state:
		}
	}
}

func (m *MockTunnelService) pendingWorkLocked() (int, int) {
	var pendingCmd, pendingResp int
	for _, slot := range m.script {
		if !slot.delivered {
			pendingCmd++
			continue
		}
		if !slot.completed {
			pendingResp += slot.remainingResponses()
		}
	}
	return pendingCmd, pendingResp
}

// ReceivedResponses returns a snapshot of all captured responses.
func (m *MockTunnelService) ReceivedResponses(filter ResponseMatchFilter) []ReceivedResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ReceivedResponse, 0, len(m.received))
	for _, resp := range m.received {
		if !filter.includes(resp.MatchedCommand) {
			continue
		}
		out = append(out, ReceivedResponse{
			RequestID:       resp.RequestID,
			JSONResponse:    cloneJSON(resp.JSONResponse),
			ResponseHeaders: cloneHeader(resp.ResponseHeaders),
			ResponseCode:    resp.ResponseCode,
			ResponseType:    resp.ResponseType,
			ResponseTiming:  cloneResponseTiming(resp.ResponseTiming),
			MatchedCommand:  resp.MatchedCommand,
		})
	}
	return out
}

// ReceivedHTTPRequests returns all HTTP requests observed by the mock tunnel service.
func (m *MockTunnelService) ReceivedHTTPRequests() []IncomingHTTPRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]IncomingHTTPRequest, len(m.httpSeen))
	for i, req := range m.httpSeen {
		out[i] = IncomingHTTPRequest{
			Method:   req.Method,
			Path:     req.Path,
			RawQuery: req.RawQuery,
			Headers:  cloneHeader(req.Headers),
		}
	}
	return out
}

func (m *MockTunnelService) recordHTTPRequest(req *http.Request) {
	if m == nil || req == nil {
		return
	}
	record := incomingHTTPRequest(req)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.httpSeen = append(m.httpSeen, record)
	m.signalStateChangeLocked()
}

func (m *MockTunnelService) beginActivePoll(req *http.Request) func() {
	if m == nil || req == nil {
		return func() {}
	}
	record := incomingHTTPRequest(req)
	m.mu.Lock()
	pollID := m.nextActivePollID
	m.nextActivePollID++
	m.activePolls[pollID] = record
	m.signalStateChangeLocked()
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.activePolls, pollID)
		m.signalStateChangeLocked()
		m.mu.Unlock()
	}
}

func incomingHTTPRequest(req *http.Request) IncomingHTTPRequest {
	if req == nil {
		return IncomingHTTPRequest{}
	}
	path := ""
	rawQuery := ""
	if req.URL != nil {
		path = req.URL.Path
		rawQuery = req.URL.RawQuery
	}
	return IncomingHTTPRequest{
		Method:   req.Method,
		Path:     path,
		RawQuery: rawQuery,
		Headers:  req.Header.Clone(),
	}
}

// DeliveredCommands returns a snapshot of all commands that have been issued to clients.
func (m *MockTunnelService) DeliveredCommands() []json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]json.RawMessage, len(m.delivered))
	for i, cmd := range m.delivered {
		out[i] = cloneJSON(cmd)
	}
	return out
}

// PendingScriptDebugInfo returns the outstanding script commands that have not
// yet been delivered as well as those waiting on a response.
func (m *MockTunnelService) PendingScriptDebugInfo() (pendingCommands []json.RawMessage, awaitingResponses []json.RawMessage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, slot := range m.script {
		if !slot.delivered {
			pendingCommands = append(pendingCommands, cloneJSON(slot.command))
			continue
		}
		if !slot.completed {
			awaitingResponses = append(awaitingResponses, cloneJSON(slot.command))
		}
	}
	return pendingCommands, awaitingResponses
}

// SharedStorageSnapshot returns a copy of the shared storage contents.
func (m *MockTunnelService) SharedStorageSnapshot() map[string]string {
	if m.storage == nil {
		return map[string]string{}
	}
	return m.storage.Snapshot()
}

func (m *MockTunnelService) handleTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/poll") {
		finishPoll := m.beginActivePoll(r)
		defer finishPoll()
	}
	m.recordHTTPRequest(r)
	switch {
	case strings.HasSuffix(r.URL.Path, "/poll"):
		m.handlePoll(w, r)
	case strings.HasSuffix(r.URL.Path, "/response"):
		m.handleResponse(w, r)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/tunnels/"+m.tunnelID:
		m.mu.Lock()
		body := m.tunnelMetadata
		m.mu.Unlock()
		if body == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, body)
	default:
		http.NotFound(w, r)
	}
}

func (m *MockTunnelService) handlePoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m.assertAuthHeaders(r)
	if got := m.extractTunnelID(r.URL.Path, "/poll"); got != m.tunnelID {
		m.failf("unexpected tunnel_id %q in poll path", got)
	}
	if m.pollHandler != nil && m.pollHandler(w, r) {
		return
	}
	m.mu.Lock()
	pollStatus := m.pollStatus
	if pollStatus != 0 {
		m.pollFailures++
		m.signalStateChangeLocked()
	}
	m.mu.Unlock()
	if pollStatus != 0 {
		http.Error(w, http.StatusText(pollStatus), pollStatus)
		return
	}
	waitLimit := m.pollWaitLimit
	if waitLimit <= 0 {
		waitLimit = defaultPollWaitLimit
	}
	timer := time.NewTimer(waitLimit)
	defer timer.Stop()
	for {
		m.mu.Lock()
		cmd, blockedOn, ok := m.nextCommandLocked()
		var state <-chan struct{}
		if !ok {
			state = blockedOn
			if state == nil {
				state = m.stateCh
			}
		}
		m.mu.Unlock()
		if ok {
			m.writeCommandEnvelope(w, []json.RawMessage{cmd})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
			m.writeCommandEnvelope(w, nil)
			return
		case <-state:
		}
	}
}

func (m *MockTunnelService) handleResponse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m.assertAuthHeaders(r)
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		m.failf("unexpected Content-Type %q in response", ct)
	}
	if got := m.extractTunnelID(r.URL.Path, "/response"); got != m.tunnelID {
		m.failf("unexpected tunnel_id %q in response path", got)
	}

	var payload wiretypes.TunnelResponsePayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		m.failf("decode response payload: %v", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	slot := m.nextResponseSlotLocked()
	matched := slot != nil
	var expected ExpectedResponse
	if matched {
		expected = slot.expected[slot.responseIndex]
	}
	record := ReceivedResponse{
		RequestID:       payload.RequestID,
		JSONResponse:    cloneJSON(payload.JSONResponse),
		ResponseHeaders: cloneHeader(payload.ResponseHeaders),
		ResponseCode:    payload.ResponseCode,
		ResponseType:    string(payload.ResponseType),
		ResponseTiming:  cloneResponseTiming(payload.ResponseTiming),
		MatchedCommand:  matched,
	}
	m.received = append(m.received, record)
	if matched {
		if expected.RequestID != "" && expected.RequestID != payload.RequestID {
			m.failf("response out of order: got %q want %q", payload.RequestID, expected.RequestID)
		}
		if expected.Headers != nil && !headersEqual(expected.Headers, payload.ResponseHeaders) {
			m.failf("unexpected resp_headers for %q: got=%v want=%v", payload.RequestID, payload.ResponseHeaders, expected.Headers)
		}
		if expected.Assert != nil {
			if tb, ok := m.tb.Load().(testing.TB); ok && tb != nil {
				tb.Helper()
				expected.Assert(tb, record)
			} else {
				expected.Assert(nil, record)
			}
		}
		if expected.PostProcess != nil {
			expected.PostProcess(record, m.storage)
		}
		slot.responseIndex++
		if slot.responseIndex >= len(slot.expected) {
			slot.completed = true
		}
	}
	m.signalStateChangeLocked()

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (m *MockTunnelService) nextCommandLocked() (json.RawMessage, <-chan struct{}, bool) {
	for i, slot := range m.script {
		if slot.completed {
			continue
		}
		if slot.delivered {
			// waiting for response; no further commands until completed
			return nil, nil, false
		}
		if i == 0 || m.script[i-1].completed {
			if !channelClosed(slot.deliverAfter) {
				return nil, slot.deliverAfter, false
			}
			slot.delivered = true
			if slot.noResponseExpected {
				slot.completed = true
			}
			payload := slot.command
			if slot.mutator != nil {
				mutated := slot.mutator(cloneJSON(payload), m.storage)
				if mutated == nil {
					m.failf("command mutator returned nil for scripted command %d", i)
				}
				payload = mutated
			}
			cmd := cloneJSON(payload)
			m.delivered = append(m.delivered, cloneJSON(cmd))
			m.signalStateChangeLocked()
			return cmd, nil, true
		}
		return nil, nil, false
	}
	return nil, nil, false
}

func (m *MockTunnelService) nextResponseSlotLocked() *scriptedCommand {
	for _, slot := range m.script {
		if slot.completed {
			continue
		}
		if slot.remainingResponses() == 0 {
			slot.completed = true
			continue
		}
		if !slot.delivered {
			return nil
		}
		return slot
	}
	return nil
}

func (m *MockTunnelService) signalStateChangeLocked() {
	if m.stateCh == nil {
		m.stateCh = make(chan struct{})
		return
	}
	close(m.stateCh)
	m.stateCh = make(chan struct{})
}

func channelClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (m *MockTunnelService) writeCommandEnvelope(w http.ResponseWriter, commands []json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	if commands == nil {
		commands = []json.RawMessage{}
	}
	if err := json.NewEncoder(w).Encode(polledCommandEnvelope{Commands: commands}); err != nil {
		m.failf("encode poll response: %v", err)
	}
}

func (m *MockTunnelService) initializationPhaseCommandResponses(requireSessionHeader bool) []CommandResponse {
	sessionCapture := m.defaultSessionPostProcessor()
	assertion := assertInitializationResponse
	if !requireSessionHeader {
		assertion = assertInitializationResponseWithoutSessionHeader
	}
	initialize := CommandResponse{
		Command: NewCommand(
			initializationCommandRequestID,
			initializationRequestPayload(),
			initializationRequestHeaders(),
		),
		ExpectedResponses: []ExpectedResponse{{
			RequestID:   initializationCommandRequestID,
			Assert:      assertion,
			PostProcess: func(resp ReceivedResponse, storage SharedStorage) { sessionCapture(resp, storage) },
		}},
	}
	notification := CommandResponse{
		Command: NewCommand(
			initializedNotificationRequestID,
			initializedNotificationPayload(),
			initializedNotificationHeaders(),
		),
		ExpectedResponses: []ExpectedResponse{{
			RequestID: initializedNotificationRequestID,
			Assert:    assertInitializedNotificationResponse,
		}},
	}
	return []CommandResponse{initialize, notification}
}

func initializationRequestHeaders() http.Header {
	return http.Header{
		"Accept":       []string{initializationAcceptHeader},
		"Content-Type": []string{"application/json"},
	}
}

func initializedNotificationHeaders() http.Header {
	return http.Header{
		"Accept":       []string{"application/json"},
		"Content-Type": []string{"application/json"},
	}
}

func initializationRequestPayload() json.RawMessage {
	return mustMarshalJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      "initialize-0",
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities": map[string]any{
				"sampling":    map[string]any{},
				"elicitation": map[string]any{},
				"roots": map[string]any{
					"listChanged": true,
				},
			},
			"clientInfo": map[string]any{
				"name":    "mocktunnelservice",
				"version": "0.0.1",
			},
		},
	})
}

func initializedNotificationPayload() json.RawMessage {
	return mustMarshalJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
		"params":  map[string]any{},
	})
}

func assertInitializationResponse(tb testing.TB, resp ReceivedResponse) {
	if tb != nil {
		tb.Helper()
	}
	if resp.ResponseType != string(wiretypes.ResponsePayloadJSONRPC) {
		failAssertion(tb, "initialize response must be JSON-RPC, got %q", resp.ResponseType)
	}
	if resp.ResponseCode < 200 || resp.ResponseCode >= 300 {
		failAssertion(tb, "initialize response returned status %d", resp.ResponseCode)
	}
	if len(resp.JSONResponse) == 0 {
		failAssertion(tb, "initialize response missing resp_json payload")
	}
	if resp.ResponseHeaders.Get(sessionHeaderKey) == "" {
		failAssertion(tb, "initialize response missing %s header", sessionHeaderKey)
	}
	var envelope struct {
		JSONRPC string `json:"jsonrpc"`
		Result  struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(resp.JSONResponse, &envelope); err != nil {
		failAssertion(tb, "initialize response invalid JSON-RPC: %v", err)
		return
	}
	if envelope.JSONRPC != "2.0" {
		failAssertion(tb, "initialize response jsonrpc was %q", envelope.JSONRPC)
	}
	if len(envelope.Error) != 0 {
		failAssertion(tb, "initialize response contained error payload: %s", string(envelope.Error))
	}
	if envelope.Result.ProtocolVersion == "" {
		failAssertion(tb, "initialize result missing protocolVersion")
	}
	if envelope.Result.ServerInfo.Name == "" || envelope.Result.ServerInfo.Version == "" {
		failAssertion(tb, "initialize result missing serverInfo fields: %+v", envelope.Result.ServerInfo)
	}
}

func assertInitializationResponseWithoutSessionHeader(tb testing.TB, resp ReceivedResponse) {
	if tb != nil {
		tb.Helper()
	}
	if resp.ResponseType != string(wiretypes.ResponsePayloadJSONRPC) {
		failAssertion(tb, "initialize response must be JSON-RPC, got %q", resp.ResponseType)
	}
	if resp.ResponseCode < 200 || resp.ResponseCode >= 300 {
		failAssertion(tb, "initialize response returned status %d", resp.ResponseCode)
	}
	if len(resp.JSONResponse) == 0 {
		failAssertion(tb, "initialize response missing resp_json payload")
	}
	var envelope struct {
		JSONRPC string `json:"jsonrpc"`
		Result  struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(resp.JSONResponse, &envelope); err != nil {
		failAssertion(tb, "initialize response invalid JSON-RPC: %v", err)
		return
	}
	if envelope.JSONRPC != "2.0" {
		failAssertion(tb, "initialize response jsonrpc was %q", envelope.JSONRPC)
	}
	if len(envelope.Error) != 0 {
		failAssertion(tb, "initialize response contained error payload: %s", string(envelope.Error))
	}
	if envelope.Result.ProtocolVersion == "" {
		failAssertion(tb, "initialize result missing protocolVersion")
	}
	if envelope.Result.ServerInfo.Name == "" || envelope.Result.ServerInfo.Version == "" {
		failAssertion(tb, "initialize result missing serverInfo fields: %+v", envelope.Result.ServerInfo)
	}
}

func assertInitializedNotificationResponse(tb testing.TB, resp ReceivedResponse) {
	if tb != nil {
		tb.Helper()
	}
	if resp.ResponseType != string(wiretypes.ResponsePayloadNotifyAck) {
		failAssertion(tb, "notifications/initialized must use notify_ack, got %q", resp.ResponseType)
	}
	if resp.ResponseCode < 200 || resp.ResponseCode >= 300 {
		failAssertion(tb, "notifications/initialized ack returned status %d", resp.ResponseCode)
	}
	if len(resp.JSONResponse) != 0 {
		failAssertion(tb, "notifications/initialized ack should not include resp_json payload")
	}
}

func (m *MockTunnelService) defaultSessionCommandMutator() CommandMutator {
	return func(payload json.RawMessage, storage SharedStorage) json.RawMessage {
		if storage == nil {
			return payload
		}
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(payload, &envelope); err != nil {
			m.failf("session mutator decode command payload: %v", err)
		}
		headers := http.Header{}
		if rawHeaders, ok := envelope["headers"]; ok && len(rawHeaders) > 0 {
			if err := json.Unmarshal(rawHeaders, &headers); err != nil {
				m.failf("session mutator decode command headers: %v", err)
			}
		}
		if value, ok := storage.Get(sessionHeaderKey); ok && value != "" {
			headers.Set(sessionHeaderKey, value)
		}
		rawHeaders, err := json.Marshal(headers)
		if err != nil {
			m.failf("session mutator encode command headers: %v", err)
		}
		envelope["headers"] = rawHeaders
		mutated, err := json.Marshal(envelope)
		if err != nil {
			m.failf("session mutator encode command payload: %v", err)
		}
		return json.RawMessage(mutated)
	}
}

func (m *MockTunnelService) defaultSessionPostProcessor() ResponsePostProcessor {
	return func(resp ReceivedResponse, storage SharedStorage) {
		if storage == nil {
			return
		}
		if value := resp.ResponseHeaders.Get(sessionHeaderKey); value != "" {
			storage.Set(sessionHeaderKey, value)
		}
	}
}

func (m *MockTunnelService) assertAuthHeaders(r *http.Request) {
	auth := r.Header.Get("Authorization")
	expected := "Bearer " + m.apiKey
	if auth != expected {
		m.failf("unexpected Authorization header %q", auth)
	}
	if accept := r.Header.Get("Accept"); accept != "application/json" {
		m.failf("unexpected Accept header %q", accept)
	}
}

func (m *MockTunnelService) extractTunnelID(path, suffix string) string {
	const prefix = "/v1/tunnels/"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		m.failf("unexpected path %q", path)
	}
	rest := strings.TrimPrefix(path, prefix)
	rest = strings.TrimSuffix(rest, suffix)
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		m.failf("missing tunnel_id in path %q", path)
	}
	return rest
}

func (m *MockTunnelService) failf(format string, args ...any) {
	if tb, ok := m.tb.Load().(testing.TB); ok && tb != nil {
		tb.Helper()
		tb.Fatalf(format, args...)
		return
	}
	panic(fmt.Sprintf(format, args...))
}

func cloneResponseTiming(timing *types.ResponseTiming) *types.ResponseTiming {
	if timing == nil {
		return nil
	}
	copied := *timing
	return &copied
}

func cloneJSON(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return json.RawMessage(out)
}

func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	out := make(http.Header, len(h))
	for k, values := range h {
		copyVals := make([]string, len(values))
		copy(copyVals, values)
		out[k] = copyVals
	}
	return out
}

func headersEqual(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for key, values := range a {
		other, ok := b[key]
		if !ok || len(values) != len(other) {
			return false
		}
		for i := range values {
			if values[i] != other[i] {
				return false
			}
		}
	}
	return true
}

func failAssertion(tb testing.TB, format string, args ...any) {
	if tb != nil {
		tb.Fatalf(format, args...)
		return
	}
	panic(fmt.Sprintf(format, args...))
}

func mustMarshalJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("mock tunnel-service marshal JSON: %v", err))
	}
	return json.RawMessage(data)
}
