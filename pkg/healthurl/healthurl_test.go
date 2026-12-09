package healthurl

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTCPHost(t *testing.T) {
	t.Parallel()

	require.Equal(t, "localhost", TCPHost("0.0.0.0", "0.0.0.0"))
	require.Equal(t, "localhost", TCPHost("::", "::"))
	require.Equal(t, "::1", TCPHost("admin.example", "::1"))
	require.Equal(t, "admin.example", TCPHost("admin.example", "192.0.2.1"))
	require.Equal(t, "192.0.2.1", TCPHost("", "192.0.2.1"))
}

func TestParseUnixBaseURL(t *testing.T) {
	t.Parallel()

	target, err := Parse(BuildUnixBaseURL("/tmp/tunnel-client-health.sock"))
	require.NoError(t, err)
	require.Equal(t, "http://localhost", target.RequestBaseURL)
	require.Equal(t, "/tmp/tunnel-client-health.sock", target.UnixSocketPath)
	require.Equal(t, target.BaseURL+"/healthz", target.URL("/healthz"))
	require.Equal(t, "http://localhost/healthz", target.RequestURL("/healthz"))
}

func TestParseTCPBaseURL(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	target, err := Parse(server.URL + "/healthz")
	require.NoError(t, err)
	client, err := target.HTTPClient(time.Second)
	require.NoError(t, err)

	resp, err := client.Get(target.RequestURL("/healthz"))
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
}
