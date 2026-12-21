package tlsconfig

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Policy is the effective outbound TLS policy for one scope. The zero value
// preserves Go's defaults and existing HTTP endpoints.
type Policy struct {
	MinVersion      uint16
	WarnBelow       uint16
	RequireTLSProxy bool
}

// ResolvePolicy combines already-resolved settings. An empty string means unset.
func ResolvePolicy(global, scoped, warn string) (Policy, error) {
	floor, err := parseVersion("tls-min-version", global)
	if err != nil {
		return Policy{}, err
	}
	minVersion, err := parseVersion("scoped TLS minimum", scoped)
	if err != nil {
		return Policy{}, err
	}
	if minVersion == 0 {
		minVersion = floor
	} else if minVersion < floor {
		return Policy{}, errors.New("scoped TLS minimum cannot be lower than the global tls-min-version")
	}
	threshold, err := parseVersion("tls-warn-below", warn)
	if err != nil {
		return Policy{}, err
	}
	return Policy{MinVersion: minVersion, WarnBelow: threshold, RequireTLSProxy: floor != 0}, nil
}

func parseVersion(name, version string) (uint16, error) {
	switch version {
	case "":
		return 0, nil
	case "1.2":
		return tls.VersionTLS12, nil
	case "1.3":
		return tls.VersionTLS13, nil
	default:
		return 0, fmt.Errorf("%s must be 1.2 or 1.3", name)
	}
}

// ValidateURL rejects network requests that would skip TLS entirely.
// Local HTTP over a Unix socket has no network connection.
func (p Policy) ValidateURL(u *url.URL, unixSocket bool) error {
	if p.MinVersion == 0 || u == nil || strings.EqualFold(u.Scheme, "https") {
		return nil
	}
	if unixSocket && strings.EqualFold(u.Scheme, "http") {
		return nil
	}
	return errors.New("TLS minimum requires an HTTPS destination")
}

// ValidateProxy checks the outer connection. A scoped minimum permits
// plaintext CONNECT setup, while a global minimum also covers the proxy.
func (p Policy) ValidateProxy(u *url.URL) error {
	if p.RequireTLSProxy && u != nil && !strings.EqualFold(u.Scheme, "https") {
		return errors.New("global TLS minimum requires an HTTPS proxy")
	}
	return nil
}
