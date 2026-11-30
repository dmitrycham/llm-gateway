// Command gateway is the AI Gateway service.
//
// Until Stage 2 it serves only the health probes on the internal listener (:8081,
// gateway.yaml): ai-service readiness needs the gateway, so Compose cannot report a
// healthy stack without it. At startup it also loads the model catalog and builds the
// provider adapters, so a bad config fails at once. Stage 2 adds the public listener
// (:8080), request IDs and logging middleware, as in go-api.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/health"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/ollama"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/telemetry"
)

const (
	readinessTimeout = time.Second
	shutdownTimeout  = 5 * time.Second
)

// listenFunc opens the listener; tests pass one that needs no port.
type listenFunc func(ctx context.Context, addr string) (net.Listener, error)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(os.Getenv, logger, listenTCP); err != nil {
		logger.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func listenTCP(ctx context.Context, addr string) (net.Listener, error) {
	return new(net.ListenConfig).Listen(ctx, "tcp", addr) //nolint:wrapcheck // run wraps it
}

// newRegistry loads the model catalog and pairs each alias with its adapter.
func newRegistry(cfg config.Config, logger *slog.Logger) (*provider.Registry, error) {
	cat, err := catalog.Load(cfg.LLMProvider, cfg.ModelCatalog)
	if err != nil {
		return nil, err //nolint:wrapcheck // catalog errors name the file
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderOllama: ollama.New(cfg.OllamaBaseURL, nil),
		catalog.ProviderMock:   mock.New(cfg.MockChunkDelay),
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // already prefixed
	}
	for _, e := range cat.Models {
		logger.Info("model", "alias", e.Alias, "provider", e.Provider, "provider_model", e.ProviderModel)
		if e.Provider == catalog.ProviderMock {
			// Spec §6.1: the mock is for development and tests, and is clearly marked in logs.
			logger.Warn("mock provider active: answers are fake", "alias", e.Alias)
		}
	}
	return reg, nil
}

// run serves the probes until SIGTERM or SIGINT, then shuts down gracefully.
func run(getenv func(string) string, logger *slog.Logger, listen listenFunc) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// Built only to fail fast for now; the chat endpoints (LGW-36, LGW-37) will use it.
	if _, err := newRegistry(cfg, logger); err != nil {
		return fmt.Errorf("models: %w", err)
	}
	addr, postgresAddr := cfg.InternalAddr, cfg.PostgresAddr

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	shutdownTracing, err := telemetry.Setup(ctx, getenv, "gateway", logger)
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	// Runs after the server has stopped, so the spans of the last requests are flushed.
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		if err := shutdownTracing(flushCtx); err != nil {
			logger.Warn("tracing shutdown", "error", err)
		}
	}()

	ln, err := listen(ctx, addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	logger.Info("listening", "addr", ln.Addr().String())

	var dialer net.Dialer
	srv := &http.Server{
		Handler: health.Traced(
			health.Handler(health.TCPCheck(postgresAddr, dialer.DialContext), readinessTimeout)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	// Restore the default handling, so a second signal kills the process at once.
	stop()
	logger.Info("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return errors.Join(fmt.Errorf("shutdown: %w", err), srv.Close())
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	logger.Info("stopped")
	return nil
}
