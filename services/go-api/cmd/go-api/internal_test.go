package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

var errTaken = errors.New("address already in use")

func keepDefaultLogger(t *testing.T) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
}

func TestRunListenErrors(t *testing.T) {
	cases := []struct {
		name  string
		fail  string // the address that cannot be opened
		calls int
		want  string
	}{
		{"public", ":8090", 1, "listen: "},
		{"internal", ":8092", 2, "listen internal: "},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keepDefaultLogger(t)
			var opened []*idleListener
			calls := 0
			listen := func(_ context.Context, addr string) (net.Listener, error) {
				calls++
				if addr == tc.fail {
					return nil, errTaken
				}
				l := &idleListener{done: make(chan struct{})}
				opened = append(opened, l)
				return l, nil
			}
			sink := &logSink{listening: make(chan struct{})}

			err := run(func(string) string { return "" }, sink, listen)

			if !errors.Is(err, errTaken) || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("run() = %v, want %q wrapping the listen error", err, tc.want)
			}
			if calls != tc.calls {
				t.Errorf("listen calls = %d, want %d", calls, tc.calls)
			}
			for _, l := range opened {
				select {
				case <-l.done:
				default:
					t.Error("an opened listener was not closed")
				}
			}
			if strings.Contains(sink.String(), `"msg":"listening"`) {
				t.Errorf("logged listening despite the error: %s", sink.String())
			}
		})
	}
}

// pipeListener is an in-memory listener built on net.Pipe.
type pipeListener struct {
	idleListener
	conns chan net.Conn
}

func newPipeListener() *pipeListener {
	return &pipeListener{idleListener: idleListener{done: make(chan struct{})}, conns: make(chan net.Conn)}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) get(t *testing.T, path string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: waitLimit, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			srvConn, cliConn := net.Pipe()
			select {
			case l.conns <- srvConn:
				return cliConn, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://go-api"+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// The public listener answers 404 on /metrics, and the internal one shows that request: both
// use the same metrics, on the addresses of the config.
func TestRunServesMetricsOnTheInternalListenerOnly(t *testing.T) {
	keepDefaultLogger(t)
	public, internal := newPipeListener(), newPipeListener()
	listeners := map[string]*pipeListener{"public-addr": public, "internal-addr": internal}
	listen := func(_ context.Context, addr string) (net.Listener, error) {
		l, ok := listeners[addr]
		if !ok {
			return nil, errTaken
		}
		return l, nil
	}
	getenv := func(k string) string {
		return map[string]string{
			"GO_API_HTTP_ADDR":        "public-addr",
			"GO_API_INTERNAL_ADDR":    "internal-addr",
			"GO_API_SHUTDOWN_TIMEOUT": "2s",
		}[k]
	}
	sink := &logSink{listening: make(chan struct{})}
	runErr := make(chan error, 1)
	go func() { runErr <- run(getenv, sink, listen) }()
	select {
	case <-sink.listening:
	case err := <-runErr:
		t.Fatalf("run returned before listening: %v", err)
	case <-time.After(waitLimit):
		t.Fatal("timed out waiting for the listening log line")
	}

	if code, _ := public.get(t, "/metrics"); code != http.StatusNotFound {
		t.Errorf("public /metrics = %d, want 404", code)
	}
	code, body := internal.get(t, "/metrics")
	if want := `go_api_http_requests_total{route="unmatched",status="404"} 1`; code != http.StatusOK ||
		!strings.Contains(body, want) {
		t.Errorf("internal /metrics = %d, want 200 with %s", code, want)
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
		t.Fatal("run did not return after the signal")
	}
	if n := strings.Count(sink.String(), `"msg":"listening"`); n != 1 {
		t.Errorf("logged listening %d times, want once", n)
	}
	if !strings.Contains(sink.String(), `"internal_addr":`) {
		t.Errorf("the listening line lacks internal_addr: %s", sink.String())
	}
}
