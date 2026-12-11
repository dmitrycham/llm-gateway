package main

import (
	"bufio"
	"context"
	"encoding/json"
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

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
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

// noPause is the pause of the tests that start the drain at once.
func noPause() {}

// heldPause is a pause the test controls: entered is closed once shutdownServers calls
// it, and it returns only when the test calls end (safe to call twice; also called on
// cleanup, so a failed test does not leave shutdownServers blocked).
type heldPause struct {
	entered, ended chan struct{}
	enterOnce      sync.Once
	end            func()
}

func newHeldPause(t *testing.T) *heldPause {
	t.Helper()
	p := &heldPause{entered: make(chan struct{}), ended: make(chan struct{})}
	var endOnce sync.Once
	p.end = func() { endOnce.Do(func() { close(p.ended) }) }
	t.Cleanup(p.end)
	return p
}

// pause is the func passed to shutdownServers.
func (p *heldPause) pause() {
	p.enterOnce.Do(func() { close(p.entered) })
	<-p.ended
}

// waitEntered waits until shutdownServers has called the pause.
func (p *heldPause) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-p.entered:
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not call the pause")
	}
}

// startShutdown does what run does on a signal: it sets the flag, then calls
// shutdownServers with the signal context, which is already done, and returns at once.
// shutdownServers returns its result on the channel.
func (e *drainEnv) startShutdown(t *testing.T, pause func(), drain time.Duration) <-chan error {
	t.Helper()
	signalCtx, cancel := context.WithCancel(t.Context())
	cancel()
	e.shuttingDown.Store(true)
	done := make(chan error, 1)
	go func() {
		done <- shutdownServers(signalCtx, gatewayServers{internal: e.internal, public: e.public}, pause, drain)
	}()
	return done
}

// beginShutdown starts the shutdown with no pause and returns once the public listener
// has closed, so the drain has begun.
func (e *drainEnv) beginShutdown(t *testing.T, drain time.Duration) <-chan error {
	t.Helper()
	done := e.startShutdown(t, noPause, drain)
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
	checkListenerRefuses(t, "internal", e.internalLn)
}

// checkListenerRefuses checks that ln accepts no new connection. Call it only after Serve
// on ln has returned: a dial racing the listener close could still be accepted.
func checkListenerRefuses(t *testing.T, name string, ln *pipeListener) {
	t.Helper()
	conn, err := ln.dial(t.Context(), "tcp", "gateway")
	if err == nil {
		_ = conn.Close()
		t.Errorf("the %s listener still accepts connections after shutdown", name)
	} else if !errors.Is(err, net.ErrClosed) {
		t.Errorf("%s dial = %v, want net.ErrClosed", name, err)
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
		done <- shutdownServers(signalCtx, gatewayServers{internal: internal, public: public}, noPause, waitLimit)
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

// LGW-45: during the pause readiness already fails, but both listeners still accept and
// serve, so a client routed to the pod before it leaves the Service endpoints is not
// refused. shutdownServers waits for the pause to return; only then does the public
// listener close. The test holds the pause itself, so no timing is involved.
func TestShutdownServersPauseKeepsServing(t *testing.T) {
	e := newDrainEnv(t)
	e.release() // the public handler answers at once
	p := newHeldPause(t)
	done := e.startShutdown(t, p.pause, waitLimit)
	p.waitEntered(t)

	code, body := e.getInternal(t, "/internal/health/ready")
	if code != http.StatusServiceUnavailable || body != `{"status":"shutting_down"}`+"\n" {
		t.Errorf("ready during the pause = %d %q, want 503 {\"status\":\"shutting_down\"}", code, body)
	}
	// The public client has no connection yet, so this request dials a new one.
	select {
	case got := <-e.startPublicRequest(t):
		if got != http.StatusOK {
			t.Errorf("public request made during the pause: status = %d, want 200", got)
		}
	case <-time.After(waitLimit):
		t.Fatal("the public request made during the pause did not complete")
	}
	// Still in the pause: nothing may have closed or returned yet.
	select {
	case err := <-done:
		t.Fatalf("shutdownServers returned %v before the pause returned", err)
	case <-e.publicLn.done:
		t.Fatal("the public listener closed before the pause returned")
	case <-e.internalLn.done:
		t.Fatal("the internal listener closed during the pause")
	default:
	}

	p.end()
	select {
	case <-e.publicLn.done:
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not close the public listener after the pause")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdownServers() = %v, want nil", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not return after the pause")
	}
	waitServed(t, "public", e.publicServed)
	waitServed(t, "internal", e.internalServed)
	checkListenerRefuses(t, "public", e.publicLn)
	e.checkRefuses(t)
}

// A request already in flight when the shutdown starts is not cut off by the pause: it
// is drained after the pause like without one, and gets its reply.
func TestShutdownServersPauseThenDrain(t *testing.T) {
	e := newDrainEnv(t)
	publicStatus := e.startPublicRequest(t)
	p := newHeldPause(t)
	done := e.startShutdown(t, p.pause, waitLimit)
	p.waitEntered(t)
	select {
	case <-e.publicLn.done:
		t.Fatal("the public listener closed before the pause returned")
	default:
	}

	p.end()
	select {
	case <-e.publicLn.done:
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not close the public listener after the pause")
	}
	// Draining: the held request keeps shutdownServers and the internal server going.
	select {
	case err := <-done:
		t.Fatalf("shutdownServers returned %v before the public request finished", err)
	case err := <-e.internalServed:
		t.Fatalf("internal Serve returned %v before the public request finished", err)
	case got := <-publicStatus:
		t.Fatalf("the held public request returned %d before it was released", got)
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

// The drain deadline starts when the pause returns, not when shutdownServers is called:
// a request that outlives the drain makes shutdownServers give up no earlier than drain
// after the pause returned. The pause lasts longer than the drain (it waits on a timer,
// like run's time.Sleep), so a deadline taken before the pause would already have passed
// when the pause returns, and shutdownServers would give up at once. Only lower bounds
// on time are checked.
func TestShutdownServersDrainStartsAfterPause(t *testing.T) {
	const pauseFor, drain = 200 * time.Millisecond, 100 * time.Millisecond
	e := newDrainEnv(t)
	publicStatus := e.startPublicRequest(t)
	pauseEnded := make(chan time.Time, 1)
	pause := func() {
		<-time.After(pauseFor)
		pauseEnded <- time.Now()
	}
	done := e.startShutdown(t, pause, drain)

	select {
	case err := <-done:
		returned := time.Now()
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "shutdown public") {
			t.Errorf("shutdownServers() = %v, want a \"shutdown public\" error wrapping context.DeadlineExceeded", err)
		}
		select {
		case ended := <-pauseEnded:
			if d := returned.Sub(ended); d < drain {
				t.Errorf("shutdownServers gave up %v after the pause returned, want at least the drain %v", d, drain)
			}
		default:
			t.Error("shutdownServers returned without the pause returning first")
		}
	case <-time.After(pauseFor + drain + waitLimit):
		t.Fatal("shutdownServers did not return after the drain deadline")
	}
	waitServed(t, "public", e.publicServed)
	waitServed(t, "internal", e.internalServed)
	select {
	case got := <-publicStatus:
		if got != -1 {
			t.Errorf("cut-off public request status = %d, want a transport error", got)
		}
	case <-time.After(waitLimit):
		t.Error("the cut-off public request did not return")
	}
}

// closeEnv serves closeWhenShuttingDown in front of a handler on an in-memory listener.
// GET /plain answers "ok". GET /stream starts an SSE reply, flushes the first event, then
// waits until the test calls endStream before it writes the second one, so the test sees
// the headers while the body is still open.
type closeEnv struct {
	ln           *pipeListener
	shuttingDown *atomic.Bool
	more         chan struct{}
	endStream    func() // lets /stream finish; safe to call twice
}

func newCloseEnv(t *testing.T) *closeEnv {
	t.Helper()
	e := &closeEnv{ln: newPipeListener(), shuttingDown: &atomic.Bool{}, more: make(chan struct{})}
	var moreOnce sync.Once
	e.endStream = func() { moreOnce.Do(func() { close(e.more) }) }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /plain", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /stream", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: one\n\n")
		_ = http.NewResponseController(w).Flush()
		<-e.more
		_, _ = io.WriteString(w, "data: two\n\n")
	})
	srv := newServer(closeWhenShuttingDown(e.shuttingDown.Load, mux), slog.New(slog.DiscardHandler))
	served := make(chan error, 1)
	go func() { served <- srv.Serve(e.ln) }()
	t.Cleanup(func() {
		e.endStream()
		_ = srv.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("Serve() = %v, want http.ErrServerClosed", err)
		}
	})
	return e
}

// rawConn is one client connection to the server, read and written by hand, so the test
// sees exactly when the server closes it.
type rawConn struct {
	conn net.Conn
	br   *bufio.Reader
}

func (e *closeEnv) dial(t *testing.T) *rawConn {
	t.Helper()
	conn, err := e.ln.dial(t.Context(), "tcp", "gateway")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	// A bound on every read and write, so a broken server fails the test instead of hanging it.
	if err := conn.SetDeadline(time.Now().Add(waitLimit)); err != nil {
		t.Fatal(err)
	}
	return &rawConn{conn: conn, br: bufio.NewReader(conn)}
}

// send writes GET path and reads the response headers; the body is left to the caller.
func (c *rawConn) send(t *testing.T, path string) *http.Response {
	t.Helper()
	if _, err := io.WriteString(c.conn, "GET "+path+" HTTP/1.1\r\nHost: gateway\r\n\r\n"); err != nil {
		t.Fatalf("write GET %s: %v", path, err)
	}
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		t.Fatalf("read response to GET %s: %v", path, err)
	}
	return resp
}

// readBody reads the whole body of resp.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	_ = resp.Body.Close()
	return string(body)
}

// checkClosedByServer checks that the server closed the connection after the reply.
func (c *rawConn) checkClosedByServer(t *testing.T) {
	t.Helper()
	if b, err := c.br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("read after the reply = %q, %v; want io.EOF (the server closes the connection)", b, err)
	}
}

// LGW-45: once shutdown has started, every public reply carries "Connection: close" and
// the server closes the connection after it, so a client does not reuse a connection that
// Shutdown is about to close. Before that, keep-alive works as usual. Streaming replies
// (SSE) carry the header from their first flush, before the body ends.
func TestCloseWhenShuttingDown(t *testing.T) {
	cases := map[string]struct {
		shuttingDown bool
		path         string
		wantBody     string
	}{
		"serving, plain":        {false, "/plain", "ok"},
		"serving, stream":       {false, "/stream", "data: one\n\ndata: two\n\n"},
		"shutting down, plain":  {true, "/plain", "ok"},
		"shutting down, stream": {true, "/stream", "data: one\n\ndata: two\n\n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newCloseEnv(t)
			e.shuttingDown.Store(tc.shuttingDown)
			c := e.dial(t)

			resp := c.send(t, tc.path)
			// http.ReadResponse turns a "Connection: close" header into resp.Close.
			if resp.Close != tc.shuttingDown {
				t.Errorf("Connection: close = %v, want %v", resp.Close, tc.shuttingDown)
			}
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d, want 200", resp.StatusCode)
			}
			// For /stream the headers arrived before the handler wrote its second event.
			e.endStream()
			if got := readBody(t, resp); got != tc.wantBody {
				t.Errorf("body = %q, want %q", got, tc.wantBody)
			}

			if tc.shuttingDown {
				c.checkClosedByServer(t)
				return
			}
			// Keep-alive: a second request on the same connection is served.
			again := c.send(t, "/plain")
			if again.StatusCode != http.StatusOK || again.Close {
				t.Errorf("second request on the connection = %d, close %v; want 200 without close",
					again.StatusCode, again.Close)
			}
			if got := readBody(t, again); got != "ok" {
				t.Errorf("second body = %q, want \"ok\"", got)
			}
		})
	}
}

// A connection kept alive from before the shutdown (opened while the pod was still in
// the Service endpoints) gets "Connection: close" on its first reply after the flag is
// set, and the server closes it then.
func TestCloseWhenShuttingDownKeptAliveConnection(t *testing.T) {
	e := newCloseEnv(t)
	c := e.dial(t)

	first := c.send(t, "/plain")
	if first.Close {
		t.Error("reply before the shutdown has Connection: close")
	}
	if got := readBody(t, first); got != "ok" {
		t.Fatalf("first body = %q, want \"ok\"", got)
	}

	e.shuttingDown.Store(true)
	second := c.send(t, "/plain")
	if !second.Close {
		t.Error("reply after the shutdown started lacks Connection: close")
	}
	if got := readBody(t, second); got != "ok" {
		t.Errorf("second body = %q, want \"ok\"", got)
	}
	c.checkClosedByServer(t)
}

// LGW-54: when the public listener is idle, shutdownServers gives the remaining drain
// budget to the internal listener so an in-flight /internal/v1/embeddings call finishes
// cleanly.
func TestShutdownDrainsInFlightInternalEmbeddingsWhenPublicIdle(t *testing.T) {
	const serviceToken = "drain-test-token"
	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }

	m := metrics.New()
	var shuttingDown atomic.Bool
	embHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	internalLn, publicLn := newPipeListener(), newPipeListener()
	internalSrv := newServer(internalHandlerWithAPI(
		func(context.Context) bool { return true }, map[string]http.Handler{embeddingsRoute: embHandler},
		serviceToken, m, shuttingDown.Load,
	), slog.New(slog.DiscardHandler))
	publicSrv := newServer(http.NewServeMux(), slog.New(slog.DiscardHandler))

	internalServed, publicServed := make(chan error, 1), make(chan error, 1)
	go func() { internalServed <- internalSrv.Serve(internalLn) }()
	go func() { publicServed <- publicSrv.Serve(publicLn) }()

	tr := &http.Transport{DialContext: internalLn.dial}
	client := &http.Client{Transport: tr}
	t.Cleanup(func() {
		letGo()
		tr.CloseIdleConnections()
		_ = internalSrv.Close()
		_ = publicSrv.Close()
	})

	reqStatus := make(chan int, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://gateway/internal/v1/embeddings",
			strings.NewReader(`{"operation":"embed_query","texts":["hello"]}`))
		if err != nil {
			reqStatus <- -1
			return
		}
		req.Header.Set("Authorization", "Bearer "+serviceToken)
		resp, err := client.Do(req)
		if err != nil {
			reqStatus <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		reqStatus <- resp.StatusCode
	}()

	select {
	case <-started:
	case <-time.After(waitLimit):
		t.Fatal("in-flight /internal/v1/embeddings request did not reach handler")
	}

	shuttingDown.Store(true)
	shutdownErr := make(chan error, 1)
	go func() {
		shutdownErr <- shutdownServers(t.Context(),
			gatewayServers{internal: internalSrv, public: publicSrv}, func() {}, 3*time.Second)
	}()

	// Public is idle and shuts down immediately; internal must wait for the in-flight request.
	select {
	case err := <-publicServed:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("public Serve = %v, want ErrServerClosed", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("idle public server did not shut down promptly")
	}
	select {
	case err := <-shutdownErr:
		t.Fatalf("shutdownServers returned early (%v) while /internal/v1/embeddings was in flight", err)
	default:
	}

	letGo()
	select {
	case code := <-reqStatus:
		if code != http.StatusOK {
			t.Errorf("in-flight /internal/v1/embeddings status = %d, want 200", code)
		}
	case <-time.After(waitLimit):
		t.Fatal("in-flight /internal/v1/embeddings did not finish")
	}
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("shutdownServers() = %v, want nil", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not finish after releasing internal request")
	}
	select {
	case err := <-internalServed:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("internal Serve = %v, want ErrServerClosed", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("internal Serve did not return")
	}
}

// LGW-54: once pause returns and public draining begins, new authenticated
// /internal/v1/embeddings calls get 503 provider_unavailable (retryable: true,
// x-should-retry: true, X-Request-ID) while /metrics and /internal/health/live keep
// returning 200.
func TestShutdownRejectsNewInternalEmbeddingsWhilePublicDrains(t *testing.T) {
	const serviceToken = "drain-reject-token"
	publicStarted := make(chan struct{})
	releasePublic := make(chan struct{})
	var releaseOnce sync.Once
	letPublicGo := func() { releaseOnce.Do(func() { close(releasePublic) }) }

	m := metrics.New()
	var shuttingDown, draining, embCalled atomic.Bool
	embHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		embCalled.Store(true)
		w.WriteHeader(http.StatusOK)
	})

	internalLn, publicLn := newPipeListener(), newPipeListener()
	internalSrv := newServer(internalHandlerWithDrain(
		func(context.Context) bool { return true }, map[string]http.Handler{embeddingsRoute: embHandler},
		serviceToken, m, shuttingDown.Load, draining.Load,
	), slog.New(slog.DiscardHandler))
	publicMux := http.NewServeMux()
	publicMux.HandleFunc(chatRoute, func(w http.ResponseWriter, _ *http.Request) {
		close(publicStarted)
		<-releasePublic
		w.WriteHeader(http.StatusOK)
	})
	publicSrv := newServer(publicMux, slog.New(slog.DiscardHandler))

	internalServed, publicServed := make(chan error, 1), make(chan error, 1)
	go func() { internalServed <- internalSrv.Serve(internalLn) }()
	go func() { publicServed <- publicSrv.Serve(publicLn) }()

	internalTr := &http.Transport{DialContext: internalLn.dial}
	publicTr := &http.Transport{DialContext: publicLn.dial}
	internalClient := &http.Client{Transport: internalTr}
	publicClient := &http.Client{Transport: publicTr}
	t.Cleanup(func() {
		letPublicGo()
		internalTr.CloseIdleConnections()
		publicTr.CloseIdleConnections()
		_ = internalSrv.Close()
		_ = publicSrv.Close()
	})

	// Hold one public request so public draining stays active while we probe internal.
	publicStatus := make(chan int, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://gateway/v1/chat/completions", http.NoBody)
		if err != nil {
			publicStatus <- -1
			return
		}
		resp, err := publicClient.Do(req)
		if err != nil {
			publicStatus <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		publicStatus <- resp.StatusCode
	}()
	select {
	case <-publicStarted:
	case <-time.After(waitLimit):
		t.Fatal("public request did not reach handler")
	}

	shuttingDown.Store(true)
	shutdownErr := make(chan error, 1)
	go func() {
		shutdownErr <- shutdownServers(t.Context(),
			gatewayServers{internal: internalSrv, public: publicSrv, draining: &draining},
			func() {}, waitLimit)
	}()

	// public.Shutdown closes publicLn right after shutdownServers flips draining to true.
	select {
	case <-publicLn.done:
	case <-time.After(waitLimit):
		t.Fatal("public listener did not close after pause returned")
	}

	// New authenticated /internal/v1/embeddings gets 503 retryable provider_unavailable.
	embReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://gateway/internal/v1/embeddings",
		strings.NewReader(`{"operation":"embed_query","texts":["hello"]}`))
	if err != nil {
		t.Fatal(err)
	}
	embReq.Header.Set("Authorization", "Bearer "+serviceToken)
	embResp, err := internalClient.Do(embReq)
	if err != nil {
		t.Fatalf("POST /internal/v1/embeddings during drain: %v", err)
	}
	embBody, err := io.ReadAll(embResp.Body)
	_ = embResp.Body.Close()
	if err != nil {
		t.Fatalf("read embeddings error body: %v", err)
	}
	if embResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503; body %s", embResp.StatusCode, string(embBody))
	}
	if got := embResp.Header.Get(apierror.ShouldRetryHeader); got != "true" {
		t.Errorf("%s = %q, want true", apierror.ShouldRetryHeader, got)
	}
	rid := embResp.Header.Get(requestid.Header)
	if !requestid.Valid(rid) {
		t.Errorf("X-Request-ID = %q, want a valid ID", rid)
	}
	var errEnv struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(embBody, &errEnv); err != nil {
		t.Fatalf("decode error body %q: %v", string(embBody), err)
	}
	if errEnv.Error.Code != apierror.CodeProviderUnavailable || !errEnv.Error.Retryable || errEnv.RequestID != rid {
		t.Errorf("error body = %+v, want code=%q retryable=true request_id=%q",
			errEnv, apierror.CodeProviderUnavailable, rid)
	}
	if embCalled.Load() {
		t.Error("embeddings handler was called while draining")
	}

	// /metrics and /internal/health/live keep returning 200 during the public drain.
	for _, path := range []string{"/metrics", "/internal/health/live"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://gateway"+path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := internalClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s during drain: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s during drain = %d, want 200", path, resp.StatusCode)
		}
	}

	letPublicGo()
	select {
	case code := <-publicStatus:
		if code != http.StatusOK {
			t.Errorf("public request status = %d, want 200", code)
		}
	case <-time.After(waitLimit):
		t.Fatal("public request did not finish")
	}
	select {
	case err := <-shutdownErr:
		if err != nil {
			t.Fatalf("shutdownServers() = %v, want nil", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("shutdownServers did not finish")
	}
	for name, ch := range map[string]chan error{"public": publicServed, "internal": internalServed} {
		select {
		case err := <-ch:
			if !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("%s Serve = %v, want ErrServerClosed", name, err)
			}
		case <-time.After(waitLimit):
			t.Fatalf("%s Serve did not return", name)
		}
	}
}
