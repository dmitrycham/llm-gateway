package health_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/health"
)

func up(context.Context) bool   { return true }
func down(context.Context) bool { return false }

type readiness struct {
	Status   string            `json:"status"`
	Degraded bool              `json:"degraded"`
	Checks   map[string]string `json:"checks"`
}

func probe(ctx context.Context, t *testing.T, postgres, redis health.Check) (int, readiness) {
	t.Helper()
	r := chi.NewRouter()
	health.Routes(postgres, redis)(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, http.MethodGet, "/health/ready", http.NoBody))
	var body readiness
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	return rec.Code, body
}

func TestReady(t *testing.T) {
	cases := []struct {
		name            string
		postgres, redis health.Check
		code            int
		status          string
		degraded        bool
		pg, rd          string
	}{
		{"both up", up, up, 200, "ready", false, "ok", "ok"},
		{"redis down", up, down, 200, "ready", true, "ok", "fail"},
		{"redis not configured", up, nil, 200, "ready", true, "ok", "fail"},
		{"postgres down", down, up, 503, "not_ready", false, "fail", "ok"},
		{"no database url", nil, up, 503, "not_ready", false, "fail", "ok"},
		{"both down", down, down, 503, "not_ready", true, "fail", "fail"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := probe(t.Context(), t, tc.postgres, tc.redis)
			if code != tc.code || body.Status != tc.status || body.Degraded != tc.degraded ||
				body.Checks["postgres"] != tc.pg || body.Checks["redis"] != tc.rd {
				t.Errorf("got %d %+v", code, body)
			}
		})
	}
}

func TestChecksShareATwoSecondBound(t *testing.T) {
	left := make(chan time.Duration, 2)
	check := func(ctx context.Context) bool {
		deadline, ok := ctx.Deadline()
		if !ok {
			left <- -1
			return true
		}
		left <- time.Until(deadline)
		return true
	}
	probe(t.Context(), t, check, check)
	for range 2 {
		if d := <-left; d <= 0 || d > 2*time.Second {
			t.Errorf("time left = %s, want at most 2s", d)
		}
	}
}

// A check that ignores its context must not hold the probe. The request context ends first
// here, so the test does not wait for the 2 s of the probe.
func TestStalledCheckCountsAsFailed(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	stalled := func(context.Context) bool { <-release; return true }
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	code, body := probe(ctx, t, stalled, stalled)
	if code != http.StatusServiceUnavailable || body.Checks["postgres"] != "fail" || body.Checks["redis"] != "fail" {
		t.Errorf("got %d %+v", code, body)
	}
}

func TestTCPCheck(t *testing.T) {
	t.Run("connects", func(t *testing.T) {
		client, peer := net.Pipe()
		defer func() { _ = peer.Close() }()
		check := health.TCPCheck("cache:6379", func(_ context.Context, network, addr string) (net.Conn, error) {
			if network != "tcp" || addr != "cache:6379" {
				t.Errorf("dial %s %s", network, addr)
			}
			return client, nil
		})
		if !check(t.Context()) {
			t.Fatal("check = false")
		}
		if _, err := client.Write([]byte("x")); err == nil {
			t.Error("the connection was not closed")
		}
	})
	t.Run("refused", func(t *testing.T) {
		check := health.TCPCheck("cache:6379", func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("refused")
		})
		if check(t.Context()) {
			t.Error("check = true")
		}
	})
}
