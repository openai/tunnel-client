package e2e_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/openai/tunnel-client/testsupport/mockmcpserver"
	"github.com/openai/tunnel-client/testsupport/mocktunnelservice"
)

func TestRuntimeClientReleaseGuidance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, upgrade, optIn, level, action string
		subject                             runtimeSubject
	}{
		{"required-default", "required", "", "ERROR", "continue", runtimeFullSubject()},
		{"recommended-with-flag", "recommended", "flag", "WARN", "continue", runtimeCustomerSubject()},
		{"required-with-flag", "required", "flag", "ERROR", "exit", runtimeFullSubject()},
		{"required-with-yaml", "required", "yaml", "ERROR", "exit", runtimeCloudflaredSubject()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var control *mocktunnelservice.MockTunnelService
			var mcp *mockmcpserver.MockMCPServer
			if tc.action == "exit" {
				control = mocktunnelservice.NewMockTunnelService(mocktunnelservice.WithTunnelID(runtimeArtifactTunnelID), mocktunnelservice.WithAPIKey(runtimeArtifactAPIKey))
				control.Start(t)
				mcp = mockmcpserver.NewMockMCPServer()
				mcp.Start(t)
			} else {
				control, mcp = newRuntimeArtifactMocks(t)
				// Deliver the scripted MCP work only after observing the guidance log.
				control.SetPollStatus(http.StatusServiceUnavailable)
			}
			release := `{"latest_stable":{"version":"1.0.0","released_at":"2026-10-10T00:00:00Z"},"current":{"version":"0.9.0","released_at":"2026-07-01T00:00:00Z"},"upgrade":"` + tc.upgrade + `"}`
			control.SetTunnelMetadata(`{"id":"` + runtimeArtifactTunnelID + `","client_release":` + release + `}`)
			profile, healthFile, _ := writeRuntimeCompatibilityProfileWithValues(t, control.BaseURL().String(), mcp.BaseURL().String(), runtimeArtifactTunnelID)
			args := []string{"run", "--config", profile, "--log.format", "json"}
			if tc.subject.name == "full" && tc.action == "continue" {
				// This case also checks release metadata on the admin status route.
				args = append(args, "--admin-ui.enabled")
			}
			switch tc.optIn {
			case "flag":
				args = append(args, "--control-plane.exit-on-required-upgrade")
			case "yaml":
				data, err := os.ReadFile(profile)
				require.NoError(t, err)
				updated := strings.Replace(string(data), "control_plane:\n", "control_plane:\n  exit_on_required_upgrade: true\n", 1)
				require.NoError(t, os.WriteFile(profile, []byte(updated), 0o600))
			}

			binary := buildRuntimeArtifact(t, tc.subject.packagePath, tc.subject.binaryName, tc.subject.flavor)
			proc := startRuntimeArtifact(t, binary, args...)
			message := "tunnel-client upgrade " + tc.upgrade
			if tc.action == "exit" {
				err, exited := proc.wait(runtimeArtifactSignalTimeout)
				require.True(t, exited, proc.output.String())
				exit, ok := errors.AsType[*exec.ExitError](err)
				require.True(t, ok, "expected exit 1, got %v", err)
				require.Equal(t, 1, exit.ExitCode())
				for _, request := range control.ReceivedHTTPRequests() {
					require.False(t, strings.HasSuffix(request.Path, "/poll"), "strict mode polled before exiting")
				}
			} else {
				waitForRuntimeArtifactOutput(t, proc, "release guidance", message)
				control.SetPollStatus(0)
				waitForRuntimeArtifactIdle(t, proc, control)
				assertRuntimeArtifactToolCall(t, control, mcp)
				url := waitForRuntimeArtifactHealthURL(t, proc, healthFile)
				client := &http.Client{Timeout: 2 * time.Second}
				status, body := runtimeArtifactResponse(t, client, url+"/metrics")
				require.Equal(t, http.StatusOK, status)
				require.Regexp(t, `(?m)^tunnel_client_upgrade_guidance_total\{[^}\n]*action="continue"[^}\n]*upgrade="`+tc.upgrade+`"[^}\n]*\} 1$`, body)
				if tc.subject.name == "full" {
					status, body := runtimeArtifactResponse(t, client, url+"/api/status")
					require.Equal(t, http.StatusOK, status, body)
					var snapshot struct {
						TunnelMetadata map[string]json.RawMessage `json:"tunnel_metadata"`
					}
					require.NoError(t, json.Unmarshal([]byte(body), &snapshot))
					require.JSONEq(t, release, string(snapshot.TunnelMetadata["client_release"]))
				}

			}
			for line := range strings.SplitSeq(proc.output.String(), "\n") {
				if strings.Contains(line, `"msg":"`+message+`"`) {
					require.Contains(t, line, `"level":"`+tc.level+`"`)
					require.Contains(t, line, `"upgrade":"`+tc.upgrade+`"`)
					require.Contains(t, line, `"action":"`+tc.action+`"`)
					return
				}
			}
			t.Fatalf("missing structured %q event in output:\n%s", message, proc.output.String())
		})
	}
}
