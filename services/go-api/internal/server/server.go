// Package server builds the go-api HTTP handler and runs it with graceful shutdown.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/requestid"
)

const (
	// readHeaderTimeout guards against clients that never finish their headers
	// (Slowloris). There is no WriteTimeout on purpose: SSE responses stay open.
	readHeaderTimeout = 10 * time.Second
	// readTimeout bounds reading the whole request, body included. Without it a client
	// that stalls mid-body holds the connection forever: net/http reads up to 256 KB of
	// an unread body before it replies, even on /health/live. Large uploads should
	// extend their own deadline with http.ResponseController.SetReadDeadline.
	readTimeout = 15 * time.Second
	idleTimeout = 120 * time.Second
	// internalShutdownTimeout bounds the end of a running scrape, after the public listener has
	// drained. It is part of the 5 s that the chart's grace period (goApiGracePeriodSeconds)
	// adds to GO_API_SHUTDOWN_TIMEOUT.
	internalShutdownTimeout = 2 * time.Second
)

// NewRouter returns the router with the common middleware, the liveness probe and the given
// routes: each function registers its own (health.Routes, widget.Handler.Routes).
func NewRouter(logger *slog.Logger, routes ...func(chi.Router)) *chi.Mux {
	r := chi.NewRouter()
	// Order matters: the request ID must exist before anything logs, and the access log
	// wraps the recoverer so that it records the 500 the recoverer writes.
	r.Use(requestid.Middleware, logging.AccessLog(logger), logging.Recoverer(logger))
	r.Get("/health/live", live)
	for _, register := range routes {
		register(r)
	}
	return r
}

// NewHandler returns the public handler: the router, counted by m and wrapped in OpenTelemetry
// server spans. It does not serve /metrics (NewInternalHandler does).
//
// go-api is the public entry point, so an incoming traceparent is linked, not joined: a
// client must not pick the trace ID or the sampling decision of our traces (the same
// reason as for X-Request-ID, ADR-001). Health probes are not traced: Compose polls them
// every few seconds, and those traces would bury the real ones.
func NewHandler(logger *slog.Logger, m *metrics.Metrics, routes ...func(chi.Router)) http.Handler {
	router := NewRouter(logger, routes...)
	return otelhttp.NewHandler(m.Middleware(metrics.Routes(router), router), "go-api",
		otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }),
		otelhttp.WithFilter(func(r *http.Request) bool {
			return !strings.HasPrefix(r.URL.Path, "/health/")
		}),
	)
}

// NewInternalHandler returns the handler of the internal listener: GET /metrics and nothing
// else (ADR-011). Scrapes are neither traced nor logged: they come every few seconds.
func NewInternalHandler(m *metrics.Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", m.Handler())
	return mux
}

// live is the liveness probe (spec §7.1): it answers while the process can serve HTTP. The
// readiness probe is in package health.
func live(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"status":"ok"}`+"\n")
}

// New returns an http.Server for h whose internal errors go to logger.
func New(h http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

// Run serves on ln until ctx is done, then shuts down gracefully: the listener closes at
// once, so new connections are refused, and in-flight requests get up to timeout to
// finish. After the timeout the remaining connections are closed and Run returns an
// error that wraps context.DeadlineExceeded.
//
// Run takes a listener instead of an address so that tests can serve on an in-memory
// listener and the caller can log the real address of ":0".
func Run(ctx context.Context, srv *http.Server, ln net.Listener, timeout time.Duration) error {
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	// ctx is already done, so the shutdown deadline needs a context that ctx cannot cancel.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// Drop the requests that are still running so the process can exit.
		return errors.Join(fmt.Errorf("shutdown: %w", err), srv.Close())
	}
	// Shutdown makes Serve return ErrServerClosed at once; anything else is a real error.
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// RunWithInternal serves the public and the internal server until ctx is done, or until one of
// them fails, which stops the other one too. The public listener drains first, for up to
// timeout, and the internal one stops after it, so /metrics answers during the drain. An error
// names its listener.
func RunWithInternal(ctx context.Context, public *http.Server, publicLn net.Listener,
	internal *http.Server, internalLn net.Listener, timeout time.Duration,
) error {
	publicCtx, stopPublic := context.WithCancel(ctx)
	defer stopPublic()
	// Not cancelled by ctx: only the end of the public server stops the internal one.
	internalCtx, stopInternal := context.WithCancel(context.WithoutCancel(ctx))
	defer stopInternal()

	internalErr := make(chan error, 1)
	go func() {
		err := Run(internalCtx, internal, internalLn, internalShutdownTimeout)
		stopPublic() // a failed internal listener stops the service; otherwise a no-op
		if err != nil {
			err = fmt.Errorf("internal listener: %w", err)
		}
		internalErr <- err
	}()

	err := Run(publicCtx, public, publicLn, timeout)
	stopInternal()
	if err != nil {
		err = fmt.Errorf("public listener: %w", err)
	}
	return errors.Join(err, <-internalErr)
}
