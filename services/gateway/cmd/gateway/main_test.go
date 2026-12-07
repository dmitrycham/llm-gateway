package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
)

const waitLimit = 5 * time.Second

// idleListener accepts nothing and blocks until closed, so run can serve without a port.
type idleListener struct {
	done chan struct{}
	once sync.Once
}

func (l *idleListener) Accept() (net.Conn, error) {
	<-l.done
	return nil, net.ErrClosed
}

func (l *idleListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *idleListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8081} }

// addrLog records the addresses run listens on; run calls listen from its own goroutine.
type addrLog struct {
	mu    sync.Mutex
	addrs []string
}

// add records addr and returns its index.
func (a *addrLog) add(addr string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.addrs = append(a.addrs, addr)
	return len(a.addrs) - 1
}

func (a *addrLog) get() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.addrs)
}

// logSink collects run's log output and reports when the "listening" line appears, and,
// if shuttingDown is set, when the "shutting down" line does.
type logSink struct {
	mu           sync.Mutex
	buf          bytes.Buffer
	listening    chan struct{}
	once         sync.Once
	shuttingDown chan struct{}
	downOnce     sync.Once
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bytes.Contains(p, []byte(`"msg":"listening"`)) {
		s.once.Do(func() { close(s.listening) })
	}
	if s.shuttingDown != nil && bytes.Contains(p, []byte(`"msg":"shutting down"`)) {
		s.downOnce.Do(func() { close(s.shuttingDown) })
	}
	return s.buf.Write(p) //nolint:wrapcheck // bytes.Buffer.Write never fails
}

func (s *logSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// TestRunStopsOnSignal sends a real SIGTERM to the test process. If run ever stops
// handling it, the default action kills the test binary, so the regression cannot pass.
func TestRunStopsOnSignal(t *testing.T) {
	sink := &logSink{listening: make(chan struct{})}
	addrs := &addrLog{}
	listen := func(_ context.Context, addr string) (net.Listener, error) {
		addrs.add(addr)
		return &idleListener{done: make(chan struct{})}, nil
	}
	// The default 5s pause would not fit in waitLimit.
	getenv := func(k string) string { return map[string]string{"GATEWAY_SHUTDOWN_DELAY": "0s"}[k] }

	runErr := make(chan error, 1)
	go func() {
		runErr <- run(getenv, slog.New(slog.NewJSONHandler(sink, nil)), listen)
	}()

	select {
	case <-sink.listening:
	case err := <-runErr:
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(waitLimit):
		t.Fatal("timed out waiting for the listening log line")
	}
	// The internal listener opens first, then the public one; one log line covers both.
	if got, want := addrs.get(), []string{config.DefaultInternalAddr, config.DefaultPublicAddr}; !slices.Equal(got, want) {
		t.Errorf("listen addrs = %q, want %q", got, want)
	}
	if out := sink.String(); strings.Count(out, `"msg":"listening"`) != 1 || !strings.Contains(out, `"public_addr"`) {
		t.Errorf("want one listening line with public_addr:\n%s", out)
	}

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("kill: %v", err)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("run() = %v, want nil", err)
		}
	case <-time.After(waitLimit):
		t.Fatal("run did not return after SIGTERM")
	}
	out := sink.String()
	if !strings.Contains(out, `"msg":"shutting down","delay":"0s"`) {
		t.Errorf("log output lacks the shutting down line with delay 0s:\n%s", out)
	}
	if !strings.Contains(out, `"msg":"stopped"`) {
		t.Errorf("log output lacks the stopped line:\n%s", out)
	}
}

// LGW-45: on SIGTERM run makes readiness fail at once, then waits GATEWAY_SHUTDOWN_DELAY
// with the public listener still accepting and serving, and only then closes it. It also
// sends a real SIGTERM, like TestRunStopsOnSignal.
func TestRunFailsReadinessDuringShutdownDelay(t *testing.T) {
	// Long enough for one readiness probe and one public request after the "shutting down"
	// line, even under -race; short enough to fit in waitLimit.
	const delay = time.Second
	sink := &logSink{listening: make(chan struct{}), shuttingDown: make(chan struct{})}
	internalLn, publicLn := newPipeListener(), newPipeListener()
	listen := func(_ context.Context, addr string) (net.Listener, error) {
		if addr == config.DefaultPublicAddr {
			return publicLn, nil
		}
		return internalLn, nil
	}
	getenv := func(k string) string { return map[string]string{"GATEWAY_SHUTDOWN_DELAY": delay.String()}[k] }
	internalTr := &http.Transport{DialContext: internalLn.dial}
	publicTr := &http.Transport{DialContext: publicLn.dial}
	t.Cleanup(func() {
		internalTr.CloseIdleConnections()
		publicTr.CloseIdleConnections()
	})

	runErr := make(chan error, 1)
	go func() {
		runErr <- run(getenv, slog.New(slog.NewJSONHandler(sink, nil)), listen)
	}()
	select {
	case <-sink.listening:
	case err := <-runErr:
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(waitLimit):
		t.Fatal("timed out waiting for the listening log line")
	}

	start := time.Now()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("kill: %v", err)
	}
	select {
	case <-sink.shuttingDown:
	case <-time.After(waitLimit):
		t.Fatal("timed out waiting for the shutting down log line")
	}

	// Readiness fails from the start of the pause.
	code, body, _ := pipeGet(t, internalTr, http.MethodGet, "/internal/health/ready")
	if code != http.StatusServiceUnavailable || body != `{"status":"shutting_down"}`+"\n" {
		t.Errorf("ready during the delay = %d %q, want 503 {\"status\":\"shutting_down\"}", code, body)
	}
	// A new public connection is accepted and served: without a key, the gateway itself
	// answers 401 (it is not refused at the listener). The reply asks the client not to
	// reuse the connection, as every public reply does once shutdown has started.
	code, _, closed := pipeGet(t, publicTr, http.MethodPost, "/v1/chat/completions")
	if code != http.StatusUnauthorized {
		t.Errorf("public request during the delay: status = %d, want 401 (%v after SIGTERM)", code, time.Since(start))
	}
	if !closed {
		t.Error("public reply during the delay lacks Connection: close")
	}
	select {
	case err := <-runErr:
		t.Fatalf("run returned %v %v after SIGTERM, before the delay %v ended", err, time.Since(start), delay)
	case <-publicLn.done:
		t.Fatalf("the public listener closed %v after SIGTERM, before the delay %v ended", time.Since(start), delay)
	default:
	}

	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("run() = %v, want nil", err)
		}
	case <-time.After(delay + waitLimit):
		t.Fatal("run did not return after SIGTERM and the delay")
	}
	if elapsed := time.Since(start); elapsed < delay {
		t.Errorf("run returned %v after SIGTERM, before the delay %v ended", elapsed, delay)
	}
	checkListenerRefuses(t, "public", publicLn)
	checkListenerRefuses(t, "internal", internalLn)
	out := sink.String()
	if !strings.Contains(out, `"msg":"shutting down","delay":"1s"`) {
		t.Errorf("log output lacks the shutting down line with delay 1s:\n%s", out)
	}
	if !strings.Contains(out, `"msg":"stopped"`) {
		t.Errorf("log output lacks the stopped line:\n%s", out)
	}
}

// pipeGet sends a bodiless request for path through tr and returns the status, the body,
// and whether the reply carried "Connection: close".
func pipeGet(t *testing.T, tr *http.Transport, method, path string) (code int, body string, closed bool) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://gateway"+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return resp.StatusCode, string(b), resp.Close
}

func TestRunListenAddrFromEnv(t *testing.T) {
	errBoom := errors.New("boom")
	cases := map[string]struct {
		env       map[string]string
		failAt    int // the listen call that fails, from 0
		wantAddrs []string
	}{
		"internal fails": {
			env:       map[string]string{"GATEWAY_INTERNAL_ADDR": ":9999"},
			failAt:    0,
			wantAddrs: []string{":9999"},
		},
		"public fails": {
			env:       map[string]string{"GATEWAY_INTERNAL_ADDR": ":9999", "GATEWAY_PUBLIC_ADDR": ":7777"},
			failAt:    1,
			wantAddrs: []string{":9999", ":7777"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			addrs := &addrLog{}
			var opened []*idleListener
			listen := func(_ context.Context, addr string) (net.Listener, error) {
				n := addrs.add(addr)
				if n == tc.failAt {
					return nil, errBoom
				}
				ln := &idleListener{done: make(chan struct{})}
				opened = append(opened, ln)
				return ln, nil
			}
			var logs bytes.Buffer
			err := run(func(k string) string { return tc.env[k] }, slog.New(slog.NewJSONHandler(&logs, nil)), listen)
			if !errors.Is(err, errBoom) {
				t.Errorf("run() = %v, want the listen error", err)
			}
			if got := addrs.get(); !slices.Equal(got, tc.wantAddrs) {
				t.Errorf("listen addrs = %q, want %q", got, tc.wantAddrs)
			}
			// A listener opened before the failure is closed, not leaked.
			for i, ln := range opened {
				select {
				case <-ln.done:
				default:
					t.Errorf("listener %d was not closed", i)
				}
			}
			if strings.Contains(logs.String(), `"msg":"listening"`) {
				t.Errorf("logged listening although a listener failed:\n%s", logs.String())
			}
		})
	}
}

// failListener fails every Accept with a permanent error, so http.Server.Serve returns it.
type failListener struct{ err error }

func (l failListener) Accept() (net.Conn, error) { return nil, l.err }
func (failListener) Close() error                { return nil }
func (failListener) Addr() net.Addr              { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080} }

// When one server fails, run stops the other one and returns the error.
func TestRunStopsWhenServeFails(t *testing.T) {
	errAccept := errors.New("accept: boom")
	internal := &idleListener{done: make(chan struct{})}
	listen := func(_ context.Context, addr string) (net.Listener, error) {
		if addr == config.DefaultPublicAddr {
			return failListener{err: errAccept}, nil
		}
		return internal, nil
	}

	runErr := make(chan error, 1)
	go func() {
		runErr <- run(func(string) string { return "" }, slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)), listen)
	}()
	select {
	case err := <-runErr:
		if !errors.Is(err, errAccept) {
			t.Errorf("run() = %v, want an error wrapping %v", err, errAccept)
		}
	case <-time.After(waitLimit):
		t.Fatal("run did not return after the public server failed")
	}
	// The internal Serve may start after closeAll; it then closes its listener on return.
	select {
	case <-internal.done:
	case <-time.After(waitLimit):
		t.Error("the internal listener was not closed")
	}
}

// A bad model config stops the gateway before it listens.
func TestRunRejectsBadConfig(t *testing.T) {
	listen := func(context.Context, string) (net.Listener, error) {
		t.Fatal("run listened despite a bad config")
		return nil, nil
	}
	badEffort := filepath.Join(t.TempDir(), "models.json")
	data := `{"models":[{"alias":"default-chat","provider":"mock","provider_model":"echo","reasoning_effort":"off"}]}`
	if err := os.WriteFile(badEffort, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]map[string]string{
		"unknown provider":         {"LLM_PROVIDER": "openai"},
		"missing catalog":          {"GATEWAY_MODEL_CATALOG": t.TempDir() + "/none.json"},
		"invalid reasoning_effort": {"GATEWAY_MODEL_CATALOG": badEffort},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(func(k string) string { return env[k] },
				slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)), listen)
			if err == nil {
				t.Fatal("run() = nil, want a config error")
			}
			if name == "invalid reasoning_effort" && !strings.Contains(err.Error(), "reasoning_effort") {
				t.Errorf("run() = %v, want the reasoning_effort error", err)
			}
		})
	}
}

// The mock provider is marked in the logs (spec §6.1).
func TestRunWarnsAboutMock(t *testing.T) {
	var buf bytes.Buffer
	errBoom := errors.New("boom")
	listen := func(context.Context, string) (net.Listener, error) { return nil, errBoom }
	getenv := func(k string) string { return map[string]string{"LLM_PROVIDER": "mock"}[k] }
	if err := run(getenv, slog.New(slog.NewJSONHandler(&buf, nil)), listen); !errors.Is(err, errBoom) {
		t.Fatalf("run() = %v, want the listen error", err)
	}
	if out := buf.String(); !strings.Contains(out, `"level":"WARN","msg":"mock provider active`) {
		t.Errorf("log output lacks the mock warning:\n%s", out)
	}
}
