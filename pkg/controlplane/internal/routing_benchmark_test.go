package internal

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openai/tunnel-client/pkg/config"
)

func benchmarkRoutingTokens() (string, string) {
	prefix := strings.Repeat("a", 56) + "." + strings.Repeat("b", 192) + "."
	return prefix + strings.Repeat("c", 86), prefix + strings.Repeat("d", 86)
}

func BenchmarkPollRouting(b *testing.B) {
	current, next := benchmarkRoutingTokens()
	for _, tc := range []struct{ name, token string }{
		{"Missing", ""},
		{"Unchanged", strings.Clone(current)},
		{"Refreshed", next},
		{"Malformed", next + ","},
	} {
		b.Run(tc.name, func(b *testing.B) {
			resp := &http.Response{Header: make(http.Header)}
			if tc.token != "" {
				resp.Header.Set(routingTestTokenHeader, tc.token)
			}
			var s pollRoutingState
			b.ReportAllocs()
			for b.Loop() {
				s.token = current
				s.complete(s.snapshot(), nil, resp, false)
			}
		})
	}

	b.Run("Concurrent", func(b *testing.B) {
		// Alternate hints so the workers keep competing to refresh one cache.
		responses := [2]*http.Response{
			{Header: http.Header{routingTestTokenHeader: {next}}},
			{Header: http.Header{routingTestTokenHeader: {current}}},
		}
		s := pollRoutingState{token: current}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				attempt := s.snapshot()
				s.complete(attempt, nil, responses[attempt.generation%2], false)
			}
		})
	})
}

func BenchmarkPollHTTP204(b *testing.B) {
	current, next := benchmarkRoutingTokens()
	for _, tc := range []struct{ name, token string }{
		{"Unchanged", current},
		{"Refreshed", next},
	} {
		b.Run(tc.name, func(b *testing.B) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(routingTestTokenHeader, tc.token)
				w.WriteHeader(http.StatusNoContent)
			}))
			b.Cleanup(server.Close)
			baseURL, err := url.Parse(server.URL)
			if err != nil {
				b.Fatal(err)
			}
			client, err := NewTunnelServiceClient(b.Context(), &config.ControlPlaneConfig{
				BaseURL: baseURL, TunnelID: "tunnel_0123456789abcdef", APIKey: "fixture-api-key",
			}, nil, newDiscardLogger(), &config.LoggingConfig{}, testMeterProvider)
			if err != nil {
				b.Fatal(err)
			}
			// Warm the loopback connection and transport before timing polls.
			for range 512 {
				if _, _, err := client.Poll(b.Context(), 25); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				client.routing.token = current
				if _, _, err := client.Poll(b.Context(), 25); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
