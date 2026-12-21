package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/openai/tunnel-client/pkg/config"
	"github.com/openai/tunnel-client/pkg/controlplane"
	tclog "github.com/openai/tunnel-client/pkg/log"
	"github.com/openai/tunnel-client/pkg/mcpclient"
	"github.com/openai/tunnel-client/pkg/tlsconfig"
	"github.com/openai/tunnel-client/pkg/transport"
)

func doctorTLSEnabled(policy tlsconfig.Policy) bool {
	return policy.MinVersion != 0 || policy.WarnBelow != 0
}

// Only probe explicitly selected scopes. Doctor normally has no reason to
// contact the control plane or non-main MCP servers.
func doctorTLSChecks(cfg *config.Config) []doctorCheck {
	var checks []doctorCheck
	cp := &cfg.ControlPlane
	if doctorTLSEnabled(cp.TLSPolicy) {
		checks = append(checks, doctorControlPlaneTLSCheck(cp, cfg.TLS))
	}
	if doctorTLSEnabled(cfg.MCP.TLSPolicy) {
		for i := range cfg.MCP.ChannelBindings {
			binding := &cfg.MCP.ChannelBindings[i]
			if binding.ServerURL != nil {
				checks = append(checks, doctorMCPTransportChecks(cfg, binding)...)
			}
		}
	}
	if doctorTLSEnabled(cfg.Harpoon.TLSPolicy) {
		checks = append(checks, doctorCheck{ID: "harpoon_tls", Status: doctorStatusSkip, Summary: "Harpoon targets are checked when used. Doctor does not invoke them."})
	}
	return checks
}

// Go uses the target TLS configuration for the outer HTTPS proxy handshake
// too. Refuse that route before probing or discovering OAuth metadata. Other
// OAuth origins never receive the binding's client certificate.
func doctorUnsafeMTLSRoute(cert *tlsconfig.ClientCertificate, target, proxy *url.URL, unix bool) bool {
	if cert == nil || unix {
		return false
	}
	if proxy == nil {
		var err error
		proxy, err = http.ProxyFromEnvironment(&http.Request{URL: target})
		if err != nil {
			return true
		}
	}
	return proxy != nil && strings.EqualFold(proxy.Scheme, "https")
}

func doctorMTLSProxyFailure(id string) doctorCheck {
	return doctorCheck{ID: id, Status: doctorStatusFail, Summary: "Cannot safely probe mTLS through an HTTPS proxy",
		Why: "The proxy could request the target's client certificate."}
}

func doctorControlPlaneTLSCheck(cp *config.ControlPlaneConfig, bundle *tlsconfig.Bundle) doctorCheck {
	const id = "control_plane_tls"
	unix := controlplane.UnixSocketPath(cp, os.LookupEnv) != ""
	if doctorUnsafeMTLSRoute(cp.ClientCertificate, cp.BaseURL, cp.HTTPProxy, unix) {
		return doctorMTLSProxyFailure(id)
	}
	rt, err := controlplane.NewHTTPTransport(cp, bundle)
	if err != nil {
		return doctorTLSFailure(id, cp.TLSPolicy, err)
	}
	client := &http.Client{Transport: rt}
	defer client.CloseIdleConnections()
	check, _ := doctorTLSProbe(id, rt, cp.BaseURL, cp.TLSPolicy, false, unix)
	return check
}

func doctorMCPTransportChecks(cfg *config.Config, binding *config.MCPChannelBinding) []doctorCheck {
	id := "mcp_tls_" + binding.Channel.String()
	policy := cfg.MCP.TLSPolicy
	unix := binding.UnixSocketPath != ""
	if doctorUnsafeMTLSRoute(binding.ClientCertificate, binding.ServerURL, binding.HTTPProxy, unix) {
		return []doctorCheck{doctorMTLSProxyFailure(id)}
	}
	rt, err := mcpclient.NewHTTPTransport(*binding, cfg.TLS, policy)
	if err != nil {
		return []doctorCheck{doctorTLSFailure(id, policy, err)}
	}
	client := &http.Client{Transport: rt, Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()

	main := binding == cfg.MCP.MainChannelBinding()
	target := &url.URL{Scheme: binding.ServerURL.Scheme, Host: binding.ServerURL.Host, Path: binding.ServerURL.Path, RawPath: binding.ServerURL.RawPath}
	check, status := doctorTLSProbe(id, rt, target, policy, main, unix)
	if !main {
		return []doctorCheck{check}
	}
	checks := []doctorCheck{{ID: "mcp_target", Status: doctorStatusPass, Summary: tclog.RedactURL(target)}, check}
	if status == 0 {
		return append(checks,
			doctorCheck{ID: "mcp_server_reachable", Status: doctorStatusFail, Summary: "MCP probe received no HTTP response"},
			doctorCheck{ID: "oauth_metadata", Status: doctorStatusSkip, Summary: "MCP probe failed"})
	}
	return append(checks,
		doctorCheck{ID: "mcp_server_reachable", Status: doctorStatusPass, Summary: fmt.Sprintf("HTTP %d", status)},
		doctorOAuthCheck(client, target, cfg.MCP))
}

// Reuse the main MCP reachability GET. For other HTTPS origins a HEAD at
// the root avoids polling, calling a tool, or sending application headers.
// RoundTrip does not follow redirects. A 401 or 403 still proves TLS.
func doctorTLSProbe(id string, rt http.RoundTripper, target *url.URL, policy tlsconfig.Policy, main, unix bool) (doctorCheck, int) {
	check := doctorCheck{ID: id, Status: doctorStatusPass}
	if target.Scheme != "https" {
		check.Status, check.Summary = doctorStatusWarn, "Plain HTTP has no TLS handshake"
		if unix {
			check.Status, check.Summary = doctorStatusSkip, "HTTP over a Unix socket"
		}
		if !main {
			return check, 0
		}
	}

	// A fresh transport performs one handshake per TLS hop. The first
	// handshake belongs to the proxy only if a second handshake starts.
	var attempts, firstVersion atomic.Uint32
	trace := &httptrace.ClientTrace{TLSHandshakeDone: func(state tls.ConnectionState, err error) {
		if attempts.Add(1) == 1 && err == nil {
			firstVersion.Store(uint32(state.Version))
		}
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	method, address := http.MethodHead, tclog.RedactURL(target)
	if main {
		method, address = http.MethodGet, target.String()
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, address, nil)
	if err != nil {
		return doctorTLSFailure(id, policy, err), 0
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		check = doctorTLSFailure(id, policy, err)
	} else {
		_ = resp.Body.Close()
		if target.Scheme != "https" {
			return check, resp.StatusCode
		}
		if resp.TLS == nil || !resp.TLS.HandshakeComplete {
			return doctorCheck{ID: id, Status: doctorStatusFail, Summary: "No verified TLS session"}, 0
		}
		check.Summary = "endpoint " + tls.VersionName(resp.TLS.Version)
		if resp.TLS.Version < policy.WarnBelow {
			check.Status = doctorStatusWarn
		}
	}
	if attempts.Load() == 2 {
		proxyVersion := uint16(firstVersion.Load())
		check.Summary += ", proxy " + tls.VersionName(proxyVersion)
		if check.Status == doctorStatusPass && proxyVersion < policy.WarnBelow {
			check.Status = doctorStatusWarn
		}
	}
	if check.Status == doctorStatusWarn {
		check.Summary += " (below " + tls.VersionName(policy.WarnBelow) + ")"
	}
	if err != nil {
		return check, 0
	}
	return check, resp.StatusCode
}

func doctorTLSFailure(id string, policy tlsconfig.Policy, err error) doctorCheck {
	summary := "Probe failed (" + transport.TLSFailureReason(err) + ")"
	if policy.MinVersion != 0 {
		summary += ", minimum " + tls.VersionName(policy.MinVersion)
	}
	return doctorCheck{ID: id, Status: doctorStatusFail, Summary: summary,
		Next: []string{"Check the TLS minimum, proxy, trusted CAs and client certificate on this route."}}
}
