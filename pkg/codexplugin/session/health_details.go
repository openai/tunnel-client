package session

import (
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/openai/tunnel-client/pkg/config"
	"github.com/openai/tunnel-client/pkg/healthstate"
	"github.com/openai/tunnel-client/pkg/healthurl"
)

func localDiscoveryClient(rawHealthURL string) (healthurl.Target, *http.Client) {
	target, err := healthurl.Parse(rawHealthURL)
	if err != nil {
		return healthurl.Target{}, nil
	}
	if target.UnixSocketPath == "" {
		parsed, err := url.Parse(target.BaseURL)
		if err != nil || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return healthurl.Target{}, nil
		}
		host := parsed.Hostname()
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return healthurl.Target{}, nil
		}
	}
	client, err := target.HTTPClient(healthProbeTimeout)
	if err != nil {
		return healthurl.Target{}, nil
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return target, client
}

// RuntimeDiscovery contains only a tunnel fingerprint and a local UI path.
// An empty fingerprint indicates a listener without identity support.
type RuntimeDiscovery struct {
	Fingerprint string
	UIPath      string
}

func DiscoverLocalRuntime(rawHealthURL string) RuntimeDiscovery {
	target, client := localDiscoveryClient(rawHealthURL)
	if client == nil {
		return RuntimeDiscovery{}
	}
	defer client.CloseIdleConnections()
	return discoverRuntime(target, client)
}

func discoverRuntime(target healthurl.Target, client *http.Client) RuntimeDiscovery {
	resp, err := client.Head(target.RequestURL(config.LocalDiscoveryPath))
	if err != nil {
		return RuntimeDiscovery{}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return RuntimeDiscovery{}
	}
	result := RuntimeDiscovery{Fingerprint: resp.Header.Get(config.TunnelFingerprintHeader)}
	if prefix, ok := strings.CutSuffix(resp.Header.Get("Content-Location"), "/ui"); ok {
		if basePath, err := config.NormalizeAdminUIBasePath(prefix); err == nil && basePath == prefix {
			result.UIPath = basePath + "/ui"
		}
	}
	return result
}

// DiscoverAdminUI returns the local dashboard URL only when the daemon serves it.
// Runtime-only builds and full clients with the UI disabled still serve health.
func DiscoverAdminUI(rawHealthURL string) string {
	target, client := localDiscoveryClient(rawHealthURL)
	if client == nil {
		return ""
	}
	defer client.CloseIdleConnections()
	info := discoverRuntime(target, client)
	path := info.UIPath
	if path == "" {
		if info.Fingerprint != "" {
			return ""
		}
		path = "/ui" // Older full clients do not advertise their dashboard.
	}
	response, err := client.Head(target.RequestURL(path))
	if err != nil {
		return ""
	}
	defer func() { _ = response.Body.Close() }()
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || mediaType != "text/html" {
		return ""
	}
	return target.URL(path)
}

// DiscoverHealthDetails advertises additive diagnostic links only after the
// local runtime confirms support. Older runtimes simply return no links.
func DiscoverHealthDetails(rawHealthURL string) (detailsURL, mcpURL string) {
	target, client := localDiscoveryClient(rawHealthURL)
	if client == nil {
		return "", ""
	}
	defer client.CloseIdleConnections()
	response, err := client.Get(target.RequestURL("/health/mcp"))
	if err != nil {
		return "", ""
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", ""
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, healthstate.MaxComponentBytes+1))
	if err != nil || len(body) > healthstate.MaxComponentBytes {
		return "", ""
	}
	var snapshot struct {
		SchemaVersion int    `json:"schema_version"`
		Component     string `json:"component"`
	}
	if json.Unmarshal(body, &snapshot) != nil || snapshot.SchemaVersion != healthstate.SchemaVersion || snapshot.Component != "mcp" {
		return "", ""
	}
	return target.URL("/health?details=true"), target.URL("/health/mcp")
}
