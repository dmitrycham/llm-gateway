package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
)

// routerWithoutRedis builds the routes of go-api with a Redis that cannot be dialed.
func routerWithoutRedis(t *testing.T, m *metrics.Metrics, vars map[string]string) http.Handler {
	t.Helper()
	vars["GO_API_REDIS_ADDR"] = "invalid-address"
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	routes, closeStores, err := buildRoutes(t.Context(), cfg, m, logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStores)
	return server.NewRouter(logger, routes...)
}

func post(t *testing.T, router http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body)))
	return rec
}

func gauge(t *testing.T, m *metrics.Metrics, want string) {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	if !strings.Contains(rec.Body.String(), "\ngo_api_rate_limiter_degraded "+want+"\n") {
		t.Errorf("go_api_rate_limiter_degraded is not %s", want)
	}
}

// Without Redis the login is limited in memory, with half of its limit, and the gauge says so. The
// limit is checked before the database is asked, so none is needed.
func TestBuildRoutesLimitsLoginsWithoutRedis(t *testing.T) {
	m := metrics.New()
	router := routerWithoutRedis(t, m, map[string]string{
		// Nothing listens there; no request gets to a query.
		"GO_API_DATABASE_URL": "postgres://app_service@127.0.0.1:1/x?connect_timeout=1",
	})
	gauge(t, m, "0")
	for i := range 10 {
		if rec := post(t, router, "/api/v1/auth/login", "{"); rec.Code != http.StatusBadRequest {
			t.Fatalf("attempt %d: %d %s", i+1, rec.Code, rec.Body)
		}
	}
	rec := post(t, router, "/api/v1/auth/login", "{")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), `"code":"rate_limited"`) {
		t.Errorf("got %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	gauge(t, m, "1")
}

// Needs PostgreSQL with the app migrations (scripts/test-db.sh). A session is created with the local
// limits, which are half of the settings.
func TestBuildRoutesCreatesSessionsWithoutRedis(t *testing.T) {
	dsn := os.Getenv("GO_API_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GO_API_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	workspace, site := uuid.New(), uuid.New()
	siteKey := "l-" + strings.ReplaceAll(site.String(), "-", "")
	t.Cleanup(func() {
		done := context.WithoutCancel(ctx)
		for _, sql := range []string{
			`DELETE FROM app.visitor_sessions WHERE workspace_id = $1`,
			`DELETE FROM app.sites WHERE workspace_id = $1`,
			`DELETE FROM app.workspaces WHERE id = $1`,
		} {
			if _, err := conn.Exec(done, sql, workspace); err != nil {
				t.Error(err)
			}
		}
		_ = conn.Close(done)
	})
	if _, err := conn.Exec(ctx, `INSERT INTO app.workspaces (id, name) VALUES ($1, 'limit-test')`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO app.sites (id, workspace_id, site_key) VALUES ($1, $2, $3)`,
		site, workspace, siteKey); err != nil {
		t.Fatal(err)
	}

	router := routerWithoutRedis(t, metrics.New(), map[string]string{
		"GO_API_DATABASE_URL":     dsn,
		"GO_API_AI_SERVICE_TOKEN": "t",
	})
	for i, want := range []int{201, 201, 429} {
		if rec := post(t, router, "/api/v1/sites/"+siteKey+"/sessions", ""); rec.Code != want {
			t.Fatalf("session %d: %d %s, want %d", i+1, rec.Code, rec.Body, want)
		}
	}
}
