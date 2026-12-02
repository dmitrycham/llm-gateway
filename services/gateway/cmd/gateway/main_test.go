package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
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

// logSink collects run's log output and reports when the "listening" line appears.
type logSink struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	listening chan struct{}
	once      sync.Once
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if bytes.Contains(p, []byte(`"msg":"listening"`)) {
		s.once.Do(func() { close(s.listening) })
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

	runErr := make(chan error, 1)
	go func() {
		runErr <- run(func(string) string { return "" }, slog.New(slog.NewJSONHandler(sink, nil)), listen)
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
	if out := sink.String(); !strings.Contains(out, `"msg":"stopped"`) {
		t.Errorf("log output lacks the stopped line:\n%s", out)
	}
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
