package health

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	return rec
}

// notShuttingDown is the shuttingDown flag of a gateway that is serving normally.
func notShuttingDown() bool { return false }

func TestLive(t *testing.T) {
	h := Handler(func(context.Context) bool {
		t.Error("liveness must not run dependency checks")
		return false
	}, time.Second, notShuttingDown)

	rec := get(t, h, "/internal/health/live")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got, want := rec.Body.String(), `{"status":"ok"}`+"\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestReady(t *testing.T) {
	cases := []struct {
		name     string
		postgres bool
		code     int
		body     string
	}{
		{"postgres up", true, http.StatusOK,
			`{"status":"ready","degraded":false,"checks":{"postgres":"ok"}}` + "\n"},
		{"postgres down", false, http.StatusServiceUnavailable,
			`{"status":"not_ready","degraded":false,"checks":{"postgres":"fail"}}` + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := Handler(func(context.Context) bool { return tc.postgres }, time.Second, notShuttingDown)
			rec := get(t, h, "/internal/health/ready")
			if rec.Code != tc.code {
				t.Errorf("status = %d, want %d", rec.Code, tc.code)
			}
			if got := rec.Body.String(); got != tc.body {
				t.Errorf("body = %q, want %q", got, tc.body)
			}
		})
	}
}

// Once shutdown starts, readiness fails at once without asking postgres, whatever its
// state, while liveness still passes: the internal listener outlives the public drain
// (LGW-42) and must not be routed traffic in the meantime.
func TestShuttingDown(t *testing.T) {
	cases := map[string]struct {
		path     string
		code     int
		body     string
		postgres bool
	}{
		"ready with postgres up": {
			path: "/internal/health/ready", code: http.StatusServiceUnavailable,
			body: `{"status":"shutting_down"}` + "\n", postgres: true,
		},
		"ready with postgres down": {
			path: "/internal/health/ready", code: http.StatusServiceUnavailable,
			body: `{"status":"shutting_down"}` + "\n", postgres: false,
		},
		"live": {
			path: "/internal/health/live", code: http.StatusOK,
			body: `{"status":"ok"}` + "\n", postgres: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := Handler(func(context.Context) bool {
				t.Error("a probe ran the postgres check during shutdown")
				return tc.postgres
			}, time.Second, func() bool { return true })

			rec := get(t, h, tc.path)
			if rec.Code != tc.code {
				t.Errorf("status = %d, want %d", rec.Code, tc.code)
			}
			if got := rec.Body.String(); got != tc.body {
				t.Errorf("body = %q, want %q", got, tc.body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
		})
	}
}

// The flag is read on every probe, not once when the handler is built: a ready gateway
// turns not-ready as soon as shutdown starts.
func TestReadyFollowsShutdownFlag(t *testing.T) {
	var shuttingDown atomic.Bool
	var checks atomic.Int32
	h := Handler(func(context.Context) bool {
		checks.Add(1)
		return true
	}, time.Second, shuttingDown.Load)

	if rec := get(t, h, "/internal/health/ready"); rec.Code != http.StatusOK {
		t.Fatalf("before shutdown: status = %d, want 200; body %s", rec.Code, rec.Body)
	}
	shuttingDown.Store(true)
	rec := get(t, h, "/internal/health/ready")
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("after shutdown: status = %d, want 503", rec.Code)
	}
	if got, want := rec.Body.String(), `{"status":"shutting_down"}`+"\n"; got != want {
		t.Errorf("after shutdown: body = %q, want %q", got, want)
	}
	if n := checks.Load(); n != 1 {
		t.Errorf("postgres checks = %d, want 1 (only before shutdown)", n)
	}
}

func TestReadyCheckHasDeadline(t *testing.T) {
	h := Handler(func(ctx context.Context) bool {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 50*time.Millisecond {
			t.Errorf("check context deadline = %v (set: %v), want within 50ms", deadline, ok)
		}
		return true
	}, 50*time.Millisecond, notShuttingDown)
	get(t, h, "/internal/health/ready")
}

func TestUnknownPathAndMethod(t *testing.T) {
	h := Handler(func(context.Context) bool { return true }, time.Second, notShuttingDown)
	if rec := get(t, h, "/v1/models"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /v1/models status = %d, want 404", rec.Code)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/internal/health/live", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST live status = %d, want 405", rec.Code)
	}
}

func TestTCPCheck(t *testing.T) {
	t.Run("connects and closes", func(t *testing.T) {
		client, server := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		var gotNetwork, gotAddr string
		check := TCPCheck("postgres:5432", func(_ context.Context, network, addr string) (net.Conn, error) {
			gotNetwork, gotAddr = network, addr
			return client, nil
		})
		if !check(t.Context()) {
			t.Fatal("check = false, want true")
		}
		if gotNetwork != "tcp" || gotAddr != "postgres:5432" {
			t.Errorf("dialed %s %s, want tcp postgres:5432", gotNetwork, gotAddr)
		}
		// The check must not leak the connection: a write to a closed pipe fails.
		if _, err := client.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("write after check = %v, want io.ErrClosedPipe", err)
		}
	})
	t.Run("dial error", func(t *testing.T) {
		check := TCPCheck("postgres:5432", func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("connection refused")
		})
		if check(t.Context()) {
			t.Error("check = true, want false")
		}
	})
}
