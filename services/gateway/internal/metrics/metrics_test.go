package metrics_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
)

const chatRoute = "POST /v1/chat/completions"

// gatewayFamilies are the six gateway metrics every scrape must show.
var gatewayFamilies = []string{
	"gateway_http_requests_total",
	"gateway_http_request_duration_seconds",
	"gateway_http_requests_in_flight",
	"gateway_upstream_attempts_total",
	"gateway_upstream_attempt_duration_seconds",
	"gateway_stream_time_to_first_chunk_seconds",
}

// promSample is one sample line of the Prometheus text format.
type promSample struct {
	name   string
	labels map[string]string
	value  float64
}

// scraped is one /metrics reply: the declared families and the sample lines.
type scraped struct {
	families map[string]bool
	samples  []promSample
}

// labelPair matches one name="value" pair; values may hold escaped quotes.
var labelPair = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\]|\\.)*)"`)

// scrape reads m through its /metrics handler, as Prometheus does, and parses the text
// format. Parsed by hand so the tests need no extra module in go.mod.
func scrape(t *testing.T, m *metrics.Metrics) scraped {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d; body %s", rec.Code, rec.Body)
	}
	out := scraped{families: map[string]bool{}}
	for line := range strings.Lines(rec.Body.String()) {
		line = strings.TrimSuffix(line, "\n")
		if rest, ok := strings.CutPrefix(line, "# TYPE "); ok {
			name, _, _ := strings.Cut(rest, " ")
			out.families[name] = true
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		if i < 0 {
			t.Fatalf("bad /metrics line %q", line)
		}
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			t.Fatalf("bad value in /metrics line %q: %v", line, err)
		}
		series := line[:i]
		ps := promSample{name: series, labels: map[string]string{}, value: v}
		if name, labels, ok := strings.Cut(series, "{"); ok {
			ps.name = name
			for _, kv := range labelPair.FindAllStringSubmatch(labels, -1) {
				ps.labels[kv[1]] = kv[2]
			}
		}
		out.samples = append(out.samples, ps)
	}
	return out
}

// sample returns the sample name whose labels are exactly labels, or nil.
func sample(s scraped, name string, labels map[string]string) *promSample {
	for i, ps := range s.samples {
		if ps.name == name && maps.Equal(ps.labels, labels) {
			return &s.samples[i]
		}
	}
	return nil
}

// series counts the samples of name.
func series(s scraped, name string) int {
	n := 0
	for _, ps := range s.samples {
		if ps.name == name {
			n++
		}
	}
	return n
}

// labelSets lists the label sets of the samples of name, for error messages.
func labelSets(s scraped, name string) []string {
	var out []string
	for _, ps := range s.samples {
		if ps.name == name {
			out = append(out, fmt.Sprint(ps.labels))
		}
	}
	return out
}

// counter returns the value of a counter sample; it fails the test when there is none.
func counter(t *testing.T, s scraped, name string, labels map[string]string) float64 {
	t.Helper()
	ps := sample(s, name, labels)
	if ps == nil {
		t.Fatalf("%s%v missing; have %v", name, labels, labelSets(s, name))
	}
	return ps.value
}

// histogram returns the sample count and sum of a histogram; it fails the test when
// there is none.
func histogram(t *testing.T, s scraped, name string, labels map[string]string) (count, sum float64) {
	t.Helper()
	return counter(t, s, name+"_count", labels), counter(t, s, name+"_sum", labels)
}

func gauge(t *testing.T, s scraped, name string) float64 {
	t.Helper()
	return counter(t, s, name, map[string]string{})
}

// chatMux routes only the chat pattern, as publicHandler does.
func chatMux(h http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(chatRoute, h)
	return mux
}

// serve runs one request through m.Middleware around a chat mux that serves h.
func serve(ctx context.Context, t *testing.T, m *metrics.Metrics, method, path string, h http.HandlerFunc) {
	t.Helper()
	mux := chatMux(h)
	rec := httptest.NewRecorder()
	m.Middleware(metrics.Routes(mux, chatRoute), mux).ServeHTTP(rec,
		httptest.NewRequestWithContext(ctx, method, path, http.NoBody))
}

// A scrape shows the six gateway metrics and the Go runtime and process collectors.
func TestNewExposesAllFamilies(t *testing.T) {
	m := metrics.New()
	serve(t.Context(), t, m, http.MethodPost, "/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	m.ObserveAttempt("default-chat", "mock", metrics.ResultSuccess, 250*time.Millisecond)
	m.ObserveTTFC("default-chat", "mock", 40*time.Millisecond)

	fams := scrape(t, m)
	for _, name := range gatewayFamilies {
		if !fams.families[name] {
			t.Errorf("family %s missing from /metrics", name)
		}
	}
	hasPrefix := func(prefix string) bool {
		for name := range fams.families {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		}
		return false
	}
	if !hasPrefix("go_") {
		t.Error("no go_ family: the Go runtime collector is not registered")
	}
	// The process collector reads /proc; on other systems it may export nothing.
	if runtime.GOOS == "linux" {
		if !hasPrefix("process_") {
			t.Error("no process_ family: the process collector is not registered")
		}
	} else {
		t.Logf("process_ check skipped on %s: the process collector needs /proc", runtime.GOOS)
	}

	attempt := map[string]string{"model": "default-chat", "adapter": "mock", "result": "success"}
	if got := counter(t, fams, "gateway_upstream_attempts_total", attempt); got != 1 {
		t.Errorf("gateway_upstream_attempts_total = %v, want 1", got)
	}
	if n, sum := histogram(t, fams, "gateway_upstream_attempt_duration_seconds", attempt); n != 1 || sum != 0.25 {
		t.Errorf("attempt duration count %v, sum %v; want 1 and 0.25", n, sum)
	}
	ttfc := map[string]string{"model": "default-chat", "adapter": "mock"}
	if n, sum := histogram(t, fams, "gateway_stream_time_to_first_chunk_seconds", ttfc); n != 1 || sum != 0.04 {
		t.Errorf("ttfc count %v, sum %v; want 1 and 0.04", n, sum)
	}
}

// Each Metrics has its own registry, so building two (one per test, or per server)
// does not panic on a duplicate registration, and they do not share values.
func TestNewIsIndependent(t *testing.T) {
	a, b := metrics.New(), metrics.New()
	a.ObserveAttempt("m", "mock", metrics.ResultSuccess, time.Second)
	labels := map[string]string{"model": "m", "adapter": "mock", "result": "success"}
	if s := sample(scrape(t, b), "gateway_upstream_attempts_total", labels); s != nil {
		t.Errorf("second Metrics sees the first one's attempt: %v", s)
	}
}

// A failed attempt is labelled with its usage error code.
func TestObserveAttemptResultLabel(t *testing.T) {
	m := metrics.New()
	m.ObserveAttempt("fast", "ollama", "timeout", time.Second)
	m.ObserveAttempt("fast", "ollama", "timeout", 2*time.Second)
	m.ObserveAttempt("fast", "ollama", metrics.ResultSuccess, time.Second)
	fams := scrape(t, m)
	timeout := map[string]string{"model": "fast", "adapter": "ollama", "result": "timeout"}
	if got := counter(t, fams, "gateway_upstream_attempts_total", timeout); got != 2 {
		t.Errorf("timeout attempts = %v, want 2", got)
	}
	if n, sum := histogram(t, fams, "gateway_upstream_attempt_duration_seconds", timeout); n != 2 || sum != 3 {
		t.Errorf("timeout duration count %v, sum %v; want 2 and 3", n, sum)
	}
	if metrics.ResultSuccess != "success" {
		t.Errorf("ResultSuccess = %q", metrics.ResultSuccess)
	}
}

func TestMiddlewareCountsStatus(t *testing.T) {
	cases := map[string]struct {
		method, path string
		handler      http.HandlerFunc
		route        string
		status       string
	}{
		"200 by Write": {
			method: http.MethodPost, path: "/v1/chat/completions",
			handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) },
			route:   chatRoute, status: "200",
		},
		"explicit 429": {
			method: http.MethodPost, path: "/v1/chat/completions",
			handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) },
			route:   chatRoute, status: "429",
		},
		// The first status wins, as on the wire.
		"Write, then a late WriteHeader": {
			method: http.MethodPost, path: "/v1/chat/completions",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("ok"))
				w.WriteHeader(http.StatusInternalServerError)
			},
			route: chatRoute, status: "200",
		},
		"two WriteHeader calls": {
			method: http.MethodPost, path: "/v1/chat/completions",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadGateway)
				w.WriteHeader(http.StatusOK)
			},
			route: chatRoute, status: "502",
		},
		// An informational reply is not the final status.
		"103, then 200": {
			method: http.MethodPost, path: "/v1/chat/completions",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusOK)
			},
			route: chatRoute, status: "200",
		},
		"103, then a body": {
			method: http.MethodPost, path: "/v1/chat/completions",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusEarlyHints)
				_, _ = w.Write([]byte("ok"))
			},
			route: chatRoute, status: "200",
		},
		// The mux answers these itself; the chat handler never runs.
		"unknown path is 404": {
			method: http.MethodGet, path: "/v1/models", route: metrics.RouteUnmatched, status: "404",
		},
		"wrong method is 405": {
			method: http.MethodGet, path: "/v1/chat/completions", route: metrics.RouteUnmatched, status: "405",
		},
		// Since Go 1.22 the mux reports the pattern the cleaned path matches for this
		// redirect: still one of the allowed labels, never the raw path.
		"unclean path is a redirect": {
			method: http.MethodPost, path: "/v1//chat/completions", route: chatRoute, status: "307",
		},
		"unclean path to an unknown route": {
			method: http.MethodPost, path: "/v1//models", route: metrics.RouteUnmatched, status: "307",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m := metrics.New()
			h := tc.handler
			if h == nil {
				h = func(http.ResponseWriter, *http.Request) { t.Error("chat handler ran") }
			}
			serve(t.Context(), t, m, tc.method, tc.path, h)

			fams := scrape(t, m)
			want := map[string]string{"route": tc.route, "status": tc.status, "stream": "false"}
			if got := counter(t, fams, "gateway_http_requests_total", want); got != 1 {
				t.Errorf("requests %v = %v, want 1", want, got)
			}
			if n := series(fams, "gateway_http_requests_total"); n != 1 {
				t.Errorf("request series = %v, want only %v", labelSets(fams, "gateway_http_requests_total"), want)
			}
			dur := map[string]string{"route": tc.route, "stream": "false"}
			if n, sum := histogram(t, fams, "gateway_http_request_duration_seconds", dur); n != 1 || sum < 0 {
				t.Errorf("duration count %v, sum %v; want one observation", n, sum)
			}
		})
	}
}

// Two requests on one route add up in one series, and different statuses stay apart.
func TestMiddlewareAccumulates(t *testing.T) {
	m := metrics.New()
	status := http.StatusOK
	h := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	serve(t.Context(), t, m, http.MethodPost, "/v1/chat/completions", h)
	serve(t.Context(), t, m, http.MethodPost, "/v1/chat/completions", h)
	status = http.StatusBadRequest
	serve(t.Context(), t, m, http.MethodPost, "/v1/chat/completions", h)

	fams := scrape(t, m)
	for code, want := range map[string]float64{"200": 2, "400": 1} {
		labels := map[string]string{"route": chatRoute, "status": code, "stream": "false"}
		if got := counter(t, fams, "gateway_http_requests_total", labels); got != want {
			t.Errorf("requests %v = %v, want %v", labels, got, want)
		}
	}
	if n, _ := histogram(t, fams, "gateway_http_request_duration_seconds",
		map[string]string{"route": chatRoute, "stream": "false"}); n != 3 {
		t.Errorf("duration count = %v, want 3", n)
	}
}

// A request that got no reply is a 200 for net/http, unless its client has left: then
// it is the 499 "client closed request".
func TestMiddlewareNothingWritten(t *testing.T) {
	cases := map[string]struct {
		cancel bool
		status string
	}{
		"client still there": {status: "200"},
		"client gone":        {cancel: true, status: "499"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m := metrics.New()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			serve(ctx, t, m, http.MethodPost, "/v1/chat/completions", func(_ http.ResponseWriter, r *http.Request) {
				if tc.cancel {
					cancel()
					<-r.Context().Done()
				}
			})
			labels := map[string]string{"route": chatRoute, "status": tc.status, "stream": "false"}
			if got := counter(t, scrape(t, m), "gateway_http_requests_total", labels); got != 1 {
				t.Errorf("requests %v = %v, want 1", labels, got)
			}
		})
	}
	if metrics.StatusClientGone != 499 {
		t.Errorf("StatusClientGone = %d, want 499", metrics.StatusClientGone)
	}
}

// A reply that was written keeps its status even when the client leaves afterwards.
func TestMiddlewareWrittenThenClientGone(t *testing.T) {
	m := metrics.New()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	serve(ctx, t, m, http.MethodPost, "/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
		cancel()
	})
	labels := map[string]string{"route": chatRoute, "status": "504", "stream": "false"}
	if got := counter(t, scrape(t, m), "gateway_http_requests_total", labels); got != 1 {
		t.Errorf("requests %v = %v, want 1", labels, got)
	}
}

func TestMarkStream(t *testing.T) {
	cases := map[string]struct {
		mark   bool
		stream string
	}{
		"marked":   {mark: true, stream: "true"},
		"unmarked": {stream: "false"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m := metrics.New()
			serve(t.Context(), t, m, http.MethodPost, "/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
				if tc.mark {
					metrics.MarkStream(r.Context())
				}
				w.WriteHeader(http.StatusOK)
			})
			fams := scrape(t, m)
			labels := map[string]string{"route": chatRoute, "status": "200", "stream": tc.stream}
			if got := counter(t, fams, "gateway_http_requests_total", labels); got != 1 {
				t.Errorf("requests %v = %v, want 1", labels, got)
			}
			if n, _ := histogram(t, fams, "gateway_http_request_duration_seconds",
				map[string]string{"route": chatRoute, "stream": tc.stream}); n != 1 {
				t.Errorf("duration count = %v, want 1", n)
			}
		})
	}
}

// Without Middleware there is nothing to mark; MarkStream must not panic.
func TestMarkStreamWithoutMiddleware(t *testing.T) {
	metrics.MarkStream(context.Background())
	metrics.MarkStream(t.Context())
}

func TestMiddlewareInFlight(t *testing.T) {
	m := metrics.New()
	if got := gauge(t, scrape(t, m), "gateway_http_requests_in_flight"); got != 0 {
		t.Errorf("in flight before = %v, want 0", got)
	}
	var during float64
	serve(t.Context(), t, m, http.MethodPost, "/v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		during = gauge(t, scrape(t, m), "gateway_http_requests_in_flight")
		w.WriteHeader(http.StatusOK)
	})
	if during != 1 {
		t.Errorf("in flight during the request = %v, want 1", during)
	}
	if got := gauge(t, scrape(t, m), "gateway_http_requests_in_flight"); got != 0 {
		t.Errorf("in flight after = %v, want 0", got)
	}
}

// A panicking handler still leaves the in-flight gauge at 0 (net/http recovers it).
func TestMiddlewareInFlightAfterPanic(t *testing.T) {
	m := metrics.New()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the handler's panic did not propagate")
			}
		}()
		serve(t.Context(), t, m, http.MethodPost, "/v1/chat/completions", func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		})
	}()
	if got := gauge(t, scrape(t, m), "gateway_http_requests_in_flight"); got != 0 {
		t.Errorf("in flight after a panic = %v, want 0", got)
	}
}

func TestRoutes(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(chatRoute, http.NotFoundHandler())
	// Registered on the mux but not allowed as a label.
	mux.Handle("GET /other", http.NotFoundHandler())
	route := metrics.Routes(mux, chatRoute)
	cases := map[string]struct {
		method, path string
		want         string
	}{
		"known pattern":            {http.MethodPost, "/v1/chat/completions", chatRoute},
		"unknown path":             {http.MethodPost, "/v1/models", metrics.RouteUnmatched},
		"wrong method":             {http.MethodGet, "/v1/chat/completions", metrics.RouteUnmatched},
		"pattern not in allowlist": {http.MethodGet, "/other", metrics.RouteUnmatched},
		// For a cleaned-path redirect, Go 1.22+ reports the pattern the clean path
		// matches, so the label is the allowed pattern, not the raw path.
		"double slash redirect":   {http.MethodPost, "/v1//chat/completions", chatRoute},
		"dot-dot redirect":        {http.MethodPost, "/v1/../v1/chat/completions", chatRoute},
		"dot-dot to unknown path": {http.MethodPost, "/v1/../x", metrics.RouteUnmatched},
		"double slash, unknown":   {http.MethodPost, "/v1//x//y", metrics.RouteUnmatched},
		"trailing slash":          {http.MethodPost, "/v1/chat/completions/", metrics.RouteUnmatched},
		"client-chosen path":      {http.MethodPost, "/" + strings.Repeat("a", 300), metrics.RouteUnmatched},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, http.NoBody)
			if got := route(req); got != tc.want {
				t.Errorf("route(%s %s) = %q, want %q", tc.method, tc.path, got, tc.want)
			}
		})
	}
}

// For a CONNECT trailing-slash redirect, mux.Handler returns the redirect path, which
// the client chose, as the pattern. Routes must not pass it through as a label.
func TestRoutesClientChosenRedirectPath(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(chatRoute, http.NotFoundHandler())
	mux.Handle("/{name}/", http.NotFoundHandler())
	route := metrics.Routes(mux, chatRoute)
	for _, path := range []string{"/abc", "/client-chosen-" + strings.Repeat("x", 50)} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodConnect, path, http.NoBody)
		if _, p := mux.Handler(req); p != path+"/" {
			t.Logf("mux.Handler pattern = %q; this Go version no longer returns the redirect path", p)
		}
		if got := route(req); got != metrics.RouteUnmatched {
			t.Errorf("route(CONNECT %s) = %q, want %q", path, got, metrics.RouteUnmatched)
		}
	}
}

// pipeListener is an in-memory net.Listener: each dial is one net.Pipe, so a real
// http.Server can be tested without binding a port.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// Through Middleware, http.NewResponseController still reaches the server's writer:
// SetWriteDeadline works and Flush sends the first line while the handler is still
// running. A real http.Server on an in-memory listener supports both.
func TestMiddlewareKeepsResponseController(t *testing.T) {
	m := metrics.New()
	type result struct{ deadlineErr, flushErr error }
	results := make(chan result, 1)
	release := make(chan struct{})
	mux := chatMux(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metrics.MarkStream(r.Context())
		rc := http.NewResponseController(w)
		var res result
		res.deadlineErr = rc.SetWriteDeadline(time.Now().Add(time.Minute))
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("first\n"))
		res.flushErr = rc.Flush()
		results <- res
		// Hold the response open: the client can only read "first" if Flush sent it.
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = w.Write([]byte("second\n"))
	}))
	srv := &http.Server{Handler: m.Middleware(metrics.Routes(mux, chatRoute), mux), ReadHeaderTimeout: time.Minute}
	ln := newPipeListener()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	tr := &http.Transport{DialContext: ln.dial}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = srv.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve: %v", err)
		}
	})

	// Bounds every client step: if Flush cannot reach the connection, no headers are
	// sent while the handler holds the response open, and Do would otherwise wait until
	// the go test timeout. The deadline also cancels the server request, so the handler
	// returns and the cleanup does not hang either.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://gateway/v1/chat/completions", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	res, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		// Report what the handler saw, without waiting for it.
		handler := "no report from the handler"
		select {
		case got := <-results:
			handler = fmt.Sprintf("SetWriteDeadline: %v, Flush: %v", got.deadlineErr, got.flushErr)
		default:
		}
		t.Fatalf("no response headers while the handler runs (%s): %v", handler, err)
	}
	defer res.Body.Close()
	var got result
	select {
	case got = <-results:
	case <-ctx.Done():
		t.Fatal("the handler did not report its SetWriteDeadline and Flush results")
	}
	if got.deadlineErr != nil {
		t.Errorf("SetWriteDeadline through Middleware: %v", got.deadlineErr)
	}
	if got.flushErr != nil {
		t.Errorf("Flush through Middleware: %v", got.flushErr)
	}
	br := bufio.NewReader(res.Body)
	line, err := br.ReadString('\n')
	if err != nil || line != "first\n" {
		t.Fatalf("first line = %q, %v; want it flushed while the handler runs", line, err)
	}
	close(release)
	if line, err := br.ReadString('\n'); err != nil || line != "second\n" {
		t.Errorf("second line = %q, %v", line, err)
	}
	_ = res.Body.Close()
	srvShutdown(t, srv)

	labels := map[string]string{"route": chatRoute, "status": "200", "stream": "true"}
	if got := counter(t, scrape(t, m), "gateway_http_requests_total", labels); got != 1 {
		t.Errorf("requests %v = %v, want 1", labels, got)
	}
}

// srvShutdown waits until the server's handlers have returned, so their metrics are in.
func srvShutdown(t *testing.T, srv *http.Server) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// Without Unwrap the controller would see only the wrapper; the recorder proves the
// wrapper forwards Flush to the writer underneath.
func TestMiddlewareFlushReachesRecorder(t *testing.T) {
	m := metrics.New()
	mux := chatMux(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("x"))
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("Flush: %v", err)
		}
	}))
	rec := httptest.NewRecorder()
	m.Middleware(metrics.Routes(mux, chatRoute), mux).ServeHTTP(rec,
		httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", http.NoBody))
	if !rec.Flushed {
		t.Error("the recorder was not flushed")
	}
}
