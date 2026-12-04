package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
)

// drainEnv is the pair of servers run builds, each on an in-memory listener. The internal
// server has the production internalHandler, plus a test-only holdRoute that holds a
// request until the test releases it, like a hung scrape; the public one counts its
// requests in the same metrics.Metrics and holds each one until the test releases it,
// like a long chat request during the drain.
type drainEnv struct {
	internal, public             *http.Server
	internalLn, publicLn         *pipeListener
	internalServed, publicServed chan error
	internalClient, publicClient *http.Client
	shuttingDown                 *atomic.Bool
	postgresChecks               *atomic.Int32
	started                      chan struct{} // closed when the public request reaches its handler
	internalHeld                 chan struct{} // closed when a holdRoute request reaches its handler
	release                      func()        // lets held requests finish; safe to call twice
}

// holdRoute is served only by the test's internal server; production has no such route.
const holdRoute = "/test/hold"

func newDrainEnv(t *testing.T) *drainEnv {
	t.Helper()
	e := &drainEnv{
		internalLn:     newPipeListener(),
		publicLn:       newPipeListener(),
		internalServed: make(chan error, 1),
		publicServed:   make(chan error, 1),
		shuttingDown:   &atomic.Bool{},
		postgresChecks: &atomic.Int32{},
		started:        make(chan struct{}),
		internalHeld:   make(chan struct{}),
	}
	released := make(chan struct{})
	var releaseOnce, startOnce, holdOnce sync.Once
	e.release = func() { releaseOnce.Do(func() { close(released) }) }

	m := metrics.New()
	internalMux := http.NewServeMux()
	internalMux.HandleFunc("GET "+holdRoute, func(http.ResponseWriter, *http.Request) {
		holdOnce.Do(func() { close(e.internalHeld) })
		<-released
	})
	internalMux.Handle("/", internalHandler(func(context.Context) bool {
		e.postgresChecks.Add(1)
		return true
	}, m, e.shuttingDown.Load))
	e.internal = newServer(internalMux, slog.New(slog.DiscardHandler))

	mux := http.NewServeMux()
	mux.HandleFunc(chatRoute, func(w http.ResponseWriter, _ *http.Request) {
		startOnce.Do(func() { close(e.started) })
		<-released
		w.WriteHeader(http.StatusOK)
	})
	e.public = newServer(m.Middleware(metrics.Routes(mux, chatRoute), mux), slog.New(slog.DiscardHandler))

	go func() { e.internalServed <- e.internal.Serve(e.internalLn) }()
	go func() { e.publicServed <- e.public.Serve(e.publicLn) }()
	internalTr := &http.Transport{DialContext: e.internalLn.dial}
	publicTr := &http.Transport{DialContext: e.publicLn.dial}
	e.internalClient = &http.Client{Transport: internalTr}
	e.publicClient = &http.Client{Transport: publicTr}
	t.Cleanup(func() {
		// Runs first: a handler still held is let go, then everything is closed.
		e.release()
		internalTr.CloseIdleConnections()
		publicTr.CloseIdleConnections()
		_ = e.internal.Close()
		_ = e.public.Close()
	})
	return e
}

// startPublicRequest sends one chat request to the public server and waits until its
// handler holds it. The result arrives on the returned channel: the status, or -1 on a
// transport error.
func (e *drainEnv) startPublicRequest(t *testing.T) <-chan int {
	t.Helper()
	status := make(chan int, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://gateway/v1/chat/completions",
			http.NoBody)
		if err != nil {
			status <- -1
			return
		}
		resp, err := e.publicClient.Do(req)
		if err != nil {
			status <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	select {
	case <-e.started:
	case <-time.After(waitLimit):
		t.Fatal("the public request did not reach its handler")
	}
	return status
}

// startInternalHold sends GET holdRoute to the internal server and waits until its
// handler holds it. The result arrives on the returned channel: nil if a response came
// back, or the transport error.
func (e *drainEnv) startInternalHold(t *testing.T) <-chan error {
	t.Helper()
	result := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://gateway"+holdRoute, http.NoBody)
		if err != nil {
			result <- err
			return
		}
		resp, err := e.internalClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		result <- err
	}()
	select {
	case <-e.internalHeld:
	case <-time.After(waitLimit):
		t.Fatal("the internal request did not reach its handler")
	}
	return result
}

// getInternal sends GET path to the internal server and returns the status and body.
func (e *drainEnv) getInternal(t *testing.T, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://gateway"+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := e.internalClient.Do(req)
	if err != nil {
		t.Fatalf("internal GET %s during the drain: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("internal GET %s: read body: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

// beginShutdown does what run does on a signal: it sets the flag, then calls
// shutdownServers with the signal context, which is already done. It returns once the
// public listener has closed, so the drain has begun.
func (e *drainEnv) beginShutdown(t *testing.T, drain time.Duration) <-chan error {
	t.Helper()
	signalCtx, cancel := context.WithCancel(t.Context())
	cancel()
	e.shuttingDown.Store(true)
	done := make(chan error, 1)
	go func() {
		done <- shutdownServers(signalCtx, gatewayServers{internal: e.internal, public: e.public}, drain)
	}()
	select {
	case <-e.publicLn.done:
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not close the public listener")
	}
	return done
}

// waitServed checks that Serve returned http.ErrServerClosed.
func waitServed(t *testing.T, name string, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("%s Serve() = %v, want http.ErrServerClosed", name, err)
		}
	case <-time.After(waitLimit):
		t.Errorf("%s Serve did not return", name)
	}
}

// checkRefuses checks that the internal listener accepts no new connection.
func (e *drainEnv) checkRefuses(t *testing.T) {
	t.Helper()
	conn, err := e.internalLn.dial(t.Context(), "tcp", "gateway")
	if err == nil {
		_ = conn.Close()
		t.Error("the internal listener still accepts connections after shutdown")
	} else if !errors.Is(err, net.ErrClosed) {
		t.Errorf("internal dial = %v, want net.ErrClosed", err)
	}
}

// LGW-42: while the public listener drains a request, the internal listener keeps
// serving /metrics (with the drained request still in flight) and liveness, and
// readiness says shutting_down. The internal listener stops only after the drain.
func TestShutdownServersKeepsInternalDuringDrain(t *testing.T) {
	e := newDrainEnv(t)
	publicStatus := e.startPublicRequest(t)
	done := e.beginShutdown(t, waitLimit)

	if code, body := e.getInternal(t, "/metrics"); code != http.StatusOK {
		t.Errorf("/metrics during the drain: status = %d, want 200", code)
	} else {
		wantSample(t, strings.Split(body, "\n"), "gateway_http_requests_in_flight", "1")
	}
	if code, _ := e.getInternal(t, "/internal/health/live"); code != http.StatusOK {
		t.Errorf("live during the drain: status = %d, want 200", code)
	}
	code, body := e.getInternal(t, "/internal/health/ready")
	if code != http.StatusServiceUnavailable || body != `{"status":"shutting_down"}`+"\n" {
		t.Errorf("ready during the drain = %d %q, want 503 {\"status\":\"shutting_down\"}", code, body)
	}
	if n := e.postgresChecks.Load(); n != 0 {
		t.Errorf("postgres checks during the drain = %d, want 0", n)
	}

	// Still draining: neither shutdownServers nor the internal Serve may have returned.
	select {
	case err := <-done:
		t.Fatalf("shutdownServers returned %v before the public request finished", err)
	case err := <-e.internalServed:
		t.Fatalf("internal Serve returned %v before the public request finished", err)
	default:
	}

	e.release()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdownServers() = %v, want nil", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not return after the public request finished")
	}
	select {
	case got := <-publicStatus:
		if got != http.StatusOK {
			t.Errorf("drained public request status = %d, want 200", got)
		}
	case <-time.After(waitLimit):
		t.Error("the drained public request did not complete")
	}
	waitServed(t, "public", e.publicServed)
	waitServed(t, "internal", e.internalServed)
	e.checkRefuses(t)
}

// With nothing in flight, shutdownServers stops both servers at once.
func TestShutdownServersIdle(t *testing.T) {
	e := newDrainEnv(t)
	// One finished scrape leaves an idle keep-alive connection that Shutdown must close.
	if code, _ := e.getInternal(t, "/metrics"); code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", code)
	}
	done := e.beginShutdown(t, waitLimit)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdownServers() = %v, want nil", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not return")
	}
	waitServed(t, "public", e.publicServed)
	waitServed(t, "internal", e.internalServed)
	e.checkRefuses(t)
}

// A request that outlives the drain: shutdownServers gives up after drain, reports the
// public deadline, and closes both servers instead of waiting on the internal one. An
// internal request (a hung scrape) is held too, so a graceful internal Shutdown would
// wait out internalShutdownTimeout; shutdownServers must return before that and cut the
// internal request off as well.
func TestShutdownServersDrainTimeout(t *testing.T) {
	const drain = 20 * time.Millisecond
	e := newDrainEnv(t)
	publicStatus := e.startPublicRequest(t)
	internalResult := e.startInternalHold(t)
	start := time.Now()
	done := e.beginShutdown(t, drain)

	// A graceful internal Shutdown would return no earlier than drain +
	// internalShutdownTimeout after start, so internalShutdownTimeout after start is the
	// latest a close-both return may come; it leaves ample room for a slow -race run.
	limit := min(waitLimit, internalShutdownTimeout)
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("shutdownServers() = %v, want an error wrapping context.DeadlineExceeded", err)
		}
		if err == nil || !strings.Contains(err.Error(), "shutdown public") {
			t.Errorf("shutdownServers() = %v, want it to mention \"shutdown public\"", err)
		}
		if err != nil && strings.Contains(err.Error(), "shutdown internal") {
			t.Errorf("shutdownServers() = %v, want no graceful internal shutdown attempt", err)
		}
	case <-time.After(limit - time.Since(start)):
		t.Fatalf("shutdownServers did not return within %v of the shutdown start; "+
			"it waited on the internal server instead of closing it", limit)
	}
	waitServed(t, "public", e.publicServed)
	waitServed(t, "internal", e.internalServed)
	e.checkRefuses(t)
	// The held request was cut off: its connection is closed, so the client gets no reply.
	select {
	case got := <-publicStatus:
		if got != -1 {
			t.Errorf("cut-off public request status = %d, want a transport error", got)
		}
	case <-time.After(waitLimit):
		t.Error("the cut-off public request did not return")
	}
	// The held internal request was cut off too, not left to finish.
	select {
	case err := <-internalResult:
		if err == nil {
			t.Error("the held internal request got a reply, want its connection closed")
		}
	case <-time.After(waitLimit):
		t.Error("the held internal request did not return")
	}
}

// A request stuck on the internal listener (a hung scrape) past internalShutdownTimeout:
// the public drain succeeded, so the error names the internal shutdown, and both servers
// are closed. This waits out internalShutdownTimeout.
func TestShutdownServersInternalTimeout(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	held, released := make(chan struct{}), make(chan struct{})
	internal := newServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(held)
		<-released
	}), logger)
	public := newServer(http.NotFoundHandler(), logger)
	internalLn, publicLn := newPipeListener(), newPipeListener()
	internalServed, publicServed := make(chan error, 1), make(chan error, 1)
	go func() { internalServed <- internal.Serve(internalLn) }()
	go func() { publicServed <- public.Serve(publicLn) }()
	tr := &http.Transport{DialContext: internalLn.dial}
	t.Cleanup(func() {
		close(released)
		tr.CloseIdleConnections()
		_ = internal.Close()
		_ = public.Close()
	})

	scrape := make(chan error, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://gateway/metrics", http.NoBody)
		if err == nil {
			var resp *http.Response
			if resp, err = tr.RoundTrip(req); err == nil {
				_ = resp.Body.Close()
			}
		}
		scrape <- err
	}()
	select {
	case <-held:
	case <-time.After(waitLimit):
		t.Fatal("the internal request did not reach its handler")
	}

	signalCtx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- shutdownServers(signalCtx, gatewayServers{internal: internal, public: public}, waitLimit)
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("shutdownServers() = %v, want an error wrapping context.DeadlineExceeded", err)
		}
		if err == nil || !strings.Contains(err.Error(), "shutdown internal") {
			t.Errorf("shutdownServers() = %v, want it to mention \"shutdown internal\"", err)
		}
	case <-time.After(internalShutdownTimeout + waitLimit):
		t.Fatal("shutdownServers did not return after the internal shutdown timeout")
	}
	waitServed(t, "public", publicServed)
	waitServed(t, "internal", internalServed)
	select {
	case err := <-scrape:
		if err == nil {
			t.Error("the hung internal request got a reply, want its connection closed")
		}
	case <-time.After(waitLimit):
		t.Error("the hung internal request did not return")
	}
}
