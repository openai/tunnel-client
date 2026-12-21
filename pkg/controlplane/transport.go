package controlplane

import (
	"errors"
	"net/http"
	"os"

	"github.com/openai/tunnel-client/pkg/runtimeconfig"
	"github.com/openai/tunnel-client/pkg/tlsconfig"
	"github.com/openai/tunnel-client/pkg/transport"
)

// UnixSocketPath resolves the control-plane socket for transport setup and
// proxy detection. Integration environments may supply a socket implicitly.
func UnixSocketPath(cfg *runtimeconfig.ControlPlaneConfig, lookupEnv func(string) (string, bool)) string {
	if cfg.UnixSocketPath != "" || lookupEnv == nil {
		return cfg.UnixSocketPath
	}
	socketPath, _ := lookupEnv(runtimeconfig.ControlPlaneSocketEnv)
	return socketPath
}

// NewHTTPTransport builds the same control-plane network path for the runtime
// and diagnostics. It does not add request headers or fetch bearer tokens.
func NewHTTPTransport(cfg *runtimeconfig.ControlPlaneConfig, bundle *tlsconfig.Bundle) (http.RoundTripper, error) {
	if cfg == nil {
		return nil, errors.New("control-plane config is required")
	}
	base, err := transport.CloneDefaultWithBundle(bundle)
	if err != nil {
		return nil, err
	}
	base, err = transport.ApplyClientCertificate(base, cfg.ClientCertificate)
	if err != nil {
		return nil, err
	}
	base, err = transport.ApplyProxy(base, cfg.HTTPProxy)
	if err != nil {
		return nil, err
	}
	socketPath := UnixSocketPath(cfg, os.LookupEnv)
	base, err = transport.ApplyUnixSocketPath(base, socketPath)
	if err != nil {
		return nil, err
	}
	return transport.ApplyTLSPolicy(base, cfg.TLSPolicy, socketPath != "")
}
