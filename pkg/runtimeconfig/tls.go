package runtimeconfig

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/pflag"

	"github.com/openai/tunnel-client/pkg/tlsconfig"
)

// Resolve each key independently before comparing the scoped and global
// minima. An explicitly empty value must never turn a policy off by accident.
func resolveTLSPolicy(fs *pflag.FlagSet, lookupEnv func(string) (string, bool), scopeFlag, scopeEnv string) (tlsconfig.Policy, error) {
	version := func(flag, env string) (string, error) {
		raw, set := changedStringFlag(fs, flag)
		if !set {
			raw, set = lookupEnv(env)
		}
		raw = strings.TrimSpace(raw)
		if set && raw == "" {
			return "", fmt.Errorf("%s (%s) requires a TLS version", flag, env)
		}
		return raw, nil
	}
	global, err := version("tls-min-version", "TUNNEL_CLIENT_TLS_MIN_VERSION")
	if err != nil {
		return tlsconfig.Policy{}, err
	}
	scoped, err := version(scopeFlag, scopeEnv)
	if err != nil {
		return tlsconfig.Policy{}, err
	}
	warn, err := version("tls-warn-below", "TUNNEL_CLIENT_TLS_WARN_BELOW")
	if err != nil {
		return tlsconfig.Policy{}, err
	}
	policy, err := tlsconfig.ResolvePolicy(global, scoped, warn)
	if err != nil {
		return tlsconfig.Policy{}, fmt.Errorf("%s: %w", scopeFlag, err)
	}
	return policy, nil
}

func (c *MCPConfig) validateTLS() error {
	if err := c.TLSPolicy.ValidateProxy(c.HTTPProxy); err != nil {
		return fmt.Errorf("mcp.http-proxy: %w", err)
	}
	for _, binding := range c.ChannelBindings {
		if err := c.TLSPolicy.ValidateURL(binding.ServerURL, binding.UnixSocketPath != ""); err != nil {
			return fmt.Errorf("mcp.server-url for channel %q: %w", binding.Channel, err)
		}
		if err := c.TLSPolicy.ValidateProxy(binding.HTTPProxy); err != nil {
			return fmt.Errorf("mcp.server-url http-proxy for channel %q: %w", binding.Channel, err)
		}
	}
	for _, origin := range c.OAuthTrustedOrigins {
		if err := c.TLSPolicy.ValidateURL(origin, false); err != nil {
			return fmt.Errorf("mcp.oauth-trusted-origin: %w", err)
		}
	}
	return nil
}

func (h *HarpoonConfig) validateTLS() error {
	if h.TLSPolicy.MinVersion == 0 {
		return nil
	}
	if err := h.TLSPolicy.ValidateProxy(h.HTTPProxy); err != nil {
		return fmt.Errorf("harpoon.http-proxy: %w", err)
	}
	if h.AllowPlaintextHTTP {
		return fmt.Errorf("harpoon.allow-plaintext-http conflicts with the Harpoon TLS minimum")
	}
	for _, target := range h.Targets {
		u := target.BaseURL
		if template := target.Template; template != nil {
			if template.AllowLoopbackHTTP {
				return fmt.Errorf("harpoon target %q: allow_loopback_http conflicts with the Harpoon TLS minimum", target.Label)
			}
			origin, err := url.Parse(template.Origin)
			if err != nil {
				return fmt.Errorf("harpoon target %q: invalid template origin", target.Label)
			}
			u = origin
		}
		if err := h.TLSPolicy.ValidateURL(u, target.UnixSocketPath != ""); err != nil {
			return fmt.Errorf("harpoon target %q: %w", target.Label, err)
		}
	}
	return nil
}
