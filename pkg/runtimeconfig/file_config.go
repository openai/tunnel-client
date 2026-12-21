package runtimeconfig

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"

	"github.com/openai/tunnel-client/pkg/localfiles"
)

type fileConfigValues struct {
	Path             string
	ProfileName      string
	ProfilePath      string
	ProfileDir       string
	ProfileFile      bool
	Raw              []byte
	Env              map[string]string
	CloudflaredToken *string
	HarpoonTargets   []fileHarpoonTarget
}

type fileConfig struct {
	ConfigVersion    *int                   `yaml:"config_version"`
	TLSMinVersion    yaml.Node              `yaml:"tls_min_version"`
	TLSWarnBelow     yaml.Node              `yaml:"tls_warn_below"`
	CABundle         *string                `yaml:"ca_bundle"`
	HTTPProxy        *string                `yaml:"http_proxy"`
	ForwardRequestID yaml.Node              `yaml:"forward_request_id"`
	ControlPlane     fileControlPlaneConfig `yaml:"control_plane"`
	Log              fileLogConfig          `yaml:"log"`
	Tracing          fileTracingConfig      `yaml:"tracing"`
	Health           fileHealthConfig       `yaml:"health"`
	AdminUI          fileAdminUICompat      `yaml:"admin_ui"`
	Process          fileProcessConfig      `yaml:"process"`
	Cloudflared      fileCloudflaredConfig  `yaml:"cloudflared"`
	MCP              fileMCPConfig          `yaml:"mcp"`
	Harpoon          fileHarpoonConfig      `yaml:"harpoon"`
	Proxy            fileProxyConfig        `yaml:"proxy"`
}

type fileControlPlaneConfig struct {
	TLSMinVersion         yaml.Node         `yaml:"tls_min_version"`
	Residency             *string           `yaml:"residency"`
	BaseURL               *string           `yaml:"base_url"`
	URLPath               *string           `yaml:"url_path"`
	TunnelBasePath        *string           `yaml:"tunnel_base_path"`
	TunnelID              *string           `yaml:"tunnel_id"`
	ExitOnRequiredUpgrade *bool             `yaml:"exit_on_required_upgrade"`
	OrganizationID        *string           `yaml:"organization_id"`
	APIKey                *string           `yaml:"api_key"`
	AWSIdentityProviderID *string           `yaml:"aws_identity_provider_id"`
	AWSServiceAccountID   *string           `yaml:"aws_service_account_id"`
	ClientCert            *string           `yaml:"client_cert"`
	ClientKey             *string           `yaml:"client_key"`
	HTTPProxy             *string           `yaml:"http_proxy"`
	MaxInFlightRequests   *int              `yaml:"max_inflight_requests"`
	PollTimeout           *string           `yaml:"poll_timeout"`
	PollDeadlineGuardrail *string           `yaml:"poll_deadline_guardrail"`
	PollChannels          []string          `yaml:"poll_channels"`
	ExtraHeaders          map[string]string `yaml:"extra_headers"`
}

type fileLogConfig struct {
	Level         *string `yaml:"level"`
	Format        *string `yaml:"format"`
	File          *string `yaml:"file"`
	HTTPRawUnsafe *bool   `yaml:"http_raw_unsafe"`
}

type fileTracingConfig struct {
	Enabled *bool   `yaml:"enabled"`
	File    *string `yaml:"file"`
}

type fileHealthConfig struct {
	ListenAddr  *string `yaml:"listen_addr"`
	UnixSocket  *string `yaml:"unix_socket"`
	URLFile     *string `yaml:"url_file"`
	ShowDetails *bool   `yaml:"show_details"`
}

// fileAdminUICompat is parsed here so one strict YAML schema owns profile
// validation for every flavor. Runtime flavors accept only disabled/default
// values; pkg/config consumes the values only for the full client.
type fileAdminUICompat struct {
	Enabled         *bool   `yaml:"enabled"`
	AllowRemote     *bool   `yaml:"allow_remote"`
	OpenBrowser     *bool   `yaml:"open_browser"`
	LogBufferEvents *int    `yaml:"log_buffer_events"`
	BasePath        *string `yaml:"base_path"`
	PublicOrigin    *string `yaml:"public_origin"`
}

type fileProcessConfig struct {
	PIDFile *string `yaml:"pid_file"`
}

type fileCloudflaredConfig struct {
	Token        *string `yaml:"token"`
	Managed      *bool   `yaml:"managed"`
	Path         *string `yaml:"path"`
	ReadyTimeout *string `yaml:"ready_timeout"`
}

type fileMCPConfig struct {
	TLSMinVersion                    yaml.Node          `yaml:"tls_min_version"`
	ServerURLs                       []fileMCPServerURL `yaml:"server_urls"`
	Commands                         []fileMCPCommand   `yaml:"commands"`
	HTTPProxy                        *string            `yaml:"http_proxy"`
	ClientCert                       *string            `yaml:"client_cert"`
	ClientKey                        *string            `yaml:"client_key"`
	ExtraHeaders                     map[string]string  `yaml:"extra_headers"`
	DiscoveryExtraHeaders            map[string]string  `yaml:"discovery_extra_headers"`
	OAuthDiscovery                   *string            `yaml:"oauth_discovery"`
	OAuthTrustedOrigins              []string           `yaml:"oauth_trusted_origins"`
	StartupWaitTimeout               *string            `yaml:"startup_wait_timeout"`
	StdioFailurePolicy               *string            `yaml:"stdio_failure_policy"`
	StdioSendInitializedNotification *bool              `yaml:"stdio_send_initialized_notification"`
	ForwardTraceContext              *bool              `yaml:"forward_trace_context"`
	ConnectionMaxTTL                 *string            `yaml:"connection_max_ttl"`
	MaxConcurrentRequests            *int               `yaml:"max_concurrent_requests"`
}

type fileMCPServerURL struct {
	Channel    *string `yaml:"channel"`
	URL        string  `yaml:"url"`
	UnixSocket *string `yaml:"unix_socket"`
	HTTPProxy  *string `yaml:"http_proxy"`
	ClientCert *string `yaml:"client_cert"`
	ClientKey  *string `yaml:"client_key"`
}

type fileMCPCommand struct {
	Channel *string `yaml:"channel"`
	Command string  `yaml:"command"`
}

type fileHarpoonConfig struct {
	TLSMinVersion        yaml.Node           `yaml:"tls_min_version"`
	Targets              []fileHarpoonTarget `yaml:"targets"`
	OAuthForwardOrigins  []string            `yaml:"oauth_forward_origins"`
	AllowPlaintextHTTP   *bool               `yaml:"allow_plaintext_http"`
	MaxResponseBytes     *int                `yaml:"max_response_bytes"`
	MaxRedirects         *int                `yaml:"max_redirects"`
	HTTPProxy            *string             `yaml:"http_proxy"`
	AdditionalTransports []string            `yaml:"additional_transports"`
	// PayloadCapture intentionally avoids the full-client-only Go symbol
	// CapturePayloads in the runtime artifact while still accepting the
	// legacy YAML key at its disabled/default value for profile compatibility.
	PayloadCapture        *bool    `yaml:"capture_payloads"`
	HostsIncludeSuffix    []string `yaml:"hosts_include_suffix"`
	HostsIncludeRegex     []string `yaml:"hosts_include_regex"`
	HostsIncludeLoopback  *bool    `yaml:"hosts_include_loopback"`
	HostsIncludePrivateIP *bool    `yaml:"hosts_include_private"`
}

type fileHarpoonTarget struct {
	Label       string                 `yaml:"label"`
	URL         *string                `yaml:"url"`
	UnixSocket  *string                `yaml:"unix_socket"`
	Description *string                `yaml:"description"`
	Template    *HarpoonTargetTemplate `yaml:"template"`
}

type fileProxyConfig struct {
	CheckInterval *string `yaml:"check_interval"`
}

func loadFileConfigValues(fs *pflag.FlagSet, lookupEnv func(string) (string, bool), allowCloudflared bool, allowFullOnly bool) (*fileConfigValues, error) {
	source, err := ResolveConfigSource(fs, lookupEnv)
	if err != nil {
		return nil, err
	}
	if source.Path == "" {
		return nil, nil
	}

	var data []byte
	if source.ProfileName != "" && !source.ProfileFile {
		var root *os.Root
		root, err = os.OpenRoot(source.ProfileDir)
		if err == nil {
			data, err = localfiles.ReadFile(root, source.ProfileName+".yaml")
			_ = root.Close()
		}
	} else {
		data, err = os.ReadFile(source.Path)
	}
	if err != nil {
		return nil, fmt.Errorf("read config file %s: %w", source.Path, err)
	}

	cfg, err := parseFileConfig(source.Path, data, allowCloudflared, allowFullOnly)
	if err != nil {
		return nil, err
	}

	selectedCfg := cfg
	if configValueOverridden(fs, lookupEnv, "control-plane.tunnel-base-path", "CONTROL_PLANE_TUNNEL_BASE_PATH") {
		selectedCfg.ControlPlane.TunnelBasePath = nil
	}
	if configValueOverridden(fs, lookupEnv, "forward-request-id", "FORWARD_REQUEST_ID") {
		selectedCfg.ForwardRequestID = yaml.Node{}
	}
	// Retain YAML targets as structured values. Serializing them through the
	// legacy HARPOON_TARGETS list could discard a template's constraints or
	// interpret delimiters inside URL and header values as new fields.
	harpoonTargets := cfg.Harpoon.Targets
	if configValueOverridden(fs, lookupEnv, "harpoon.target", "HARPOON_TARGETS") {
		harpoonTargets = nil
	}
	selectedCfg.Harpoon.Targets = nil
	if configValueOverridden(fs, lookupEnv, "control-plane.extra-headers", "CONTROL_PLANE_EXTRA_HEADERS") {
		selectedCfg.ControlPlane.ExtraHeaders = nil
	}
	if configValueOverridden(fs, lookupEnv, "mcp.extra-headers", "MCP_EXTRA_HEADERS") {
		selectedCfg.MCP.ExtraHeaders = nil
	}
	if configValueOverridden(fs, lookupEnv, "mcp.discovery-extra-headers", "MCP_DISCOVERY_EXTRA_HEADERS") {
		selectedCfg.MCP.DiscoveryExtraHeaders = nil
	}
	if configValueOverridden(fs, lookupEnv, "mcp.oauth-trusted-origin", "MCP_OAUTH_TRUSTED_ORIGINS") {
		selectedCfg.MCP.OAuthTrustedOrigins = nil
	}
	if configValueOverridden(fs, lookupEnv, "harpoon.oauth-forward-origin", "HARPOON_OAUTH_FORWARD_ORIGINS") {
		selectedCfg.Harpoon.OAuthForwardOrigins = nil
	}

	env, err := selectedCfg.toEnv(lookupEnv)
	if err != nil {
		return nil, fmt.Errorf("parse config file %s: %w", source.Path, err)
	}
	return &fileConfigValues{
		Path:             source.Path,
		ProfileName:      source.ProfileName,
		ProfilePath:      source.ProfilePath,
		ProfileDir:       source.ProfileDir,
		ProfileFile:      source.ProfileFile,
		Raw:              bytes.Clone(data),
		Env:              env,
		CloudflaredToken: cfg.Cloudflared.Token,
		HarpoonTargets:   harpoonTargets,
	}, nil
}

func configValueOverridden(fs *pflag.FlagSet, lookupEnv func(string) (string, bool), flagName, envName string) bool {
	if flag := fs.Lookup(flagName); flag != nil && flag.Changed {
		return true
	}
	_, set := lookupEnv(envName)
	return set
}

func parseFileConfig(path string, data []byte, allowCloudflared bool, allowFullOnly bool) (fileConfig, error) {
	var cfg fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return fileConfig{}, fmt.Errorf("parse config file %s: %w", path, err)
	}
	if cfg.ConfigVersion != nil && *cfg.ConfigVersion != 1 && *cfg.ConfigVersion != 2 {
		return fileConfig{}, fmt.Errorf("parse config file %s: unsupported config_version %d", path, *cfg.ConfigVersion)
	}
	if cfg.ConfigVersion != nil && *cfg.ConfigVersion == 2 {
		// Legacy files have always consumed only their first YAML document.
		// Apply the stricter single-document rule only to the opt-in schema.
		var trailing yaml.Node
		if err := dec.Decode(&trailing); err != io.EOF {
			return fileConfig{}, fmt.Errorf("parse config file %s: exactly one YAML document is required", path)
		}
	}
	for _, target := range cfg.Harpoon.Targets {
		if err := validateFileHarpoonTarget(target, cfg.ConfigVersion); err != nil {
			return fileConfig{}, fmt.Errorf("parse config file %s: %w", path, err)
		}
	}
	if !allowCloudflared && cfg.Cloudflared.configured() {
		return fileConfig{}, fmt.Errorf("parse config file %s: runtime configuration rejects cloudflared settings", path)
	}
	if !allowFullOnly {
		if err := cfg.validateRuntimeFullOnlyCompatibility(); err != nil {
			return fileConfig{}, fmt.Errorf("parse config file %s: %w", path, err)
		}
	}
	return cfg, nil
}

func (c fileCloudflaredConfig) configured() bool {
	return c.Token != nil || c.Managed != nil || c.Path != nil || c.ReadyTimeout != nil
}

func (c fileConfig) validateRuntimeFullOnlyCompatibility() error {
	if c.AdminUI.Enabled != nil && *c.AdminUI.Enabled {
		return fmt.Errorf("runtime configuration rejects non-default admin_ui.enabled")
	}
	if c.AdminUI.AllowRemote != nil && *c.AdminUI.AllowRemote {
		return fmt.Errorf("runtime configuration rejects non-default admin_ui.allow_remote")
	}
	if c.AdminUI.OpenBrowser != nil && *c.AdminUI.OpenBrowser {
		return fmt.Errorf("runtime configuration rejects non-default admin_ui.open_browser")
	}
	if c.AdminUI.LogBufferEvents != nil && *c.AdminUI.LogBufferEvents != DefaultAdminUILogBufferEvents {
		return fmt.Errorf("runtime configuration rejects non-default admin_ui.log_buffer_events")
	}
	if c.AdminUI.BasePath != nil && *c.AdminUI.BasePath != "" {
		return fmt.Errorf("runtime configuration rejects non-default admin_ui.base_path")
	}
	if c.AdminUI.PublicOrigin != nil && *c.AdminUI.PublicOrigin != "" {
		return fmt.Errorf("runtime configuration rejects non-default admin_ui.public_origin")
	}
	if c.Harpoon.PayloadCapture != nil && *c.Harpoon.PayloadCapture {
		return fmt.Errorf("runtime configuration rejects non-default harpoon.capture_payloads")
	}
	if c.Proxy.CheckInterval != nil {
		interval, err := ParseProxyCheckInterval(*c.Proxy.CheckInterval)
		if err != nil {
			return fmt.Errorf("runtime configuration rejects invalid proxy.check_interval: %w", err)
		}
		if interval != DefaultProxyCheckInterval {
			return fmt.Errorf("runtime configuration rejects non-default proxy.check_interval")
		}
	}
	return nil
}

func lookupEnvWithFileValues(lookupEnv func(string) (string, bool), values *fileConfigValues) func(string) (string, bool) {
	if values == nil || len(values.Env) == 0 {
		return lookupEnv
	}
	return func(key string) (string, bool) {
		if val, ok := lookupEnv(key); ok {
			return val, true
		}
		val, ok := values.Env[key]
		return val, ok
	}
}

func (c fileConfig) tlsEnv() map[string]string {
	env := make(map[string]string)

	// Preserve explicit empty and null scalars through precedence resolution.
	// A malformed setting must not silently turn off an intended minimum.
	setTLSVersion := func(key string, node yaml.Node) {
		if node.Kind == yaml.AliasNode && node.Alias != nil {
			node = *node.Alias
		}
		if node.Kind != 0 {
			env[key] = node.Value
		}
	}
	setTLSVersion("TUNNEL_CLIENT_TLS_MIN_VERSION", c.TLSMinVersion)
	setTLSVersion("TUNNEL_CLIENT_TLS_WARN_BELOW", c.TLSWarnBelow)
	setTLSVersion("CONTROL_PLANE_TLS_MIN_VERSION", c.ControlPlane.TLSMinVersion)
	setTLSVersion("MCP_TLS_MIN_VERSION", c.MCP.TLSMinVersion)
	setTLSVersion("HARPOON_TLS_MIN_VERSION", c.Harpoon.TLSMinVersion)
	return env
}

func (c fileConfig) toEnv(lookupEnv func(string) (string, bool)) (map[string]string, error) {
	env := c.tlsEnv()
	setString(env, "CA_BUNDLE", c.CABundle)
	setString(env, "TUNNEL_CLIENT_HTTP_PROXY", c.HTTPProxy)
	if c.ForwardRequestID.Kind != 0 {
		var names []string
		switch c.ForwardRequestID.Kind {
		case yaml.ScalarNode:
			if c.ForwardRequestID.Tag != "!!str" {
				return nil, fmt.Errorf("forward_request_id must be a comma-separated string or list of surfaces")
			}
			names = []string{c.ForwardRequestID.Value}
		case yaml.SequenceNode:
			if err := c.ForwardRequestID.Decode(&names); err != nil {
				return nil, fmt.Errorf("forward_request_id must be a list of surface names: %w", err)
			}
		default:
			return nil, fmt.Errorf("forward_request_id must be a comma-separated string or list of surfaces")
		}
		raw := strings.Join(names, ",")
		if _, err := parseRequestIDForwarding(raw); err != nil {
			return nil, err
		}
		env["FORWARD_REQUEST_ID"] = raw
	}

	setString(env, "CONTROL_PLANE_RESIDENCY", c.ControlPlane.Residency)
	if err := setResolvedString(env, "CONTROL_PLANE_BASE_URL", "control_plane.base_url", c.ControlPlane.BaseURL, lookupEnv); err != nil {
		return nil, err
	}
	if err := setResolvedString(env, "CONTROL_PLANE_URL_PATH", "control_plane.url_path", c.ControlPlane.URLPath, lookupEnv); err != nil {
		return nil, err
	}
	if basePath := c.ControlPlane.TunnelBasePath; basePath != nil && strings.TrimSpace(*basePath) != "" {
		if err := setResolvedString(env, "CONTROL_PLANE_TUNNEL_BASE_PATH", "control_plane.tunnel_base_path", basePath, lookupEnv); err != nil {
			return nil, err
		}
	}
	setString(env, "CONTROL_PLANE_TUNNEL_ID", c.ControlPlane.TunnelID)
	setBool(env, "CONTROL_PLANE_EXIT_ON_REQUIRED_UPGRADE", c.ControlPlane.ExitOnRequiredUpgrade)
	setString(env, "CONTROL_PLANE_AWS_IDENTITY_PROVIDER_ID", c.ControlPlane.AWSIdentityProviderID)
	setString(env, "CONTROL_PLANE_AWS_SERVICE_ACCOUNT_ID", c.ControlPlane.AWSServiceAccountID)
	setString(env, "CONTROL_PLANE_ORGANIZATION_ID", c.ControlPlane.OrganizationID)
	setString(env, "CONTROL_PLANE_CLIENT_CERT", c.ControlPlane.ClientCert)
	setString(env, "CONTROL_PLANE_CLIENT_KEY", c.ControlPlane.ClientKey)
	setString(env, "CONTROL_PLANE_HTTP_PROXY", c.ControlPlane.HTTPProxy)
	setInt(env, "CONTROL_PLANE_MAX_INFLIGHT_REQUESTS", c.ControlPlane.MaxInFlightRequests)
	setString(env, "CONTROL_PLANE_POLL_TIMEOUT", c.ControlPlane.PollTimeout)
	setString(env, "CONTROL_PLANE_POLL_DEADLINE_GUARDRAIL", c.ControlPlane.PollDeadlineGuardrail)
	if c.ControlPlane.PollChannels != nil {
		env["CONTROL_PLANE_POLL_CHANNELS"] = strings.Join(c.ControlPlane.PollChannels, ",")
	}
	if c.ControlPlane.APIKey != nil {
		apiKey, err := resolveConfigSecretReference("control_plane.api_key", *c.ControlPlane.APIKey, lookupEnv)
		if err != nil {
			return nil, err
		}
		env["CONTROL_PLANE_API_KEY"] = apiKey
	}
	if len(c.ControlPlane.ExtraHeaders) > 0 {
		extraHeaders, err := encodeExtraHeaderMap("control_plane.extra_headers", c.ControlPlane.ExtraHeaders)
		if err != nil {
			return nil, err
		}
		env["CONTROL_PLANE_EXTRA_HEADERS"] = extraHeaders
	}

	setString(env, "LOG_LEVEL", c.Log.Level)
	setString(env, "LOG_FORMAT", c.Log.Format)
	setString(env, "LOG_FILE", c.Log.File)
	setBool(env, "LOG_HTTP_RAW_UNSAFE", c.Log.HTTPRawUnsafe)
	setBool(env, "TRACING_ENABLED", c.Tracing.Enabled)
	setString(env, "TRACING_FILE", c.Tracing.File)

	if err := setResolvedString(env, "HEALTH_LISTEN_ADDR", "health.listen_addr", c.Health.ListenAddr, lookupEnv); err != nil {
		return nil, err
	}
	if err := setResolvedString(env, "HEALTH_UNIX_SOCKET", "health.unix_socket", c.Health.UnixSocket, lookupEnv); err != nil {
		return nil, err
	}
	setString(env, "HEALTH_URL_FILE", c.Health.URLFile)
	setBool(env, "HEALTH_SHOW_DETAILS", c.Health.ShowDetails)
	setBool(env, "ADMIN_UI_ENABLED", c.AdminUI.Enabled)
	setBool(env, "ALLOW_REMOTE_UI", c.AdminUI.AllowRemote)
	setBool(env, "OPEN_WEB_UI", c.AdminUI.OpenBrowser)
	setInt(env, "ADMIN_UI_LOG_BUFFER_EVENTS", c.AdminUI.LogBufferEvents)
	setString(env, "ADMIN_UI_BASE_PATH", c.AdminUI.BasePath)
	setString(env, "ADMIN_UI_PUBLIC_ORIGIN", c.AdminUI.PublicOrigin)
	setString(env, "PID_FILE", c.Process.PIDFile)
	setBool(env, "CLOUDFLARED_MANAGED", c.Cloudflared.Managed)
	setString(env, "CLOUDFLARED_PATH", c.Cloudflared.Path)
	setString(env, "CLOUDFLARED_READY_TIMEOUT", c.Cloudflared.ReadyTimeout)

	mcpServerEntries, err := formatResolvedMCPServerURLEntries(c.MCP.ServerURLs, lookupEnv)
	if err != nil {
		return nil, err
	}
	if len(mcpServerEntries) > 0 {
		env["MCP_SERVER_URL"] = strings.Join(mcpServerEntries, "\n")
	}
	mcpCommandEntries, err := formatResolvedMCPCommandEntries(c.MCP.Commands, lookupEnv)
	if err != nil {
		return nil, err
	}
	if len(mcpCommandEntries) > 0 {
		env["MCP_COMMAND"] = strings.Join(mcpCommandEntries, "\n")
	}
	setString(env, "MCP_HTTP_PROXY", c.MCP.HTTPProxy)
	setString(env, "MCP_CLIENT_CERT", c.MCP.ClientCert)
	setString(env, "MCP_CLIENT_KEY", c.MCP.ClientKey)
	if len(c.MCP.ExtraHeaders) > 0 {
		extraHeaders, err := encodeExtraHeaderMap("mcp.extra_headers", c.MCP.ExtraHeaders)
		if err != nil {
			return nil, err
		}
		env["MCP_EXTRA_HEADERS"] = extraHeaders
	}
	if len(c.MCP.DiscoveryExtraHeaders) > 0 {
		discoveryExtraHeaders, err := encodeExtraHeaderMap("mcp.discovery_extra_headers", c.MCP.DiscoveryExtraHeaders)
		if err != nil {
			return nil, err
		}
		env["MCP_DISCOVERY_EXTRA_HEADERS"] = discoveryExtraHeaders
	}
	setString(env, "MCP_OAUTH_DISCOVERY", c.MCP.OAuthDiscovery)
	if c.MCP.OAuthTrustedOrigins != nil {
		// Validate each YAML element before encoding the environment list so a
		// newline inside one element cannot grant trust to additional origins.
		if err := validateFileOAuthTrustedOrigins(c.MCP.OAuthTrustedOrigins); err != nil {
			return nil, err
		}
		env["MCP_OAUTH_TRUSTED_ORIGINS"] = strings.Join(c.MCP.OAuthTrustedOrigins, "\n")
	}
	setString(env, "MCP_STARTUP_WAIT_TIMEOUT", c.MCP.StartupWaitTimeout)
	setString(env, "MCP_STDIO_FAILURE_POLICY", c.MCP.StdioFailurePolicy)
	setBool(env, "MCP_STDIO_SEND_INITIALIZED_NOTIFICATION", c.MCP.StdioSendInitializedNotification)
	setBool(env, "MCP_FORWARD_TRACE_CONTEXT", c.MCP.ForwardTraceContext)
	setString(env, "MCP_CONNECTION_MAX_TTL", c.MCP.ConnectionMaxTTL)
	setInt(env, "MCP_MAX_CONCURRENT_REQUESTS", c.MCP.MaxConcurrentRequests)

	setBool(env, "HARPOON_ALLOW_PLAINTEXT_HTTP", c.Harpoon.AllowPlaintextHTTP)
	if c.Harpoon.OAuthForwardOrigins != nil {
		// Validate before joining: one YAML element must never approve multiple
		// origins through the environment list's newline separator.
		if err := validateFileOAuthForwardOrigins(c.Harpoon.OAuthForwardOrigins); err != nil {
			return nil, err
		}
		env["HARPOON_OAUTH_FORWARD_ORIGINS"] = strings.Join(c.Harpoon.OAuthForwardOrigins, "\n")
	}
	setInt(env, "HARPOON_MAX_RESPONSE_BYTES", c.Harpoon.MaxResponseBytes)
	setInt(env, "HARPOON_MAX_REDIRECTS", c.Harpoon.MaxRedirects)
	setString(env, "HARPOON_HTTP_PROXY", c.Harpoon.HTTPProxy)
	if len(c.Harpoon.AdditionalTransports) > 0 {
		env["HARPOON_ADDITIONAL_TRANSPORTS"] = strings.Join(c.Harpoon.AdditionalTransports, ";")
	}
	setBool(env, "HARPOON_CAPTURE_PAYLOADS", c.Harpoon.PayloadCapture)
	if len(c.Harpoon.HostsIncludeSuffix) > 0 {
		env["HARPOON_HOSTS_INCLUDE_SUFFIX"] = strings.Join(c.Harpoon.HostsIncludeSuffix, ";")
	}
	if len(c.Harpoon.HostsIncludeRegex) > 0 {
		env["HARPOON_HOSTS_INCLUDE_REGEX"] = strings.Join(c.Harpoon.HostsIncludeRegex, ";")
	}
	setBool(env, "HARPOON_HOSTS_INCLUDE_LOOPBACK", c.Harpoon.HostsIncludeLoopback)
	setBool(env, "HARPOON_HOSTS_INCLUDE_PRIVATE", c.Harpoon.HostsIncludePrivateIP)

	setString(env, "PROXY_CHECK_INTERVAL", c.Proxy.CheckInterval)

	return env, nil
}

func validateFileOAuthTrustedOrigins(origins []string) error {
	for _, raw := range origins {
		if _, err := parseOAuthTrustedOrigin(raw); err != nil {
			return fmt.Errorf("mcp.oauth_trusted_origins: %w", err)
		}
	}
	return nil
}

func validateFileOAuthForwardOrigins(origins []string) error {
	for _, raw := range origins {
		if _, err := parseOAuthForwardOrigin(raw); err != nil {
			return fmt.Errorf("harpoon.oauth_forward_origins: %w", err)
		}
	}
	return nil
}

func setString(env map[string]string, key string, value *string) {
	if value != nil {
		env[key] = *value
	}
}

func setResolvedString(env map[string]string, key string, source string, value *string, lookupEnv func(string) (string, bool)) error {
	if value == nil {
		return nil
	}
	resolved, err := resolveConfigValueReference(source, *value, lookupEnv)
	if err != nil {
		return err
	}
	env[key] = resolved
	return nil
}

func setBool(env map[string]string, key string, value *bool) {
	if value != nil {
		env[key] = strconv.FormatBool(*value)
	}
}

func setInt(env map[string]string, key string, value *int) {
	if value != nil {
		env[key] = strconv.Itoa(*value)
	}
}

func resolveConfigSecretReference(source string, raw string, lookupEnv func(string) (string, bool)) (string, error) {
	return resolveConfigValueReference(source, raw, lookupEnv)
}

func resolveConfigValueReference(source string, raw string, lookupEnv func(string) (string, bool)) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%s cannot be empty", source)
	}
	lower := strings.ToLower(raw)

	switch {
	case strings.HasPrefix(lower, "env:"):
		name := strings.TrimSpace(raw[len("env:"):])
		if name == "" {
			return "", fmt.Errorf("invalid %s reference %q: environment variable name is required", source, raw)
		}
		value, ok := lookupEnv(name)
		if !ok {
			return "", fmt.Errorf("invalid %s reference %q: environment variable %q is not set", source, raw, name)
		}
		value = strings.TrimSpace(value)
		if value == "" {
			return "", fmt.Errorf("invalid %s reference %q: environment variable %q is empty", source, raw, name)
		}
		return value, nil
	case strings.HasPrefix(lower, "file:"):
		path := strings.TrimSpace(raw[len("file:"):])
		if path == "" {
			return "", fmt.Errorf("invalid %s reference %q: file path is required", source, raw)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("invalid %s reference %q: read file: %w", source, raw, err)
		}
		value := strings.TrimSpace(string(data))
		if value == "" {
			return "", fmt.Errorf("invalid %s reference %q: file is empty", source, raw)
		}
		return value, nil
	default:
		return raw, nil
	}
}

func formatMCPServerURLEntries(entries []fileMCPServerURL) ([]string, error) {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.URL) == "" {
			return nil, fmt.Errorf("mcp.server_urls entry requires url")
		}
		parts := []string{}
		if entry.Channel != nil && *entry.Channel != "" {
			parts = append(parts, "channel="+*entry.Channel)
		}
		parts = append(parts, "url="+entry.URL)
		if entry.UnixSocket != nil && *entry.UnixSocket != "" {
			parts = append(parts, "unix-socket="+*entry.UnixSocket)
		}
		if entry.HTTPProxy != nil && *entry.HTTPProxy != "" {
			parts = append(parts, "http-proxy="+*entry.HTTPProxy)
		}
		if entry.ClientCert != nil && *entry.ClientCert != "" {
			parts = append(parts, "client-cert="+*entry.ClientCert)
		}
		if entry.ClientKey != nil && *entry.ClientKey != "" {
			parts = append(parts, "client-key="+*entry.ClientKey)
		}
		out = append(out, strings.Join(parts, ","))
	}
	return out, nil
}

func formatResolvedMCPServerURLEntries(entries []fileMCPServerURL, lookupEnv func(string) (string, bool)) ([]string, error) {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.URL) == "" {
			return nil, fmt.Errorf("mcp.server_urls entry requires url")
		}
		urlValue, err := resolveConfigValueReference("mcp.server_urls.url", entry.URL, lookupEnv)
		if err != nil {
			return nil, err
		}
		parts := []string{}
		if entry.Channel != nil && *entry.Channel != "" {
			parts = append(parts, "channel="+*entry.Channel)
		}
		parts = append(parts, "url="+urlValue)
		if entry.UnixSocket != nil && *entry.UnixSocket != "" {
			socketPath, err := resolvePathReference("mcp.server_urls.unix_socket", *entry.UnixSocket, lookupEnv)
			if err != nil {
				return nil, err
			}
			parts = append(parts, "unix-socket="+socketPath)
		}
		if entry.HTTPProxy != nil && *entry.HTTPProxy != "" {
			parts = append(parts, "http-proxy="+*entry.HTTPProxy)
		}
		if entry.ClientCert != nil && *entry.ClientCert != "" {
			parts = append(parts, "client-cert="+*entry.ClientCert)
		}
		if entry.ClientKey != nil && *entry.ClientKey != "" {
			parts = append(parts, "client-key="+*entry.ClientKey)
		}
		out = append(out, strings.Join(parts, ","))
	}
	return out, nil
}

func formatMCPCommandEntries(entries []fileMCPCommand) ([]string, error) {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Command) == "" {
			return nil, fmt.Errorf("mcp.commands entry requires command")
		}
		parts := []string{}
		if entry.Channel != nil && *entry.Channel != "" {
			parts = append(parts, "channel="+*entry.Channel)
		}
		parts = append(parts, "command="+entry.Command)
		out = append(out, strings.Join(parts, ","))
	}
	return out, nil
}

func formatResolvedMCPCommandEntries(entries []fileMCPCommand, lookupEnv func(string) (string, bool)) ([]string, error) {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Command) == "" {
			return nil, fmt.Errorf("mcp.commands entry requires command")
		}
		commandValue, err := resolveConfigValueReference("mcp.commands.command", entry.Command, lookupEnv)
		if err != nil {
			return nil, err
		}
		parts := []string{}
		if entry.Channel != nil && *entry.Channel != "" {
			parts = append(parts, "channel="+*entry.Channel)
		}
		parts = append(parts, "command="+commandValue)
		out = append(out, strings.Join(parts, ","))
	}
	return out, nil
}

func validateFileHarpoonTarget(target fileHarpoonTarget, configVersion *int) error {
	if strings.TrimSpace(target.Label) == "" {
		return fmt.Errorf("harpoon.targets entry requires label")
	}
	if target.Template == nil {
		if target.URL == nil || strings.TrimSpace(*target.URL) == "" {
			return fmt.Errorf("harpoon.targets entry %q requires url or template", target.Label)
		}
		return nil
	}
	if configVersion == nil || *configVersion != 2 {
		return fmt.Errorf("harpoon.targets entry %q: template requires config_version: 2", target.Label)
	}
	if target.URL != nil || target.UnixSocket != nil {
		return fmt.Errorf("harpoon.targets entry %q: template cannot be combined with url or unix_socket", target.Label)
	}
	if target.Template.Version != 1 {
		return fmt.Errorf("harpoon.targets entry %q: template version must be 1", target.Label)
	}
	return nil
}

func resolveFileHarpoonTargets(targets []fileHarpoonTarget, lookupEnv func(string) (string, bool), allowPlaintext bool) ([]HarpoonTarget, error) {
	out := make([]HarpoonTarget, 0, len(targets))
	for _, target := range targets {
		label := strings.TrimSpace(target.Label)
		if !harpoonLabelPattern.MatchString(label) {
			return nil, fmt.Errorf("harpoon.targets label must match %s", harpoonLabelPattern.String())
		}
		resolved := HarpoonTarget{Label: label}
		if target.Description != nil {
			resolved.Description = *target.Description
		}
		if target.Template != nil {
			template := *target.Template
			headers, err := NormalizeExtraHeaders("harpoon.targets.template.headers", template.Headers)
			if err != nil {
				return nil, err
			}
			for name, value := range headers {
				headers[name], err = resolveHeaderValue("harpoon.targets.template.headers."+name, value, lookupEnv)
				if err != nil {
					return nil, err
				}
			}
			template.Headers, err = NormalizeExtraHeaders("harpoon.targets.template.headers", headers)
			if err != nil {
				return nil, err
			}
			resolved.Template = &template
			out = append(out, resolved)
			continue
		}
		targetURL, err := resolveConfigValueReference("harpoon.targets.url", *target.URL, lookupEnv)
		if err != nil {
			return nil, err
		}
		resolved.BaseURL, err = parseURL(targetURL)
		if err != nil {
			return nil, fmt.Errorf("invalid harpoon target url: %w", err)
		}
		if !allowPlaintext && !strings.EqualFold(resolved.BaseURL.Scheme, "https") {
			return nil, fmt.Errorf("harpoon.targets entry %q: https is required", label)
		}
		if target.UnixSocket != nil {
			socketPath, err := resolvePathReference("harpoon.targets.unix_socket", *target.UnixSocket, lookupEnv)
			if err != nil {
				return nil, err
			}
			resolved.UnixSocketPath = socketPath
		}
		out = append(out, resolved)
	}
	return out, nil
}
