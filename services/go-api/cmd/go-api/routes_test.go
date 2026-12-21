package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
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
			routes, closeStore, err := buildRoutes(t.Context(), cfg, logger)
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
