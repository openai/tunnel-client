package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/openai/tunnel-client/pkg/tlsconfig"
)

// TLSObserver counts handshakes, not HTTP requests. An HTTPS proxy and the
// origin can each negotiate TLS, while a pooled request may do neither.
type TLSObserver struct {
	policy           tlsconfig.Policy
	scope            string
	logger           *slog.Logger
	success, failure metric.Int64Counter
	warned           sync.Once
}

// NewTLSObserver is shared by HTTP transports and explicit proxy health checks.
func NewTLSObserver(policy tlsconfig.Policy, scope string, logger *slog.Logger, provider metric.MeterProvider) *TLSObserver {
	if provider == nil {
		provider = otel.GetMeterProvider()
	}
	meter := provider.Meter("tunnel-client/transport")
	// The metric API returns a usable no-op instrument even on registration
	// failure. Observability must not interrupt a request.
	success, _ := meter.Int64Counter("tunnel_client_tls_handshakes", metric.WithDescription("Successful outbound TLS handshakes by negotiated version."))
	failure, _ := meter.Int64Counter("tunnel_client_tls_handshake_failures", metric.WithDescription("Failed outbound TLS handshakes by configured minimum and reason."))
	return &TLSObserver{policy: policy, scope: scope, logger: logger, success: success, failure: failure}
}

func versionLabel(v uint16) string {
	switch v {
	case tls.VersionTLS10:
		return "1.0"
	case tls.VersionTLS11:
		return "1.1"
	case tls.VersionTLS12:
		return "1.2"
	case tls.VersionTLS13:
		return "1.3"
	default:
		return "unknown"
	}
}

// TLSFailureReason classifies only proven failures. A peer closing the
// connection cannot tell us its supported versions.
func TLSFailureReason(err error) string {
	const protocolVersion = tls.AlertError(70) // RFC 8446, section 6.2
	var verify *tls.CertificateVerificationError
	var netErr net.Error
	var op *net.OpError
	switch {
	case errors.Is(err, protocolVersion):
		return "protocol_version"
	case errors.As(err, &op) && op.Op == "remote error" && op.Err != nil && op.Err.Error() == protocolVersion.Error():
		// crypto/tls returns an unexported alert for TLS over TCP.
		return "protocol_version"
	case errors.As(err, &verify):
		return "certificate"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	default:
		return "other"
	}
}

// Record is safe for concurrent transport callbacks. It never records URLs,
// certificates, peer names or error text.
func (o *TLSObserver) Record(ctx context.Context, state tls.ConnectionState, err error) {
	scope := attribute.String("scope", o.scope)
	if err != nil {
		minVersion := "default"
		if o.policy.MinVersion != 0 {
			minVersion = versionLabel(o.policy.MinVersion)
		}
		o.failure.Add(ctx, 1, metric.WithAttributes(scope, attribute.String("min_version", minVersion), attribute.String("reason", TLSFailureReason(err))))
		return
	}
	version := versionLabel(state.Version)
	o.success.Add(ctx, 1, metric.WithAttributes(scope, attribute.String("version", version)))
	// The supported default permits only TLS 1.2 below the highest threshold.
	if state.Version < o.policy.WarnBelow && o.logger != nil {
		o.warned.Do(func() {
			o.logger.WarnContext(ctx, "TLS version below configured warning threshold",
				slog.String("scope", o.scope), slog.String("negotiated", version), slog.String("threshold", versionLabel(o.policy.WarnBelow)))
		})
	}
}

type observedTransport struct {
	base     http.RoundTripper
	observer *TLSObserver
}

// ObserveTLS preserves the caller's trace hooks, response and error identity.
func ObserveTLS(base http.RoundTripper, policy tlsconfig.Policy, scope string, logger *slog.Logger, provider metric.MeterProvider) http.RoundTripper {
	return &observedTransport{base: base, observer: NewTLSObserver(policy, scope, logger, provider)}
}

func (t *observedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(req.WithContext(t.observer.WithContext(req.Context())))
}

// WithContext also instruments calls made through SDK-managed transports.
func (o *TLSObserver) WithContext(ctx context.Context) context.Context {
	trace := &httptrace.ClientTrace{TLSHandshakeDone: func(state tls.ConnectionState, err error) {
		o.Record(ctx, state, err)
	}}
	return httptrace.WithClientTrace(ctx, trace)
}

func (t *observedTransport) CloseIdleConnections() {
	if pool, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		pool.CloseIdleConnections()
	}
}
