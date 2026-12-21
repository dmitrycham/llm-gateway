// Package health serves the readiness probe (public.yaml, getReadiness).
package health

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
)

// Timeout bounds both checks together, so a stalled dependency cannot hold the probe.
const Timeout = 2 * time.Second

// Check reports whether a dependency is reachable. It should return by the deadline of ctx;
// one that does not counts as failed.
type Check func(ctx context.Context) bool

// DialFunc opens a connection; net.Dialer.DialContext in production.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

type checks struct {
	Postgres string `json:"postgres"`
	Redis    string `json:"redis"`
}

type readiness struct {
	Status   string `json:"status"`
	Degraded bool   `json:"degraded"`
	Checks   checks `json:"checks"`
}

// Routes returns the registration of GET /health/ready. PostgreSQL decides readiness; Redis is
// optional (spec §9.3) and only sets degraded. A nil check fails: the dependency is not
// configured. ai-service is not checked, so its failure does not take every pod out of rotation.
func Routes(postgres, redis Check) func(chi.Router) {
	return func(r chi.Router) {
		r.Get("/health/ready", ready(postgres, redis))
	}
}

func ready(postgres, redis Check) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), Timeout)
		defer cancel()
		postgresDone, redisDone := start(ctx, postgres), start(ctx, redis)
		postgresOK, redisOK := wait(ctx, postgresDone), wait(ctx, redisDone)

		status, body := http.StatusOK, readiness{
			Status:   "ready",
			Degraded: !redisOK,
			Checks:   checks{Postgres: result(postgresOK), Redis: result(redisOK)},
		}
		if !postgresOK {
			status, body.Status = http.StatusServiceUnavailable, "not_ready"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
}

// start runs the check in the background. The channel has room for its result, so a check
// that outlives the probe does not leak.
func start(ctx context.Context, check Check) <-chan bool {
	done := make(chan bool, 1)
	if check == nil {
		done <- false
		return done
	}
	go func() { done <- check(ctx) }()
	return done
}

func wait(ctx context.Context, done <-chan bool) bool {
	select {
	case ok := <-done:
		return ok
	case <-ctx.Done():
	}
	// Both may be ready at once: a result that arrived in time counts.
	select {
	case ok := <-done:
		return ok
	default:
		return false
	}
}

func result(ok bool) string {
	if ok {
		return "ok"
	}
	return "fail"
}

// TCPCheck passes when a TCP connection to addr opens.
func TCPCheck(addr string, dial DialFunc) Check {
	return func(ctx context.Context) bool {
		conn, err := dial(ctx, "tcp", addr)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}
}
