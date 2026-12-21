package transport

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/openai/tunnel-client/pkg/tlsconfig"
)

// ApplyTLSPolicy keeps a concrete transport for the caller's pool management.
// Apply it after configuring the proxy or Unix socket and before first use.
func ApplyTLSPolicy(base http.RoundTripper, policy tlsconfig.Policy, unixSocket bool) (http.RoundTripper, error) {
	if policy.MinVersion == 0 {
		return base, nil
	}
	t, ok := base.(*http.Transport)
	if !ok || t == nil {
		return nil, fmt.Errorf("cannot enforce TLS minimum on transport %T", base)
	}
	cloned := t.Clone()
	if err := ConfigureTLSPolicy(cloned, policy, unixSocket); err != nil {
		return nil, err
	}
	return cloned, nil
}

// ConfigureTLSPolicy configures an owned, unused HTTP transport in place.
func ConfigureTLSPolicy(t *http.Transport, policy tlsconfig.Policy, unixSocket bool) error {
	if policy.MinVersion == 0 {
		return nil
	}
	if t.DialTLSContext != nil || t.DialTLS != nil {
		return errors.New("cannot enforce TLS minimum with a custom TLS dialer")
	}
	cfg := t.TLSClientConfig
	if cfg == nil {
		cfg = &tls.Config{}
	} else {
		cfg = cfg.Clone()
	}
	cfg.MinVersion = max(cfg.MinVersion, policy.MinVersion)
	if cfg.MaxVersion != 0 && cfg.MaxVersion < cfg.MinVersion {
		return errors.New("TLS minimum exceeds configured maximum")
	}
	t.TLSClientConfig = cfg
	// net/http resolves the proxy for each destination before dialing, including
	// redirects and proxies selected from the environment. Validate both here.
	proxy := t.Proxy
	t.Proxy = func(req *http.Request) (*url.URL, error) {
		if err := policy.ValidateURL(req.URL, unixSocket); err != nil {
			return nil, err
		}
		if proxy == nil {
			return nil, nil
		}
		p, err := proxy(req)
		if err != nil {
			return nil, err
		}
		if err := policy.ValidateProxy(p); err != nil {
			return nil, err
		}
		return p, nil
	}
	return nil
}
