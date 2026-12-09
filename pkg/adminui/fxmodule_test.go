package adminui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.uber.org/fx/fxtest"

	"github.com/openai/tunnel-client/pkg/config"
	tclog "github.com/openai/tunnel-client/pkg/log"
)

func TestRegisterRoutesProtectsCodexWritesFromCrossOriginPosts(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	err := registerRoutes(routeParams{
		AdminMux:      mux,
		Lifecycle:     fxtest.NewLifecycle(t),
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Buffer:        NewLogBufferWithCapacity(1),
		AdminUIConfig: &config.AdminUIConfig{},
	})
	if err != nil {
		t.Fatalf("register routes: %v", err)
	}

	crossOriginReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:9090/api/codex/thread/start",
		strings.NewReader(`{"cwd":"/tmp"}`),
	)
	crossOriginReq.RemoteAddr = "127.0.0.1:1234"
	crossOriginReq.Header.Set("Origin", "https://attacker.example")
	crossOriginResp := httptest.NewRecorder()

	mux.ServeHTTP(crossOriginResp, crossOriginReq)

	if crossOriginResp.Code != http.StatusForbidden {
		t.Fatalf("cross-origin status = %d, want %d", crossOriginResp.Code, http.StatusForbidden)
	}

	sameOriginReq := httptest.NewRequest(
		http.MethodPost,
		"http://127.0.0.1:9090/api/codex/thread/start",
		strings.NewReader(`{"cwd":"/tmp"}`),
	)
	sameOriginReq.RemoteAddr = "127.0.0.1:1234"
	sameOriginReq.Header.Set("Origin", "http://127.0.0.1:9090")
	sameOriginResp := httptest.NewRecorder()

	mux.ServeHTTP(sameOriginResp, sameOriginReq)

	if sameOriginResp.Code != http.StatusServiceUnavailable {
		t.Fatalf("same-origin status = %d, want %d", sameOriginResp.Code, http.StatusServiceUnavailable)
	}
}

func TestAdminUIRoutesPreserveRootAndIsolateMount(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		basePath string
	}{
		{name: "default"},
		{name: "mounted", basePath: "/tools/tunnel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux := newRouteTestMux(t, config.AdminUIConfig{BasePath: tc.basePath})
			for _, route := range []struct {
				path       string
				wantStatus int
			}{
				{path: tc.basePath + "/", wantStatus: http.StatusOK},
				{path: tc.basePath + "/ui", wantStatus: http.StatusOK},
				{path: tc.basePath + "/ui/", wantStatus: http.StatusOK},
				{path: tc.basePath + "/assets/", wantStatus: http.StatusOK},
				{path: tc.basePath + "/assets/app.js", wantStatus: http.StatusOK},
				{path: tc.basePath + "/assets/styles.css", wantStatus: http.StatusOK},
				{path: tc.basePath + "/api/status", wantStatus: http.StatusOK},
				{path: tc.basePath + "/api/logs?limit=1", wantStatus: http.StatusOK},
				{path: tc.basePath + "/favicon.ico", wantStatus: http.StatusNoContent},
				{path: tc.basePath + "/unknown", wantStatus: http.StatusNotFound},
			} {
				resp := serveRoute(mux, http.MethodGet, route.path, "127.0.0.1:1234", nil)
				if resp.Code != route.wantStatus {
					t.Errorf("GET %s status = %d, want %d", route.path, resp.Code, route.wantStatus)
				}
			}
			prefixes := []string{""}
			if tc.basePath != "" {
				prefixes = append(prefixes, tc.basePath)
			}
			for _, route := range []string{"/healthz", "/readyz", "/metrics"} {
				for _, prefix := range prefixes {
					resp := serveRoute(mux, http.MethodGet, prefix+route+"?detail=1", "127.0.0.1:1234", nil)
					if resp.Code != http.StatusOK || resp.Body.String() != "root:"+route+"?detail=1" {
						t.Errorf("GET %s%s did not retain root handler and query: %d %q", prefix, route, resp.Code, resp.Body.String())
					}
				}
			}
			for _, route := range []string{"/health", "/health/component", "/harpoon/mcp"} {
				resp := serveRoute(mux, http.MethodGet, route, "127.0.0.1:1234", nil)
				if resp.Code != http.StatusOK || resp.Body.String() != "root:"+route+"?" {
					t.Errorf("GET %s root handler changed: %d %q", route, resp.Code, resp.Body.String())
				}
				if tc.basePath != "" {
					resp = serveRoute(mux, http.MethodGet, tc.basePath+route, "127.0.0.1:1234", nil)
					if resp.Code != http.StatusNotFound {
						t.Errorf("GET %s%s status = %d, want no alias", tc.basePath, route, resp.Code)
					}
				}
			}
			if tc.basePath != "" {
				for _, route := range []string{"/", "/ui", "/assets/app.js", "/api/status", tc.basePath + "ish/ui"} {
					resp := serveRoute(mux, http.MethodGet, route, "127.0.0.1:1234", nil)
					if resp.Code != http.StatusNotFound {
						t.Errorf("GET %s status = %d, want no UI route outside mount", route, resp.Code)
					}
				}
			}
		})
	}
}

func TestAdminUIIndexRootsAndRelativeRedirects(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"", "/tools/tunnel"} {
		t.Run("base="+basePath, func(t *testing.T) {
			t.Parallel()
			mux := newRouteTestMux(t, config.AdminUIConfig{BasePath: basePath})
			for route, root := range map[string]string{"/": "./", "/ui": "./", "/ui/": "../", "/assets/": "../"} {
				resp := serveRoute(mux, http.MethodGet, basePath+route, "127.0.0.1:1234", nil)
				if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `name="admin-ui-root" content="`+root+`"`) {
					t.Errorf("GET %s%s did not render root %q: %d %q", basePath, route, root, resp.Code, resp.Body.String())
				}
				if strings.Contains(resp.Body.String(), "{{.AppRoot}}") {
					t.Errorf("GET %s%s exposed the index template", basePath, route)
				}
				if resp.Header().Get("Cache-Control") != "no-store, max-age=0" || resp.Header().Get("Content-Type") != "text/html; charset=utf-8" {
					t.Errorf("GET %s%s changed index headers: %v", basePath, route, resp.Header())
				}
			}
			redirects := []struct {
				path     string
				status   int
				location string
			}{
				{path: basePath + "/assets?view=ui", status: http.StatusTemporaryRedirect, location: "assets/?view=ui"},
				{path: basePath + "/assets?", status: http.StatusTemporaryRedirect, location: "assets/?"},
				{path: basePath + "/assets/index.html?view=ui", status: http.StatusMovedPermanently, location: "./?view=ui"},
			}
			if basePath != "" {
				redirects = append(redirects, struct {
					path     string
					status   int
					location string
				}{path: basePath + "?view=ui", status: http.StatusTemporaryRedirect, location: "tunnel/?view=ui"})
			}
			for _, redirect := range redirects {
				resp := serveRoute(mux, http.MethodGet, redirect.path, "127.0.0.1:1234", nil)
				if resp.Code != redirect.status || resp.Header().Get("Location") != redirect.location {
					t.Errorf("GET %s redirect = %d %q, want %d %q", redirect.path, resp.Code, resp.Header().Get("Location"), redirect.status, redirect.location)
				}
			}
		})
	}
}

func TestAdminUIPublicOriginPreservesNetworkGate(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"", "/tools/tunnel"} {
		for _, allowRemote := range []bool{false, true} {
			t.Run(fmt.Sprintf("base=%s/remote=%t", basePath, allowRemote), func(t *testing.T) {
				t.Parallel()
				mux := newRouteTestMux(t, config.AdminUIConfig{
					BasePath:     basePath,
					AllowRemote:  allowRemote,
					PublicOrigin: &url.URL{Scheme: "https", Host: "admin.example"},
				})
				for host, want := range map[string]int{
					"admin.example":    http.StatusOK,
					"operator.example": http.StatusForbidden,
				} {
					req := httptest.NewRequest(http.MethodGet, "http://"+host+basePath+"/api/status", nil)
					req.RemoteAddr = "127.0.0.1:1234"
					resp := httptest.NewRecorder()
					mux.ServeHTTP(resp, req)
					if resp.Code != want {
						t.Errorf("loopback Host %q status = %d, want %d", host, resp.Code, want)
					}
				}
				for _, tc := range []struct {
					name       string
					remoteAddr string
					origin     string
					fetchSite  string
					wantStatus int
				}{
					{name: "local public origin", remoteAddr: "127.0.0.1:1234", origin: "https://admin.example", wantStatus: http.StatusServiceUnavailable},
					{name: "local legacy origin", remoteAddr: "127.0.0.1:1234", origin: "http://127.0.0.1:9090", wantStatus: http.StatusServiceUnavailable},
					{name: "local wrong origin", remoteAddr: "127.0.0.1:1234", origin: "https://attacker.example", wantStatus: http.StatusForbidden},
					{name: "local cross site", remoteAddr: "127.0.0.1:1234", origin: "https://admin.example", fetchSite: "cross-site", wantStatus: http.StatusForbidden},
					{name: "local headerless", remoteAddr: "127.0.0.1:1234", wantStatus: http.StatusServiceUnavailable},
				} {
					headers := http.Header{"Origin": {tc.origin}, "Sec-Fetch-Site": {tc.fetchSite}}
					resp := serveRoute(mux, http.MethodPost, basePath+"/api/codex/thread/start", tc.remoteAddr, headers)
					if resp.Code != tc.wantStatus {
						t.Errorf("%s status = %d, want %d", tc.name, resp.Code, tc.wantStatus)
					}
				}
				headers := http.Header{
					"Origin":          {"https://admin.example"},
					"Forwarded":       {"for=127.0.0.1;proto=https;host=admin.example"},
					"X-Forwarded-For": {"127.0.0.1"},
				}
				wantUI, wantWrite := http.StatusForbidden, http.StatusForbidden
				if allowRemote {
					wantUI, wantWrite = http.StatusOK, http.StatusServiceUnavailable
				}
				resp := serveRoute(mux, http.MethodGet, basePath+"/ui", "192.0.2.1:1234", headers)
				if resp.Code != wantUI {
					t.Errorf("remote UI status = %d, want %d", resp.Code, wantUI)
				}
				req := httptest.NewRequest(http.MethodGet, "http://operator.example"+basePath+"/api/status", nil)
				req.RemoteAddr = "192.0.2.1:1234"
				resp = httptest.NewRecorder()
				mux.ServeHTTP(resp, req)
				if resp.Code != wantUI {
					t.Errorf("remote operator status = %d, want %d", resp.Code, wantUI)
				}
				resp = serveRoute(mux, http.MethodPost, basePath+"/api/codex/thread/start", "192.0.2.1:1234", headers)
				if resp.Code != wantWrite {
					t.Errorf("remote write status = %d, want %d", resp.Code, wantWrite)
				}
				resp = serveRoute(mux, http.MethodGet, "/healthz", "192.0.2.1:1234", headers)
				if resp.Code != http.StatusOK {
					t.Errorf("root health status = %d, want existing operational access", resp.Code)
				}
				if basePath != "" {
					resp = serveRoute(mux, http.MethodGet, basePath+"/healthz", "192.0.2.1:1234", headers)
					if resp.Code != wantUI {
						t.Errorf("mounted health status = %d, want UI access policy %d", resp.Code, wantUI)
					}
				}
			})
		}
	}
}

// The guard belongs on the mount. Even a plain handler added to the private
// mux must inherit the peer and Host checks before it can serve a response.
func TestAdminUIMountGuardsNewHandlers(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"", "/tools/tunnel"} {
		t.Run("base="+basePath, func(t *testing.T) {
			t.Parallel()
			shared, ui := http.NewServeMux(), http.NewServeMux()
			mountUI(shared, ui, basePath, false, nil)
			called := false
			ui.HandleFunc("/new", func(w http.ResponseWriter, _ *http.Request) {
				called = true
				w.WriteHeader(http.StatusNoContent)
			})
			for _, tc := range []struct {
				name, peer, host string
				want             int
			}{
				{"DNS rebinding", "127.0.0.1:1234", "untrusted.example", http.StatusForbidden},
				{"remote peer", "192.0.2.1:1234", "localhost", http.StatusForbidden},
				{"local browser", "127.0.0.1:1234", "localhost", http.StatusNoContent},
			} {
				called = false
				req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+basePath+"/new", nil)
				req.RemoteAddr = tc.peer
				req.Header.Set("Sec-Fetch-Site", "same-origin")
				resp := httptest.NewRecorder()
				shared.ServeHTTP(resp, req)
				if resp.Code != tc.want || called != (tc.want == http.StatusNoContent) {
					t.Errorf("%s: status = %d, handler called = %t, want status %d", tc.name, resp.Code, called, tc.want)
				}
			}
		})
	}
}

func TestAdminUIRejectsUntrustedHostBeforeServingReads(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"", "/tools/tunnel"} {
		t.Run("base="+basePath, func(t *testing.T) {
			t.Parallel()
			mux := newRouteTestMux(t, config.AdminUIConfig{BasePath: basePath})
			paths := []string{
				"/", "/ui", "/assets/app.js", "/api/status", "/api/system", "/api/oauth",
				"/api/logs", "/api/logs/export", "/api/logs/stream", "/api/log-level",
				"/api/harpoon/status", "/api/harpoon/targets", "/api/harpoon/calls",
				"/api/codex/status", "/api/codex/events", "/api/codex/events/stream",
			}
			if basePath != "" {
				paths = append(paths, "", "/healthz", "/readyz", "/metrics")
			}
			// A streaming handler must not block the test if the guard regresses.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			for _, path := range paths {
				req := httptest.NewRequest(http.MethodGet, "http://untrusted.example"+basePath+path, nil)
				if strings.HasSuffix(path, "/stream") {
					req = req.WithContext(ctx)
				}
				req.RemoteAddr = "127.0.0.1:1234"
				resp := httptest.NewRecorder()
				mux.ServeHTTP(resp, req)
				if resp.Code != http.StatusForbidden || resp.Flushed || resp.Header().Get("Location") != "" {
					t.Errorf("GET %s: want 403 before streaming or redirecting, got %d, flushed=%t, headers=%v", req.URL.Path, resp.Code, resp.Flushed, resp.Header())
				}
			}
		})
	}
}

func TestAdminUIProxyHosts(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"", "/tools/tunnel"} {
		t.Run("base="+basePath, func(t *testing.T) {
			t.Parallel()
			mux := newRouteTestMux(t, config.AdminUIConfig{
				BasePath:     basePath,
				PublicOrigin: &url.URL{Scheme: "https", Host: "admin.example:8443"},
			})
			paths := []string{"/ui", "/api/status"}
			if basePath != "" {
				paths = append(paths, "", "/healthz", "/readyz", "/metrics")
			}
			for _, tc := range []struct {
				host    string
				allowed bool
			}{
				{"admin.example:8443", true},
				{"localhost:9090", true},
				{"admin.example:9443", false},
				{"untrusted.example", false},
			} {
				for _, path := range paths {
					req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+basePath+path, nil)
					req.RemoteAddr = "127.0.0.1:1234"
					req.Header.Set("X-Forwarded-Host", "admin.example:8443")
					resp := httptest.NewRecorder()
					mux.ServeHTTP(resp, req)
					want := http.StatusForbidden
					if tc.allowed {
						want = http.StatusOK
						if path == "" {
							want = http.StatusTemporaryRedirect
						}
					}
					if resp.Code != want {
						t.Errorf("GET %s status = %d, want %d", req.URL, resp.Code, want)
					}
				}
			}
		})
	}
}

func TestAdminUILogLevelWriteChecksHostAndOrigin(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, host, origin, fetchSite string
		wantStatus                    int
		wantLevel                     slog.Level
	}{
		{"untrusted host", "untrusted.example", "", "", http.StatusForbidden, slog.LevelInfo},
		{"DNS rebinding", "untrusted.example", "http://untrusted.example", "same-origin", http.StatusForbidden, slog.LevelInfo},
		{"local client", "localhost:9090", "", "", http.StatusOK, slog.LevelDebug},
		{"CSRF origin", "localhost:9090", "https://untrusted.example", "", http.StatusForbidden, slog.LevelInfo},
		{"CSRF without origin", "localhost:9090", "", "cross-site", http.StatusForbidden, slog.LevelInfo},
		{"cross-site with public origin", "localhost:9090", "https://admin.example", "cross-site", http.StatusForbidden, slog.LevelInfo},
		{"local browser", "localhost:9090", "http://localhost:9090", "same-origin", http.StatusOK, slog.LevelDebug},
		{"proxy", "localhost:9090", "https://admin.example", "same-origin", http.StatusOK, slog.LevelDebug},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			controller, err := tclog.NewLevelController(&config.LoggingConfig{Level: slog.LevelInfo})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			if err := registerRoutes(routeParams{
				AdminMux:      mux,
				Lifecycle:     fxtest.NewLifecycle(t),
				Buffer:        NewLogBufferWithCapacity(1),
				LevelControl:  controller,
				AdminUIConfig: &config.AdminUIConfig{PublicOrigin: &url.URL{Scheme: "https", Host: "admin.example"}},
			}); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPut, "http://localhost:9090/api/log-level", strings.NewReader(`{"level":"debug"}`))
			req.RemoteAddr = "127.0.0.1:1234"
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.fetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
			}
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			mux.ServeHTTP(resp, req)
			if resp.Code != tc.wantStatus || controller.Level() != tc.wantLevel {
				t.Errorf("status and level = %d, %v, want %d, %v", resp.Code, controller.Level(), tc.wantStatus, tc.wantLevel)
			}
		})
	}
}

func TestAdminUIMountPreservesStreaming(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"", "/tools/tunnel"} {
		t.Run("base="+basePath, func(t *testing.T) {
			t.Parallel()
			adminMux, uiMux := http.NewServeMux(), http.NewServeMux()
			release := make(chan struct{})
			uiMux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
				flusher, ok := w.(http.Flusher)
				if !ok {
					t.Error("mounted response writer does not support streaming")
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: first\n\n")
				flusher.Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			mountUI(adminMux, uiMux, basePath, false, nil)
			server := httptest.NewServer(adminMux)
			t.Cleanup(server.Close)
			t.Cleanup(func() { close(release) })
			client := server.Client()
			client.Timeout = 2 * time.Second
			resp, err := client.Get(server.URL + basePath + "/stream")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			line, err := bufio.NewReader(resp.Body).ReadString('\n')
			if err != nil || line != "data: first\n" {
				t.Fatalf("streamed line = %q, error = %v", line, err)
			}
		})
	}
}

func TestAdminUILogStreamRouteUsesEventStream(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"", "/tools/tunnel"} {
		t.Run("base="+basePath, func(t *testing.T) {
			t.Parallel()
			mux := newRouteTestMux(t, config.AdminUIConfig{BasePath: basePath})
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090"+basePath+"/api/logs/stream", nil).WithContext(ctx)
			req.RemoteAddr = "127.0.0.1:1234"
			resp := httptest.NewRecorder()
			mux.ServeHTTP(resp, req)
			if resp.Header().Get("Content-Type") != "text/event-stream" {
				t.Fatalf("stream route returned content type %q", resp.Header().Get("Content-Type"))
			}
		})
	}
}

func TestRegisterRoutesRejectsInvalidManualBasePath(t *testing.T) {
	t.Parallel()

	for _, basePath := range []string{"/metrics", "/health/nested", "/tools/{rest...}", "//tools"} {
		t.Run(basePath, func(t *testing.T) {
			t.Parallel()
			err := registerRoutes(routeParams{
				AdminMux:      http.NewServeMux(),
				Lifecycle:     fxtest.NewLifecycle(t),
				Buffer:        NewLogBufferWithCapacity(1),
				AdminUIConfig: &config.AdminUIConfig{BasePath: basePath},
			})
			if err == nil {
				t.Fatal("invalid manually constructed base path was accepted")
			}
		})
	}
}

func TestRegisterRoutesRejectsInvalidManualPublicOrigin(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"https://admin.example/tools/tunnel", "ftp://admin.example:443"} {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			origin, err := url.Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			err = registerRoutes(routeParams{
				AdminMux:      http.NewServeMux(),
				Lifecycle:     fxtest.NewLifecycle(t),
				Buffer:        NewLogBufferWithCapacity(1),
				AdminUIConfig: &config.AdminUIConfig{PublicOrigin: origin},
			})
			if err == nil {
				t.Fatal("invalid manually constructed public origin was accepted")
			}
		})
	}
}

func newRouteTestMux(t *testing.T, cfg config.AdminUIConfig) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	for _, route := range []string{"/healthz", "/readyz", "/metrics", "/health", "/health/", "/harpoon/mcp"} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, "root:%s?%s", r.URL.Path, r.URL.RawQuery)
		})
	}
	if err := registerRoutes(routeParams{
		AdminMux:      mux,
		Lifecycle:     fxtest.NewLifecycle(t),
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Buffer:        NewLogBufferWithCapacity(1),
		AdminUIConfig: &cfg,
	}); err != nil {
		t.Fatalf("register routes: %v", err)
	}
	return mux
}

func serveRoute(mux *http.ServeMux, method, route, remoteAddr string, headers http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:9090"+route, strings.NewReader(`{}`))
	req.RemoteAddr = remoteAddr
	if headers != nil {
		req.Header = headers.Clone()
	}
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, req)
	return resp
}
