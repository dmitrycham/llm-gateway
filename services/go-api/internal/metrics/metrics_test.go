package metrics_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
)

const (
	waitLimit = 5 * time.Second
	testRoute = "GET /items/{id}"
)

// scrape reads m through its /metrics handler, as Prometheus does.
func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d: %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("Content-Type = %q, want the Prometheus text format", ct)
	}
	return rec.Body.String()
}

func wantLines(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(out, line+"\n") {
			t.Errorf("/metrics lacks %q:\n%s", line, goAPILines(out))
		}
	}
}

// goAPILines keeps the failure messages short.
func goAPILines(out string) string {
	var b strings.Builder
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "go_api_") {
			b.WriteString(line)
		}
	}
	return b.String()
}

func fixedRoute(*http.Request) string { return testRoute }

func request(ctx context.Context, t *testing.T, method, target string) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(ctx, method, target, http.NoBody)
}

func TestRoutes(t *testing.T) {
	const messages = "/api/v1/sessions/{session_id}/messages"
	r := chi.NewRouter()
	noop := func(http.ResponseWriter, *http.Request) {}
	r.Get("/embed/{site_key}", noop)
	r.Get(messages, noop)
	r.Post(messages, noop)
	r.Get(messages+"/{message_id}", noop)
	route := metrics.Routes(r)

	cases := []struct {
		name, method, target, want string
	}{
		{"parameter", http.MethodGet, "/embed/demo-site", "GET /embed/{site_key}"},
		{"query is ignored", http.MethodGet, "/embed/demo?x=1", "GET /embed/{site_key}"},
		{"escaped slash in a parameter", http.MethodGet, "/embed/a%2Fb", "GET /embed/{site_key}"},
		{"get of two methods", http.MethodGet, "/api/v1/sessions/s1/messages", "GET " + messages},
		{"post of two methods", http.MethodPost, "/api/v1/sessions/s1/messages", "POST " + messages},
		{"two parameters", http.MethodGet, "/api/v1/sessions/s1/messages/m1", "GET " + messages + "/{message_id}"},
		{"unknown path", http.MethodGet, "/nope", metrics.RouteUnmatched},
		{"root", http.MethodGet, "/", metrics.RouteUnmatched},
		{"wrong method", http.MethodDelete, "/embed/demo", metrics.RouteUnmatched},
		{"head on a get route", http.MethodHead, "/embed/demo", metrics.RouteUnmatched},
		{"invented method", "BREW", "/embed/demo", metrics.RouteUnmatched},
		{"invented method on an unknown path", "BREW", "/nope", metrics.RouteUnmatched},
		{"trailing slash", http.MethodGet, "/embed/demo/", metrics.RouteUnmatched},
		{"a real slash is two segments", http.MethodGet, "/embed/a/b", metrics.RouteUnmatched},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := request(t.Context(), t, tc.method, tc.target)
			if got := route(req); got != tc.want {
				t.Errorf("route(%s %s) = %q, want %q", tc.method, tc.target, got, tc.want)
			}
		})
	}
}

// The label is unmatched exactly where chi answers 404 or 405.
func TestRoutesAgreesWithTheRouter(t *testing.T) {
	r := chi.NewRouter()
	r.Get("/embed/{site_key}", func(http.ResponseWriter, *http.Request) {})
	route := metrics.Routes(r)

	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost, "BREW"} {
		for _, target := range []string{"/embed/demo", "/embed/demo/", "/embed/", "/embed/a%2Fb", "/x"} {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, request(t.Context(), t, method, target))
			refused := rec.Code == http.StatusNotFound || rec.Code == http.StatusMethodNotAllowed
			got := route(request(t.Context(), t, method, target))
			if refused != (got == metrics.RouteUnmatched) {
				t.Errorf("%s %s: router answers %d, label is %q", method, target, rec.Code, got)
			}
		}
	}
}

func TestMiddlewareStatus(t *testing.T) {
	cases := []struct {
		name     string
		handler  http.HandlerFunc
		canceled bool
		want     string
	}{
		{"explicit status", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }, false, "418"},
		{"body without WriteHeader", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "x") }, false, "200"},
		{"implicit 200", func(http.ResponseWriter, *http.Request) {}, false, "200"},
		{"client gone without a response", func(http.ResponseWriter, *http.Request) {}, true, "499"},
		{"client gone after the response started", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}, true, "503"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := metrics.New()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				cancel()
			}
			m.Middleware(fixedRoute, tc.handler).ServeHTTP(httptest.NewRecorder(),
				request(ctx, t, http.MethodGet, "/items/1"))

			wantLines(t, scrape(t, m),
				`go_api_http_requests_total{route="GET /items/{id}",status="`+tc.want+`"} 1`,
				`go_api_http_request_duration_seconds_count{route="GET /items/{id}"} 1`,
				`go_api_http_requests_in_flight 0`,
			)
		})
	}
}

func TestMiddlewareCountsAbortedRequests(t *testing.T) {
	cases := []struct {
		name  string
		write bool
		value any
		want  string
	}{
		{"abort before a response", false, http.ErrAbortHandler, "499"},
		{"abort after a partial response", true, http.ErrAbortHandler, "200"},
		{"other panic without a recoverer", false, "boom", "499"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := metrics.New()
			h := m.Middleware(fixedRoute, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.write {
					_, _ = io.WriteString(w, "partial")
				}
				panic(tc.value)
			}))

			var recovered any
			func() {
				defer func() { recovered = recover() }()
				h.ServeHTTP(httptest.NewRecorder(), request(t.Context(), t, http.MethodGet, "/items/1"))
			}()

			if recovered != tc.value {
				t.Errorf("recovered %v, want the panic %v to go on", recovered, tc.value)
			}
			wantLines(t, scrape(t, m),
				`go_api_http_requests_total{route="GET /items/{id}",status="`+tc.want+`"} 1`,
				`go_api_http_request_duration_seconds_count{route="GET /items/{id}"} 1`,
				`go_api_http_requests_in_flight 0`,
			)
		})
	}
}

func TestMiddlewareSkipsOnlyHealthProbes(t *testing.T) {
	cases := []struct {
		path    string
		counted bool
	}{
		{"/health/live", false},
		{"/health/ready", false},
		{"/health/unknown", false},
		{"/healthz", true},
		{"/api/health/live", true},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			m := metrics.New()
			served := false
			m.Middleware(fixedRoute, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { served = true })).
				ServeHTTP(httptest.NewRecorder(), request(t.Context(), t, http.MethodGet, tc.path))

			if !served {
				t.Error("the handler did not run")
			}
			if got := strings.Contains(scrape(t, m), "go_api_http_requests_total{"); got != tc.counted {
				t.Errorf("counted = %v, want %v", got, tc.counted)
			}
		})
	}
}

func TestMiddlewareInFlight(t *testing.T) {
	const n = 3
	m := metrics.New()
	started, release := make(chan struct{}, n), make(chan struct{})
	h := m.Middleware(fixedRoute, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		started <- struct{}{}
		<-release
	}))

	var wg sync.WaitGroup
	for range n {
		req := request(t.Context(), t, http.MethodGet, "/items/1")
		wg.Go(func() { h.ServeHTTP(httptest.NewRecorder(), req) })
	}
	for range n {
		select {
		case <-started:
		case <-time.After(waitLimit):
			t.Fatal("timed out waiting for the handlers")
		}
	}
	wantLines(t, scrape(t, m), `go_api_http_requests_in_flight 3`)

	close(release)
	wg.Wait()
	wantLines(t, scrape(t, m),
		`go_api_http_requests_in_flight 0`,
		`go_api_http_requests_total{route="GET /items/{id}",status="200"} 3`,
	)
}

func TestMiddlewareKeepsFlush(t *testing.T) {
	m := metrics.New()
	rec := httptest.NewRecorder()
	m.Middleware(fixedRoute, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "data: 1\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush() = %v", err)
		}
	})).ServeHTTP(rec, request(t.Context(), t, http.MethodGet, "/items/1"))

	if !rec.Flushed {
		t.Error("the flush did not reach the underlying writer")
	}
}

func TestMetricFamilies(t *testing.T) {
	m := metrics.New()
	m.Middleware(fixedRoute, http.NotFoundHandler()).
		ServeHTTP(httptest.NewRecorder(), request(t.Context(), t, http.MethodGet, "/items/1"))
	out := scrape(t, m)

	wantLines(t, out,
		`# TYPE go_api_http_requests_total counter`,
		`# TYPE go_api_http_request_duration_seconds histogram`,
		`# TYPE go_api_http_requests_in_flight gauge`,
		`# TYPE go_goroutines gauge`,
	)
	for _, le := range []string{"0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "20", "30", "60", "+Inf"} {
		if !strings.Contains(out, `go_api_http_request_duration_seconds_bucket{route="GET /items/{id}",le="`+le+`"}`) {
			t.Errorf("no bucket le=%s", le)
		}
	}
	if n := strings.Count(out, "go_api_http_request_duration_seconds_bucket{"); n != 12 {
		t.Errorf("got %d buckets, want 12", n)
	}
	// The process collector reads /proc; CI runs on Linux.
	if runtime.GOOS == "linux" && !strings.Contains(out, "process_start_time_seconds") {
		t.Error("no process collector")
	}
}

// The gauge is there from the start, without labels, and follows the hook of the limiter.
func TestRateLimiterDegraded(t *testing.T) {
	m := metrics.New()
	wantLines(t, scrape(t, m), `# TYPE go_api_rate_limiter_degraded gauge`, `go_api_rate_limiter_degraded 0`)
	cases := []struct {
		name     string
		degraded bool
		want     string
	}{
		{"degraded", true, "1"},
		{"still degraded", true, "1"},
		{"recovered", false, "0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m.SetRateLimiterDegraded(tc.degraded)
			wantLines(t, scrape(t, m), "go_api_rate_limiter_degraded "+tc.want)
		})
	}
}

// Each Metrics has its own registry.
func TestNewIsIndependent(t *testing.T) {
	first, second := metrics.New(), metrics.New()
	first.Middleware(fixedRoute, http.NotFoundHandler()).
		ServeHTTP(httptest.NewRecorder(), request(t.Context(), t, http.MethodGet, "/items/1"))

	if strings.Contains(scrape(t, second), "go_api_http_requests_total{") {
		t.Error("the second registry counted the first one's request")
	}
}
