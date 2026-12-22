package server_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/health"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/widget"
)

func serveDirect(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), method, target, http.NoBody))
	return rec
}

func TestNewHandlerCountsRoutesWithoutPathValues(t *testing.T) {
	const siteKey = "sitekey-marker-123"
	m := metrics.New()
	h := server.NewHandler(discard, m,
		health.Routes(nil, nil),
		widget.New(nil, nil, nil, clientip.New(nil), widget.Config{}, discard).Routes)

	requests := []struct {
		method, target string
		route          string
	}{
		{http.MethodGet, "/embed/" + siteKey, "GET /embed/{site_key}"},
		{http.MethodPost, "/api/v1/sites/" + siteKey + "/sessions", "POST /api/v1/sites/{site_key}/sessions"},
		{http.MethodGet, "/nope/" + siteKey, metrics.RouteUnmatched},
		{http.MethodDelete, "/embed/" + siteKey, metrics.RouteUnmatched},
		{"BREWMARKER", "/embed/" + siteKey, metrics.RouteUnmatched},
		{http.MethodGet, "/metrics", metrics.RouteUnmatched},
	}
	codes := make([]int, len(requests))
	for i, r := range requests {
		codes[i] = serveDirect(t, h, r.method, r.target).Code
	}
	serveDirect(t, h, http.MethodGet, "/health/live")
	serveDirect(t, h, http.MethodGet, "/health/ready")

	if got := codes[len(codes)-1]; got != http.StatusNotFound {
		t.Errorf("public /metrics = %d, want 404", got)
	}
	out := serveDirect(t, server.NewInternalHandler(m), http.MethodGet, "/metrics").Body.String()
	for i, r := range requests {
		sample := `go_api_http_requests_total{route="` + r.route + `",status="` + strconv.Itoa(codes[i]) + `"}`
		if !strings.Contains(out, sample) {
			t.Errorf("%s %s: no sample %s", r.method, r.target, sample)
		}
	}
	for _, leak := range []string{siteKey, "BREWMARKER", "/health/", "/nope"} {
		if strings.Contains(out, leak) {
			t.Errorf("/metrics holds %q", leak)
		}
	}
}

// The status that the recoverer writes for a panic is the one that is counted.
func TestNewHandlerCountsRecoveredPanicAs500(t *testing.T) {
	m := metrics.New()
	h := server.NewHandler(discard, m, func(r chi.Router) {
		r.Get("/boom", func(http.ResponseWriter, *http.Request) { panic("boom") })
	})

	serveDirect(t, h, http.MethodGet, "/boom")

	out := serveDirect(t, server.NewInternalHandler(m), http.MethodGet, "/metrics").Body.String()
	if want := `go_api_http_requests_total{route="GET /boom",status="500"} 1`; !strings.Contains(out, want) {
		t.Errorf("/metrics lacks %s", want)
	}
}

func TestNewInternalHandler(t *testing.T) {
	cases := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/metrics", http.StatusOK},
		{http.MethodGet, "/health/live", http.StatusNotFound},
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "/metrics/x", http.StatusNotFound},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			spans := recordSpans(t)
			rec := serveDirect(t, server.NewInternalHandler(metrics.New()), tc.method, tc.path)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
			if n := len(spans.Ended()); n != 0 {
				t.Errorf("got %d spans, want none", n)
			}
		})
	}
	t.Run("text format", func(t *testing.T) {
		rec := serveDirect(t, server.NewInternalHandler(metrics.New()), http.MethodGet, "/metrics")
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
			t.Errorf("Content-Type = %q", ct)
		}
		if !strings.Contains(rec.Body.String(), "\ngo_goroutines ") {
			t.Error("no go_goroutines")
		}
	})
}

type running struct {
	public, internal *memListener
	cancel           context.CancelFunc
	err              chan error
}

// start runs RunWithInternal on two in-memory listeners and waits until both serve.
func start(t *testing.T, public http.Handler, m *metrics.Metrics, timeout time.Duration) running {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := running{public: newMemListener(), internal: newMemListener(), cancel: cancel, err: make(chan error, 1)}
	go func() {
		s.err <- server.RunWithInternal(ctx,
			server.New(public, discard), s.public,
			server.New(server.NewInternalHandler(m), discard), s.internal, timeout)
	}()
	if res := get(s.public.client(false), "/health/live"); res.err != nil {
		t.Fatalf("public listener: %v", res.err)
	}
	if res := get(s.internal.client(false), "/metrics"); res.err != nil || res.status != http.StatusOK {
		t.Fatalf("internal listener: status %d, err %v", res.status, res.err)
	}
	return s
}

func TestRunWithInternalStopsOnCancel(t *testing.T) {
	m := metrics.New()
	s := start(t, server.NewHandler(discard, m), m, waitLimit)

	s.cancel()

	if err := waitFor(t, s.err, "RunWithInternal to return"); err != nil {
		t.Errorf("RunWithInternal() = %v, want nil", err)
	}
	waitFor(t, s.public.done, "the public listener to close")
	waitFor(t, s.internal.done, "the internal listener to close")
}

// slowPublic is a public handler whose GET /slow blocks until release closes.
func slowPublic(m *metrics.Metrics, started, release chan struct{}) http.Handler {
	return server.NewHandler(discard, m, func(r chi.Router) {
		r.Get("/slow", func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			_, _ = io.WriteString(w, "done")
		})
	})
}

func TestRunWithInternalServesMetricsWhileDraining(t *testing.T) {
	m := metrics.New()
	started, release := make(chan struct{}), make(chan struct{})
	s := start(t, slowPublic(m, started, release), m, waitLimit)

	inflight := make(chan result, 1)
	go func() { inflight <- get(s.public.client(false), "/slow") }()
	waitFor(t, started, "the in-flight request to start")

	s.cancel()
	waitFor(t, s.public.done, "the public listener to close")

	res := get(s.internal.client(false), "/metrics")
	if res.err != nil || res.status != http.StatusOK ||
		!strings.Contains(res.body, "\ngo_api_http_requests_in_flight 1\n") {
		t.Errorf("scrape during the drain: status %d, err %v, want 200 with 1 in flight", res.status, res.err)
	}
	select {
	case err := <-s.err:
		t.Fatalf("returned before the drain ended: %v", err)
	default:
	}

	close(release)
	if res := waitFor(t, inflight, "the in-flight response"); res.err != nil || res.body != "done" {
		t.Errorf("in-flight request = %+v, want done", res)
	}
	if err := waitFor(t, s.err, "RunWithInternal to return"); err != nil {
		t.Errorf("RunWithInternal() = %v, want nil", err)
	}
	waitFor(t, s.internal.done, "the internal listener to close")
}

func TestRunWithInternalPublicDrainTimeout(t *testing.T) {
	m := metrics.New()
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	s := start(t, slowPublic(m, started, release), m, 50*time.Millisecond)
	go func() { get(s.public.client(false), "/slow") }()
	waitFor(t, started, "the in-flight request to start")

	s.cancel()

	err := waitFor(t, s.err, "RunWithInternal to return")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "public listener") {
		t.Errorf("RunWithInternal() = %v, want a deadline error of the public listener", err)
	}
	waitFor(t, s.internal.done, "the internal listener to close")
}

func TestRunWithInternalListenerFailure(t *testing.T) {
	cases := []struct {
		name           string
		internalFails  bool
		want, unwanted string
	}{
		{"public", false, "public listener", "internal listener"},
		{"internal", true, "internal listener", "public listener"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := metrics.New()
			s := start(t, server.NewHandler(discard, m), m, waitLimit)
			failing, other := s.public, s.internal
			if tc.internalFails {
				failing, other = s.internal, s.public
			}

			_ = failing.Close() // Accept now fails while the context is not done

			err := waitFor(t, s.err, "RunWithInternal to return")
			if !errors.Is(err, net.ErrClosed) {
				t.Fatalf("RunWithInternal() = %v, want net.ErrClosed", err)
			}
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.unwanted) {
				t.Errorf("error %q, want it to name only the %s", err, tc.want)
			}
			waitFor(t, other.done, "the other listener to close")
		})
	}
}
