package internal

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openai/tunnel-client/pkg/clientcapabilities"
	"github.com/openai/tunnel-client/pkg/clientinstance"
	"github.com/openai/tunnel-client/pkg/controlplane/wiretypes"
	"github.com/openai/tunnel-client/pkg/mcpserverinfo"
	tctransport "github.com/openai/tunnel-client/pkg/transport"
	"github.com/openai/tunnel-client/pkg/version"
)

const (
	headerTunnelClientName    = "X-Tunnel-Client-Name"
	headerTunnelClientVersion = "X-Tunnel-Client-Version"
	headerOpenAIOrganization  = "OpenAI-Organization"
)

type responseReceiptRecorderContextKey struct{}

type responseReceiptRecorder struct {
	now        func() time.Time
	receivedAt time.Time
	recorded   bool
	pool       *connectionPool
}

func newResponseReceiptRecorder(now func() time.Time) *responseReceiptRecorder {
	return &responseReceiptRecorder{now: now}
}

func (r *responseReceiptRecorder) record() {
	if r == nil || r.now == nil {
		return
	}
	r.receivedAt = r.now()
	r.recorded = true
}

func (r *responseReceiptRecorder) value() (time.Time, bool) {
	if r == nil {
		return time.Time{}, false
	}
	return r.receivedAt, r.recorded
}

func contextWithResponseReceiptRecorder(ctx context.Context, recorder *responseReceiptRecorder) context.Context {
	return context.WithValue(ctx, responseReceiptRecorderContextKey{}, recorder)
}

type responseReceiptRoundTripper struct {
	base http.RoundTripper
}

func newResponseReceiptRoundTripper(base http.RoundTripper) http.RoundTripper {
	return &responseReceiptRoundTripper{base: base}
}

func (r *responseReceiptRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if resp != nil {
		if recorder, ok := req.Context().Value(responseReceiptRecorderContextKey{}).(*responseReceiptRecorder); ok {
			recorder.record()
		}
	}
	return resp, err
}

// A timed-out HTTP/2 stream can share a connection with an active upload.
// Move new traffic off that pool on the next poll and let its users finish.
type recoveringTransport struct {
	template *http.Transport
	mu       sync.Mutex
	current  *connectionPool
}

type connectionPool struct {
	transport *http.Transport
	timedOut  atomic.Bool
	refs      atomic.Int64 // one while current, one per outstanding request
	close     context.CancelFunc
}

func newRecoveringTransport(template *http.Transport) *recoveringTransport {
	return &recoveringTransport{template: template, current: newConnectionPool(template)}
}

// HTTP/2 stream cleanup can outlive RoundTrip and Body.Close. Tie the
// underlying sockets to the pool so even a pending reset or a late dial
// cannot keep a drained pool alive indefinitely.
func newConnectionPool(template *http.Transport) *connectionPool {
	tr := template.Clone()
	lifetime, closePool := context.WithCancel(context.Background())
	dial := template.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
		if template.Dial != nil {
			dial = func(_ context.Context, network, addr string) (net.Conn, error) {
				return template.Dial(network, addr)
			}
		}
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil || conn == nil {
			return conn, err
		}
		stop := context.AfterFunc(lifetime, func() { _ = conn.Close() })
		return &poolConn{conn, stop}, nil
	}
	p := &connectionPool{transport: tr, close: closePool}
	p.refs.Store(1)
	return p
}

func (p *connectionPool) release() {
	if p.refs.Add(-1) == 0 {
		p.close()
		// Cancel unused dials, which have no poolConn to close yet.
		p.transport.CloseIdleConnections()
	}
}

type poolConn struct {
	net.Conn
	stop func() bool
}

func (c *poolConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (r *recoveringTransport) acquire(poll *responseReceiptRecorder) *connectionPool {
	r.mu.Lock()
	old := r.current
	if poll != nil {
		if old.timedOut.Load() {
			r.current = newConnectionPool(r.template)
		}
		// Record the pool used by this attempt. A late timeout on a retired
		// pool must leave the current pool alone.
		poll.pool = r.current
	}
	p := r.current
	p.refs.Add(1)
	r.mu.Unlock()

	if p != old {
		old.release()
	}
	return p
}

func (r *recoveringTransport) CloseIdleConnections() {
	r.mu.Lock()
	p := r.current
	r.mu.Unlock()
	p.transport.CloseIdleConnections()
}

func (r *recoveringTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	poll, _ := req.Context().Value(responseReceiptRecorderContextKey{}).(*responseReceiptRecorder)
	p := r.acquire(poll)
	// A canceled request no longer needs the socket, even if HTTP/2 is
	// still blocked writing a reset or returning flow control in Body.Close.
	stop := context.AfterFunc(req.Context(), p.release)
	release := func() {
		if stop() {
			p.release()
		}
	}
	resp, err := p.transport.RoundTrip(req)
	if p.refs.Load() == 0 {
		// Cancellation drained the pool before RoundTrip returned.
		// Cancel any dial that still had a waiter at the first close.
		p.transport.CloseIdleConnections()
	}
	if err != nil {
		release()
		return resp, err
	}
	resp.Body = &poolBody{ReadCloser: resp.Body, release: release}
	return resp, nil
}

type poolBody struct {
	io.ReadCloser
	release func()
}

func (b *poolBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

type idleConnectionCloser interface {
	CloseIdleConnections()
}

type controlPlaneRoundTripper struct {
	base                http.RoundTripper
	pool                idleConnectionCloser
	bearerToken         func(context.Context) (string, error)
	userAgent           string
	organizationID      string
	mcpServerInfo       func() (string, error)
	extraHeaders        map[string]string
	logger              *slog.Logger
	traceContextEnabled bool
	dnsDiagnosticOnce   sync.Once
}

func newControlPlaneRoundTripper(base http.RoundTripper, bearerToken func(context.Context) (string, error), userAgent, organizationID string, mcpServerInfo func() (string, error), extraHeaders map[string]string, logger *slog.Logger, tracingEnabled ...bool) *controlPlaneRoundTripper {
	if base == nil {
		base = tctransport.CloneDefault()
	}
	if logger == nil {
		panic("control-plane round tripper: logger is required")
	}
	return &controlPlaneRoundTripper{
		base:                base,
		bearerToken:         bearerToken,
		userAgent:           userAgent,
		organizationID:      organizationID,
		mcpServerInfo:       mcpServerInfo,
		extraHeaders:        extraHeaders,
		logger:              logger,
		traceContextEnabled: len(tracingEnabled) > 0 && tracingEnabled[0],
	}
}

func (c *controlPlaneRoundTripper) CloseIdleConnections() {
	if c.pool != nil {
		c.pool.CloseIdleConnections()
	}
}

func (c *controlPlaneRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := c.bearerToken(req.Context())
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set(headerTunnelClientName, version.ClientName)
	req.Header.Set(headerTunnelClientVersion, version.Version)
	req.Header.Set(version.WireProtocolHeaderName, version.WireProtocolVersion)
	req.Header.Set(clientinstance.HeaderName, clientinstance.ID())
	req.Header.Set(clientcapabilities.HeaderName, clientcapabilities.Advertised())
	if c.traceContextEnabled {
		req.Header.Set(clientcapabilities.HeaderName, clientcapabilities.Advertised()+","+clientcapabilities.TraceContextV1)
	}
	if c.mcpServerInfo != nil {
		mcpServerInfo, err := c.mcpServerInfo()
		if err != nil {
			return nil, fmt.Errorf("control-plane round tripper: MCP server info: %w", err)
		}
		if mcpServerInfo != "" {
			req.Header.Set(mcpserverinfo.HeaderName, mcpServerInfo)
		}
	}
	c.applyExtraHeaders(req.Context(), req.Header)
	if c.organizationID != "" {
		req.Header.Set(headerOpenAIOrganization, c.organizationID)
	}

	resp, err := c.base.RoundTrip(req)
	c.logDNSFailure(req.Context(), err)
	return resp, err
}

func (c *controlPlaneRoundTripper) applyExtraHeaders(ctx context.Context, headers http.Header) {
	if len(c.extraHeaders) == 0 {
		return
	}

	for k, v := range c.extraHeaders {
		if isProtectedControlPlaneHeader(k) {
			c.logger.WarnContext(
				ctx,
				"control-plane extra header cannot override protected header",
				slog.String("header", k),
			)
			continue
		}
		if existing := headers.Get(k); existing != "" && existing != v {
			c.logger.WarnContext(
				ctx,
				"control-plane extra header overrides existing header",
				slog.String("header", k),
			)
		}
		headers.Set(k, v)
	}
}

func isProtectedControlPlaneHeader(key string) bool {
	if strings.EqualFold(strings.TrimSpace(key), mcpserverinfo.HeaderName) {
		return true
	}
	switch http.CanonicalHeaderKey(key) {
	case "Authorization", "Accept", "User-Agent", headerTunnelClientName, headerTunnelClientVersion, version.WireProtocolHeaderName, clientinstance.HeaderName, wiretypes.ShardTokenHeader, clientcapabilities.HeaderName:
		return true
	default:
		return false
	}
}
