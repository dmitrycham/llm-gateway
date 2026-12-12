// Command mockclaude serves the mock Claude API (internal/provider/anthropic/anthropictest)
// for the OpenAI SDK contract test and the smoke test in Compose. It is never part of the
// gateway image or the Helm chart: its answers are fake.
//
// It listens on MOCKCLAUDE_ADDR (default :8080) and serves POST /v1/messages, plus
// GET /healthz for the Compose healthcheck. It stops on SIGTERM or SIGINT.
package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic/anthropictest"
)

const (
	defaultAddr     = ":8080"
	shutdownTimeout = 5 * time.Second
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("mockclaude stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	addr := cmp.Or(os.Getenv("MOCKCLAUDE_ADDR"), defaultAddr)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	mux := http.NewServeMux()
	mux.Handle("/v1/messages", anthropictest.New())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	logger.Warn("mock Claude API: answers are fake, for tests only", "addr", addr)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	select {
	case err := <-serveErr:
		return err //nolint:wrapcheck // logged as is by main
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err //nolint:wrapcheck // logged as is by main
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	logger.Info("mockclaude stopped")
	return nil
}
