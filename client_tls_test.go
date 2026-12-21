package tunnelclient

import (
	"crypto/tls"
	"testing"
)

func TestSDKTLSConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, global, scoped, warn, endpoint string
		wantMin, wantWarn                    uint16
		wantErr                              bool
	}{
		{name: "existing HTTP endpoint", endpoint: "http://localhost:8080"},
		{name: "audit only", warn: "1.3", wantWarn: tls.VersionTLS13},
		{name: "global", global: "1.3", wantMin: tls.VersionTLS13},
		{name: "raise minimum", global: "1.2", scoped: "1.3", wantMin: tls.VersionTLS13},
		{name: "lower minimum", global: "1.3", scoped: "1.2", wantErr: true},
		{name: "invalid minimum", scoped: "1.1", wantErr: true},
		{name: "invalid warning", warn: "unknown", wantErr: true},
		{name: "plaintext endpoint", endpoint: "http://localhost:8080", scoped: "1.3", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg, err := buildConfig(Config{
				TunnelID:                  "tunnel_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				APIKey:                    "synthetic-key",
				ControlPlaneBaseURL:       tc.endpoint,
				TLSMinVersion:             tc.global,
				ControlPlaneTLSMinVersion: tc.scoped,
				TLSWarnBelow:              tc.warn,
			})
			if tc.wantErr {
				if err == nil {
					t.Fatal("SDK accepted invalid TLS configuration")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			policy := cfg.ControlPlane.TLSPolicy
			if policy.MinVersion != tc.wantMin || policy.WarnBelow != tc.wantWarn {
				t.Fatalf("unexpected SDK control-plane TLS policy: %+v", policy)
			}
		})
	}
}
