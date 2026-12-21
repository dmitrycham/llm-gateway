// Package config loads the go-api settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// Prefix is the prefix of every go-api environment variable.
const Prefix = "GO_API_"

// Defaults. Ports 8090 and 8092: 8080/8081 belong to the gateway, 8000 to ai-service, and 8091
// is the host port of the API docs.
const (
	DefaultHTTPAddr        = ":8090"
	DefaultInternalAddr    = ":8092"
	DefaultShutdownTimeout = 15 * time.Second
	// DefaultDBMaxConns is the pool size of one replica (spec §10).
	DefaultDBMaxConns = 20
	DefaultRedisAddr  = "redis:6379"
	// DefaultAIServiceURL is ai-service on the Compose network.
	DefaultAIServiceURL = "http://ai-service:8000"
	// DefaultMessageDeadline is the handler deadline of a question, and DefaultDeadlineMargin
	// the part of it that ai-service does not get (spec §4.3).
	DefaultMessageDeadline = 60 * time.Second
	DefaultDeadlineMargin  = 2 * time.Second
	DefaultSessionTTL      = 24 * time.Hour
	// DefaultHistoryMaxMessages is also the default maximum of ai-service
	// (AI_SERVICE_HISTORY_MAX_MESSAGES).
	DefaultHistoryMaxMessages = 6
)

// Limits of the settings.
const (
	maxDBMaxConns         = 100
	minMessageDeadline    = 5 * time.Second
	maxMessageDeadline    = 5 * time.Minute
	minSessionTTL         = time.Minute
	maxSessionTTL         = 720 * time.Hour
	maxHistoryMaxMessages = 20
)

var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// Config holds the go-api settings. Its String, GoString and LogValue leave out the token and
// the URLs, which may hold credentials.
type Config struct {
	// HTTPAddr is the public listen address (GO_API_HTTP_ADDR).
	HTTPAddr string
	// InternalAddr is the listen address of /metrics (GO_API_INTERNAL_ADDR). Never publish it.
	InternalAddr string
	// ShutdownTimeout bounds the wait for in-flight requests after SIGTERM
	// (GO_API_SHUTDOWN_TIMEOUT, a Go duration such as "15s"). Keep it below the
	// orchestrator's kill grace period (30 s by default in Kubernetes).
	ShutdownTimeout time.Duration
	// LogLevel is the minimum log level (GO_API_LOG_LEVEL: debug, info, warn, error).
	LogLevel slog.Level
	// DatabaseURL is the pgx connection string (GO_API_DATABASE_URL). Settings missing from
	// it, such as the password, come from the PG* environment variables. Empty means no
	// database: go-api starts, and the widget routes answer 503.
	DatabaseURL string
	// DBMaxConns is the size of the connection pool (GO_API_DB_MAX_CONNS).
	DBMaxConns int32
	// RedisAddr is only dialed by the readiness check for now (GO_API_REDIS_ADDR).
	RedisAddr string
	// AIServiceURL is the base URL of ai-service (GO_API_AI_SERVICE_URL).
	AIServiceURL string
	// AIServiceToken is the bearer token of ai-service's internal API
	// (GO_API_AI_SERVICE_TOKEN). Empty means no ai-service: go-api starts, and the widget
	// routes answer 503.
	AIServiceToken string
	// MessageDeadline is the handler deadline of a question (GO_API_MESSAGE_DEADLINE).
	MessageDeadline time.Duration
	// DeadlineMargin is subtracted from the time left when ai-service gets its deadline
	// (GO_API_DEADLINE_MARGIN), so its answer arrives before the handler deadline.
	DeadlineMargin time.Duration
	// SessionTTL is the lifetime of a guest session (GO_API_SESSION_TTL).
	SessionTTL time.Duration
	// HistoryMaxMessages is how many previous messages ai-service gets with a question
	// (GO_API_HISTORY_MAX_MESSAGES). ai-service refuses more than its own maximum.
	HistoryMaxMessages int
}

// String describes the settings without the secrets.
func (c Config) String() string {
	return c.LogValue().String()
}

// GoString keeps the secrets out of %#v too.
func (c Config) GoString() string {
	return c.String()
}

// LogValue is the log form of the settings, without the secrets.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("http_addr", c.HTTPAddr),
		slog.String("internal_addr", c.InternalAddr),
		slog.Duration("shutdown_timeout", c.ShutdownTimeout),
		slog.String("log_level", c.LogLevel.String()),
		slog.Bool("database_url_set", c.DatabaseURL != ""),
		slog.Int("db_max_conns", int(c.DBMaxConns)),
		slog.String("redis_addr", c.RedisAddr),
		slog.Bool("ai_service_token_set", c.AIServiceToken != ""),
		slog.Duration("message_deadline", c.MessageDeadline),
		slog.Duration("deadline_margin", c.DeadlineMargin),
		slog.Duration("session_ttl", c.SessionTTL),
		slog.Int("history_max_messages", c.HistoryMaxMessages),
	)
}

// Load reads the settings through getenv (os.Getenv in production). An unset or empty
// variable takes its default; an invalid value is an error.
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		HTTPAddr:        DefaultHTTPAddr,
		InternalAddr:    DefaultInternalAddr,
		ShutdownTimeout: DefaultShutdownTimeout,
		LogLevel:        slog.LevelInfo,
	}
	var errs []error

	if v := getenv(Prefix + "HTTP_ADDR"); v != "" {
		cfg.HTTPAddr = v
	}
	if v := getenv(Prefix + "INTERNAL_ADDR"); v != "" {
		cfg.InternalAddr = v
	}
	if v := getenv(Prefix + "SHUTDOWN_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%sSHUTDOWN_TIMEOUT: %w", Prefix, err))
		case d <= 0:
			errs = append(errs, fmt.Errorf("%sSHUTDOWN_TIMEOUT: must be positive, got %q", Prefix, v))
		default:
			cfg.ShutdownTimeout = d
		}
	}
	if v := getenv(Prefix + "LOG_LEVEL"); v != "" {
		// Not slog.Level.UnmarshalText: it also accepts offsets such as "ERROR+1", which
		// would hide even the error that stops the service.
		if level, ok := logLevels[strings.ToLower(v)]; ok {
			cfg.LogLevel = level
		} else {
			errs = append(errs, fmt.Errorf("%sLOG_LEVEL: want debug, info, warn or error, got %q", Prefix, v))
		}
	}
	errs = append(errs, loadStorage(&cfg, getenv), loadAIService(&cfg, getenv), loadWidget(&cfg, getenv))

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// loadStorage reads the PostgreSQL and Redis settings.
func loadStorage(cfg *Config, getenv func(string) string) error {
	var errs []error
	if v := getenv(Prefix + "DATABASE_URL"); v != "" {
		cfg.DatabaseURL = v
		// The parse error is not wrapped: it may quote the URL, and a URL can hold a password.
		if store.ParseDSN(v) != nil {
			errs = append(errs, errors.New(Prefix+"DATABASE_URL: invalid connection string"))
		}
	}
	maxConns, err := intBetween(getenv, "DB_MAX_CONNS", DefaultDBMaxConns, 1, maxDBMaxConns)
	cfg.DBMaxConns = int32(maxConns) //nolint:gosec // at most maxDBMaxConns
	cfg.RedisAddr = DefaultRedisAddr
	if v := getenv(Prefix + "REDIS_ADDR"); v != "" {
		cfg.RedisAddr = v
	}
	return errors.Join(append(errs, err)...)
}

// loadAIService reads the address and the token of ai-service. Neither error quotes the value:
// a URL can hold credentials too.
func loadAIService(cfg *Config, getenv func(string) string) error {
	var errs []error
	cfg.AIServiceURL = DefaultAIServiceURL
	if v := getenv(Prefix + "AI_SERVICE_URL"); v != "" {
		cfg.AIServiceURL = v
		if !absoluteHTTPURL(v) {
			errs = append(errs, errors.New(Prefix+"AI_SERVICE_URL: want an absolute http(s) URL"))
		}
	}
	cfg.AIServiceToken = getenv(Prefix + "AI_SERVICE_TOKEN")
	if !headerSafe(cfg.AIServiceToken) {
		errs = append(errs, errors.New(Prefix+"AI_SERVICE_TOKEN: want printable ASCII without spaces"))
	}
	return errors.Join(errs...)
}

// loadWidget reads the settings of the guest sessions and their questions.
func loadWidget(cfg *Config, getenv func(string) string) error {
	var deadlineErr, marginErr, ttlErr, historyErr, orderErr error
	cfg.MessageDeadline, deadlineErr = durationBetween(getenv, "MESSAGE_DEADLINE",
		DefaultMessageDeadline, minMessageDeadline, maxMessageDeadline)
	cfg.DeadlineMargin, marginErr = durationBetween(getenv, "DEADLINE_MARGIN",
		DefaultDeadlineMargin, 0, maxMessageDeadline)
	if deadlineErr == nil && marginErr == nil && cfg.DeadlineMargin >= cfg.MessageDeadline {
		orderErr = fmt.Errorf("%[1]sDEADLINE_MARGIN: must be below %[1]sMESSAGE_DEADLINE (%[2]s), got %[3]s",
			Prefix, cfg.MessageDeadline, cfg.DeadlineMargin)
	}
	cfg.SessionTTL, ttlErr = durationBetween(getenv, "SESSION_TTL",
		DefaultSessionTTL, minSessionTTL, maxSessionTTL)
	cfg.HistoryMaxMessages, historyErr = intBetween(getenv, "HISTORY_MAX_MESSAGES",
		DefaultHistoryMaxMessages, 0, maxHistoryMaxMessages)
	return errors.Join(deadlineErr, marginErr, orderErr, ttlErr, historyErr)
}

// intBetween reads an integer variable; name is without the prefix.
func intBetween(getenv func(string) string, name string, def, low, high int) (int, error) {
	v := getenv(Prefix + name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s%s: want an integer, got %q", Prefix, name, v)
	}
	if n < low || n > high {
		return 0, fmt.Errorf("%s%s: must be between %d and %d, got %q", Prefix, name, low, high, v)
	}
	return n, nil
}

// durationBetween reads a Go duration variable; name is without the prefix.
func durationBetween(getenv func(string) string, name string, def, low, high time.Duration,
) (time.Duration, error) {
	v := getenv(Prefix + name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s%s: %w", Prefix, name, err)
	}
	if d < low || d > high {
		return 0, fmt.Errorf("%s%s: must be between %s and %s, got %q", Prefix, name, low, high, v)
	}
	return d, nil
}

func absoluteHTTPURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// headerSafe reports whether v is printable ASCII without spaces, or empty: it goes into a
// header.
func headerSafe(v string) bool {
	return !strings.ContainsFunc(v, func(r rune) bool { return r <= ' ' || r > '~' })
}
