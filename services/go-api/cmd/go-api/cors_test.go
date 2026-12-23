package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
)

const (
	corsAdminUI = "https://admin.example.org"
	// Nothing listens there, so every query fails at once.
	corsUnreachableDB = "postgres://app_service@127.0.0.1:1/x?connect_timeout=1"
)

// newPublic returns the public handler with the routes of buildRoutes, its metrics and its log.
func newPublic(t *testing.T, adminUI, database string, extra ...func(chi.Router),
) (http.Handler, *metrics.Metrics, *bytes.Buffer) {
	t.Helper()
	vars := map[string]string{
		"GO_API_REDIS_ADDR":      "invalid-address",
		"GO_API_DATABASE_URL":    database,
		"GO_API_ADMIN_UI_ORIGIN": adminUI,
	}
	cfg, err := config.Load(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	m := metrics.New()
	routes, closeStores, err := buildRoutes(t.Context(), cfg, m, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStores)
	log := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(log, nil))
	return publicHandler(cfg, m, logger, append(routes, extra...)...), m, log
}

func send(t *testing.T, h http.Handler, method, path, origin, requestMethod, body string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if requestMethod != "" {
		req.Header.Set("Access-Control-Request-Method", requestMethod)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Every answer of an admin route to the admin UI has the CORS headers.
func TestPublicHandlerCORS(t *testing.T) {
	panicRoute := func(r chi.Router) {
		r.Get("/api/v1/auth/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	}
	cases := []struct {
		name, database, method, path, body string
		status                             int
	}{
		{"session without a cookie", corsUnreachableDB, "GET", "/api/v1/auth/session", "", 401},
		{"bad login body", corsUnreachableDB, "POST", "/api/v1/auth/login", "{", 400},
		{"unknown admin path", corsUnreachableDB, "GET", "/api/v1/auth/nothing", "", 404},
		{"unknown workspace path", corsUnreachableDB, "GET", "/api/v1/workspaces/x/nothing", "", 404},
		{"wrong method", corsUnreachableDB, "GET", "/api/v1/auth/login", "", 405},
		{"panic", corsUnreachableDB, "GET", "/api/v1/auth/panic", "", 500},
		{"without a database", "", "GET", "/api/v1/auth/session", "", 503},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newPublic(t, corsAdminUI, tc.database, panicRoute)
			rec := send(t, h, tc.method, tc.path, corsAdminUI, "", tc.body)
			if rec.Code != tc.status {
				t.Fatalf("got %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			header := rec.Result().Header
			for name, want := range map[string]string{
				"Access-Control-Allow-Origin":      corsAdminUI,
				"Access-Control-Allow-Credentials": "true",
				"Access-Control-Expose-Headers":    "Retry-After, X-Request-ID",
				"Vary":                             "Origin",
			} {
				if got := header.Values(name); !slices.Equal(got, []string{want}) {
					t.Errorf("%s = %v, want [%s]", name, got, want)
				}
			}
			if header.Get("X-Request-ID") == "" {
				t.Error("no X-Request-ID")
			}
		})
	}
}

// Only the configured origin, on the admin routes, with the setting, gets CORS headers.
func TestPublicHandlerNoCORS(t *testing.T) {
	const evil = "https://evil.example"
	admin := []string{"Origin"}
	cases := []struct {
		name, adminUI, method, path, origin, requestMethod, body string
		status                                                   int
		want                                                     string
		vary                                                     []string
	}{
		{"foreign preflight", corsAdminUI, "OPTIONS", "/api/v1/auth/login", evil, "POST", "", 405, "", admin},
		{"foreign login", corsAdminUI, "POST", "/api/v1/auth/login", evil, "", "{", 403, "origin_not_allowed", admin},
		{"widget", corsAdminUI, "POST", "/api/v1/sites/demo/sessions", corsAdminUI, "", "{}", 0, "", nil},
		{"widget preflight", corsAdminUI, "OPTIONS", "/api/v1/sites/demo/sessions", corsAdminUI, "POST", "", 405, "", nil},
		{"embed", corsAdminUI, "GET", "/embed/demo", corsAdminUI, "", "", 0, "", nil},
		{"health", corsAdminUI, "GET", "/health/live", corsAdminUI, "", "", 200, "", nil},
		{"preflight without the setting", "", "OPTIONS", "/api/v1/auth/login", corsAdminUI, "POST", "", 405, "", nil},
		{"session without the setting", "", "GET", "/api/v1/auth/session", corsAdminUI, "", "", 401, "", nil},
		{"unknown path without the setting", "", "GET", "/api/v1/auth/nothing", corsAdminUI, "", "", 404, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _, _ := newPublic(t, tc.adminUI, corsUnreachableDB)
			rec := send(t, h, tc.method, tc.path, tc.origin, tc.requestMethod, tc.body)
			// Status 0: the answer depends on ai-service and the database, and only its headers matter.
			if tc.status != 0 && rec.Code != tc.status {
				t.Errorf("got %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("body = %s, want %s", rec.Body, tc.want)
			}
			header := rec.Result().Header
			for name := range header {
				if strings.HasPrefix(name, "Access-Control-") {
					t.Errorf("unexpected header %s: %v", name, header[name])
				}
			}
			if got := header.Values("Vary"); !slices.Equal(got, tc.vary) {
				t.Errorf("Vary = %v, want %v", got, tc.vary)
			}
		})
	}
}

// requestCounters returns the lines of the request counter and histogram in /metrics.
func requestCounters(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := send(t, m.Handler(), http.MethodGet, "/metrics", "", "", "")
	var lines strings.Builder
	for line := range strings.Lines(rec.Body.String()) {
		if strings.HasPrefix(line, "go_api_http_requests_total") ||
			strings.HasPrefix(line, "go_api_http_request_duration_seconds_count") {
			lines.WriteString(line)
		}
	}
	return lines.String()
}

// An answered preflight does no work: it is not logged or counted. A refused one is.
func TestPublicHandlerPreflightIsNotLoggedOrCounted(t *testing.T) {
	h, m, log := newPublic(t, corsAdminUI, corsUnreachableDB)

	rec := send(t, h, http.MethodOptions, "/api/v1/auth/login", corsAdminUI, "POST", "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("got %d, want 204", rec.Code)
	}
	if id := rec.Header().Get("X-Request-ID"); id != "" {
		t.Errorf("X-Request-ID = %q, want none", id)
	}
	if log.Len() != 0 {
		t.Errorf("the answered preflight was logged: %s", log)
	}
	if got := requestCounters(t, m); got != "" {
		t.Errorf("the answered preflight was counted: %s", got)
	}

	send(t, h, http.MethodOptions, "/api/v1/auth/login", "https://evil.example", "POST", "")
	if !strings.Contains(log.String(), `"status":405`) {
		t.Errorf("the refused preflight was not logged: %s", log)
	}
	if got := requestCounters(t, m); !strings.Contains(got, `status="405"`) {
		t.Errorf("the refused preflight was not counted: %q", got)
	}
}

// preflight sends the preflight of the login from corsAdminUI over a new connection to l.
func preflight(t *testing.T, l *pipeListener) (int, http.Header) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	if err := client.SetDeadline(time.Now().Add(waitLimit)); err != nil {
		t.Fatal(err)
	}
	select {
	case l.conns <- server:
	case <-time.After(waitLimit):
		t.Fatal("the connection was not accepted")
	}
	_, err := io.WriteString(client, "OPTIONS /api/v1/auth/login HTTP/1.1\r\nHost: go-api\r\n"+
		"Origin: "+corsAdminUI+"\r\nAccess-Control-Request-Method: POST\r\nConnection: close\r\n\r\n")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header
}

// run serves CORS on the public listener, and not on the internal one.
func TestRunWiresCORS(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })

	public, internal := newPipeListener(), newPipeListener()
	vars := map[string]string{
		"GO_API_ADMIN_UI_ORIGIN": corsAdminUI,
		"GO_API_HTTP_ADDR":       "127.0.0.1:1",
		"GO_API_INTERNAL_ADDR":   "127.0.0.1:2",
		"GO_API_REDIS_ADDR":      "invalid-address",
	}
	listen := func(_ context.Context, addr string) (net.Listener, error) {
		if addr == vars["GO_API_HTTP_ADDR"] {
			return public, nil
		}
		return internal, nil
	}
	sink := &logSink{listening: make(chan struct{})}
	runErr := make(chan error, 1)
	go func() { runErr <- run(func(k string) string { return vars[k] }, sink, listen) }()
	select {
	case <-sink.listening:
	case err := <-runErr:
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(waitLimit):
		t.Fatal("timed out waiting for the listening log line")
	}
	// Also after a t.Fatal: run must not outlive the test.
	defer func() {
		if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatalf("kill: %v", err)
		}
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("run() = %v, want nil", err)
			}
		case <-time.After(waitLimit):
			t.Error("run did not return after the signal")
		}
	}()

	status, header := preflight(t, public)
	if status != http.StatusNoContent || header.Get("Access-Control-Allow-Origin") != corsAdminUI {
		t.Errorf("public: %d %v, want 204 with the origin", status, header)
	}
	status, header = preflight(t, internal)
	if status != http.StatusNotFound || header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("internal: %d %v, want 404 without CORS", status, header)
	}
}
