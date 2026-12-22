package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
)

// Without the database or the ai-service settings go-api still starts, and the widget routes
// answer 503.
func TestBuildRoutesWithoutSettings(t *testing.T) {
	cases := []struct {
		name string
		vars map[string]string
	}{
		{"nothing", map[string]string{}},
		{"token only", map[string]string{"GO_API_AI_SERVICE_TOKEN": "t"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// An address that cannot be dialed: the check of Redis fails at once.
			tc.vars["GO_API_REDIS_ADDR"] = "invalid-address"
			cfg, err := config.Load(func(k string) string { return tc.vars[k] })
			if err != nil {
				t.Fatal(err)
			}
			logger := slog.New(slog.DiscardHandler)
			routes, closeStore, err := buildRoutes(t.Context(), cfg, metrics.New(), logger)
			if err != nil {
				t.Fatal(err)
			}
			defer closeStore()
			router := server.NewRouter(logger, routes...)
			call := func(method, path string) (int, string) {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody))
				return rec.Code, rec.Body.String()
			}
			code, body := call(http.MethodPost, "/api/v1/sites/demo/sessions")
			if code != 503 || !strings.Contains(body, `"code":"dependency_unavailable"`) ||
				!strings.Contains(body, `"dependency":"postgres"`) {
				t.Errorf("session: %d %s", code, body)
			}
			code, body = call(http.MethodGet, "/health/ready")
			if code != 503 || !strings.Contains(body, `"postgres":"fail"`) {
				t.Errorf("ready: %d %s", code, body)
			}
			if code, _ := call(http.MethodGet, "/health/live"); code != 200 {
				t.Errorf("live: %d", code)
			}
		})
	}
}

// The admin routes need only PostgreSQL: not ai-service.
func TestBuildRoutesAdmin(t *testing.T) {
	const adminUI = "https://admin.example.org"
	// Nothing listens there, so every query fails at once.
	const unreachable = "postgres://app_service@127.0.0.1:1/x?connect_timeout=1"
	cases := []struct {
		name           string
		database       string
		method, path   string
		cookie, origin string
		body           string
		status         int
		want           string
	}{
		{
			name: "upload without a database", method: "POST",
			path:   "/api/v1/workspaces/0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a/documents",
			status: 503, want: `"dependency":"postgres"`,
		},
		{
			name: "upload without a cookie", database: unreachable, method: "POST",
			path:   "/api/v1/workspaces/0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a/documents",
			status: 401, want: `"code":"unauthenticated"`,
		},
		{
			name: "login without a database", method: "POST", path: "/api/v1/auth/login",
			status: 503, want: `"dependency":"postgres"`,
		},
		{
			name: "session without a database", method: "GET", path: "/api/v1/auth/session",
			status: 503, want: `"dependency":"postgres"`,
		},
		{
			name: "logout without a database", method: "POST", path: "/api/v1/auth/logout",
			status: 503, want: `"dependency":"postgres"`,
		},
		{
			name: "no cookie", database: unreachable, method: "GET", path: "/api/v1/auth/session",
			status: 401, want: `"code":"unauthenticated"`,
		},
		{
			name: "database down", database: unreachable, method: "GET", path: "/api/v1/auth/session",
			cookie: "x", status: 503, want: `"retryable":true`,
		},
		{
			name: "login with the database down", database: unreachable, method: "POST", path: "/api/v1/auth/login",
			body: `{"email":"a@example.org","password":"p"}`, status: 503, want: `"retryable":true`,
		},
		{
			name: "admin UI origin", database: unreachable, method: "POST", path: "/api/v1/auth/login",
			origin: adminUI, body: "{", status: 400, want: `"code":"invalid_request"`,
		},
		{
			name: "foreign origin", database: unreachable, method: "POST", path: "/api/v1/auth/login",
			origin: "https://evil.example", body: "{", status: 403, want: `"code":"origin_not_allowed"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{
				"GO_API_REDIS_ADDR":      "invalid-address",
				"GO_API_DATABASE_URL":    tc.database,
				"GO_API_ADMIN_UI_ORIGIN": adminUI,
			}
			cfg, err := config.Load(func(k string) string { return vars[k] })
			if err != nil {
				t.Fatal(err)
			}
			logger := slog.New(slog.DiscardHandler)
			routes, closeStore, err := buildRoutes(t.Context(), cfg, metrics.New(), logger)
			if err != nil {
				t.Fatal(err)
			}
			defer closeStore()
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "admin_session", Value: tc.cookie, Secure: true, HttpOnly: true})
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			server.NewRouter(logger, routes...).ServeHTTP(rec, req)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("got %d %s, want %d with %s", rec.Code, rec.Body, tc.status, tc.want)
			}
		})
	}
}

// A followed redirect would send the question a second time.
func TestAIServiceClientDoesNotFollowRedirects(t *testing.T) {
	client := newAIServiceHTTPClient()
	if client.Timeout != 0 {
		t.Errorf("Timeout = %s, want none", client.Timeout)
	}
	if client.CheckRedirect == nil {
		t.Fatal("redirects are followed")
	}
	if err := client.CheckRedirect(nil, nil); err != http.ErrUseLastResponse { //nolint:errorlint // the exact value
		t.Errorf("CheckRedirect = %v", err)
	}
}
