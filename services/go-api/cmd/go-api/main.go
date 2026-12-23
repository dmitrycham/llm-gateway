// Command go-api is the public API service.
//
// `go-api create-admin` creates an administrator instead (createadmin.go).
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/cors"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/documents"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/health"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/telemetry"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/widget"
)

// maxLimitedKeys bounds the memory of each rate limit while Redis is down.
const maxLimitedKeys = 100_000

// listenFunc opens the listener; tests pass one that needs no port.
type listenFunc func(ctx context.Context, addr string) (net.Listener, error)

func main() {
	if len(os.Args) > 1 {
		// Without this, a closed stdout kills the process before it can report the error.
		signal.Ignore(syscall.SIGPIPE)
		if err := runCommand(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "go-api:", err)
			os.Exit(1)
		}
		return
	}
	// JSON from the first line on: config errors are logged before cfg.LogLevel is known.
	slog.SetDefault(logging.New(os.Stdout, slog.LevelInfo))
	if err := run(os.Getenv, os.Stdout, listenTCP); err != nil {
		slog.Error("go-api stopped", "error", err)
		os.Exit(1)
	}
}

// runCommand runs the subcommand args[0]. An unknown one is an error, so a typing mistake does not
// start a second server.
func runCommand(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if args[0] != createAdminCommand {
		return fmt.Errorf("unknown command %q: want %s, or no argument to start the server", args[0], createAdminCommand)
	}
	if err := createAdmin(ctx, args[1:], getenv, stdout, stderr); err != nil {
		return fmt.Errorf("%s: %w", createAdminCommand, err)
	}
	return nil
}

func listenTCP(ctx context.Context, addr string) (net.Listener, error) {
	return new(net.ListenConfig).Listen(ctx, "tcp", addr) //nolint:wrapcheck // run wraps it
}

// run serves until SIGTERM or SIGINT, then shuts down gracefully.
func run(getenv func(string) string, stdout io.Writer, listen listenFunc) error {
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	logger := logging.New(stdout, cfg.LogLevel)
	slog.SetDefault(logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	shutdownTracing, err := telemetry.Setup(ctx, getenv, "go-api", logger)
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	// Runs after the server has stopped, so the spans of the last requests are flushed.
	defer func() {
		flushCtx, cancelFlush := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
		defer cancelFlush()
		if err := shutdownTracing(flushCtx); err != nil {
			logger.Warn("tracing shutdown", "error", err)
		}
	}()
	m := metrics.New()
	routes, closeStores, err := buildRoutes(ctx, cfg, m, logger)
	if err != nil {
		return err
	}
	// After the server has stopped, so no request loses its connection.
	defer closeStores()

	// signal.Notify instead of signal.NotifyContext: the goroutine must tell a signal
	// from a normal return of run, and it logs which signal arrived. Registered before
	// the listener opens, so a signal can never hit the default handler while serving.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(sigs)
	go func() {
		select {
		case sig := <-sigs:
			// Restore the default handling: a second Ctrl-C or SIGTERM kills the
			// process at once instead of waiting for the shutdown timeout.
			signal.Stop(sigs)
			logger.Info("shutting down",
				"signal", sig.String(), "timeout", cfg.ShutdownTimeout.String())
			cancel()
		case <-ctx.Done():
		}
	}()

	// Both listeners open before anything is served, so a taken port stops the start.
	publicLn, err := listen(ctx, cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	internalLn, err := listen(ctx, cfg.InternalAddr)
	if err != nil {
		_ = publicLn.Close()
		return fmt.Errorf("listen internal: %w", err)
	}
	logger.Info("listening", "addr", publicLn.Addr().String(), "internal_addr", internalLn.Addr().String())

	public := server.New(publicHandler(cfg, m, logger, routes...), logger)
	internal := server.New(server.NewInternalHandler(m), logger)
	if err := server.RunWithInternal(ctx, public, publicLn, internal, internalLn, cfg.ShutdownTimeout); err != nil {
		return fmt.Errorf("server: %w", err)
	}
	logger.Info("stopped")
	return nil
}

// publicHandler returns the handler of the public listener. CORS is outside of the router, the
// metrics and the access log, so an answered preflight is not logged, counted or traced.
func publicHandler(cfg config.Config, m *metrics.Metrics, logger *slog.Logger, routes ...func(chi.Router),
) http.Handler {
	return cors.Middleware(cfg.AdminUIOrigin)(server.NewHandler(logger, m, routes...))
}

// buildRoutes connects the routes to PostgreSQL, Redis and ai-service. Without the settings of
// one of them go-api still starts, and the routes that need it answer 503: the widget routes
// and the document upload need PostgreSQL and ai-service, the other admin routes only PostgreSQL
// (the Helm chart sets neither yet). Without Redis, the rate limits are counted in memory.
// closeStores is never nil without an error.
func buildRoutes(ctx context.Context, cfg config.Config, m *metrics.Metrics, logger *slog.Logger,
) (routes []func(chi.Router), closeStores func(), err error) {
	// Interfaces, set only when configured: a nil pointer in an interface is not nil.
	var (
		db       widget.Store
		admins   adminauth.Store
		docs     documents.Store
		ai       widget.Answerer
		uploader documents.Uploader
		postgres health.Check
	)
	closeDB := func() {}

	if cfg.AIServiceToken != "" {
		client, err := aiservice.New(cfg.AIServiceURL, cfg.AIServiceToken, cfg.DeadlineMargin, newAIServiceHTTPClient())
		if err != nil {
			return nil, nil, fmt.Errorf("ai-service: %w", err)
		}
		ai, uploader = client, client
	} else {
		logger.Warn("GO_API_AI_SERVICE_TOKEN is not set: the widget routes and the document upload answer 503")
	}
	if cfg.DatabaseURL != "" {
		pool, err := store.Open(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
		if err != nil {
			return nil, nil, fmt.Errorf("database: %w", err)
		}
		db, admins, docs, closeDB = pool, pool, pool, pool.Close
		postgres = func(ctx context.Context) bool { return pool.Ping(ctx) == nil }
	} else {
		logger.Warn("GO_API_DATABASE_URL is not set: the widget and admin routes answer 503")
	}

	sharedLimits := ratelimit.NewRedis(cfg.RedisAddr, nil)
	closeStores = func() {
		if err := sharedLimits.Close(); err != nil {
			logger.Warn("rate limiter shutdown", "error", err)
		}
		closeDB()
	}
	limiter := ratelimit.NewFallback(sharedLimits, ratelimit.NewMemory(maxLimitedKeys, time.Now),
		logger, m.SetRateLimiterDegraded)
	clients := clientip.New(cfg.TrustedProxies)

	redis := health.TCPCheck(cfg.RedisAddr, new(net.Dialer).DialContext)
	handler := widget.New(db, ai, limiter, clients, widget.Config{
		MessageDeadline:    cfg.MessageDeadline,
		SessionTTL:         cfg.SessionTTL,
		HistoryMaxMessages: cfg.HistoryMaxMessages,
		SessionsPerMinute:  cfg.SessionsPerMinute,
		SessionsPerDay:     cfg.SessionsPerDay,
		MessagesPerMinute:  cfg.MessagesPerMinute,
		MessagesPerHour:    cfg.MessagesPerHour,
	}, logger)
	admin := adminauth.New(admins, limiter, clients, adminauth.Config{
		SessionTTL:    cfg.AdminSessionTTL,
		AdminUIOrigin: cfg.AdminUIOrigin,
	}, logger)
	uploads := documents.New(uploader, docs, documents.Config{
		MaxBytes: cfg.UploadMaxBytes,
		Deadline: cfg.UploadDeadline,
	}, logger)
	return []func(chi.Router){
		health.Routes(postgres, redis), handler.Routes, admin.Routes, uploads.Routes(admin),
	}, closeStores, nil
}

// newAIServiceHTTPClient has no timeout: the deadline of a call is the one of its context. The
// transport sends traceparent (spec §4.2). A redirect is not followed: it would send the
// question or the file a second time.
func newAIServiceHTTPClient() *http.Client {
	return &http.Client{
		Transport: otelhttp.NewTransport(http.DefaultTransport),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
