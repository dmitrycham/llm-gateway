// Package config loads the gateway settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// Defaults.
const (
	DefaultInternalAddr = ":8081"
	DefaultPublicAddr   = ":8080"
	// DefaultDatabaseURL has no password: pgx reads it from PGPASSWORD, so it never appears
	// in a URL that an error message might print. connect_timeout: pgx has no default
	// dial timeout, and an unreachable database must not hang requests.
	DefaultDatabaseURL   = "postgres://gateway_service@postgres:5432/llm_gateway?sslmode=disable&connect_timeout=3"
	DefaultPostgresAddr  = "postgres:5432"
	DefaultLLMProvider   = catalog.ProviderOllama
	DefaultOllamaBaseURL = "http://host.docker.internal:11434"
	// DefaultAnthropicBaseURL is the Claude API.
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
	DefaultMockChunkDelay   = 20 * time.Millisecond
	// DefaultMaxDeadline is enough for a small local model; spec §10 sets no value yet.
	DefaultMaxDeadline = 60 * time.Second
	// DefaultShutdownDelay is how long the public listener stays open after readiness
	// fails: on Kubernetes, the endpoint controller and kube-proxy need a few seconds to
	// stop routing new connections to a terminating pod (LGW-45).
	DefaultShutdownDelay = 5 * time.Second
	// Embedding defaults until per-workspace embedding profiles exist (LGW-54).
	DefaultMockEmbeddingModel    = "embed"
	DefaultOllamaEmbeddingModel  = "nomic-embed-text"
	DefaultEmbeddingDimensions   = 768
	MaxEmbeddingDimensions       = 16000 // pgvector vector limit (ai.embedding_profiles)
	DefaultEmbeddingMaxBatchSize = 64    // spec §10: document embeddings batch size
	// DefaultChatModel is the catalog alias of the internal operations condense and
	// generate. Both embedded catalogs have it; a custom one may not.
	DefaultChatModel = "default-chat"
	// Retries and the circuit breaker (spec §4.3, §10).
	DefaultRetryMaxAttempts    = 3
	MaxRetryMaxAttempts        = 10
	DefaultRetryBaseDelay      = 500 * time.Millisecond
	DefaultRetryMaxDelay       = 8 * time.Second
	DefaultAttemptTimeout      = 25 * time.Second
	DefaultMinAttemptTime      = 5 * time.Second
	DefaultBreakerFailures     = 5
	DefaultBreakerOpenDuration = 30 * time.Second
	// DefaultRoutingThresholdChars is the rule threshold (spec §6.5, §10): a request whose
	// message text is longer goes to a rule's cloud model first.
	DefaultRoutingThresholdChars = 12000
	// MaxRoutingThresholdChars bounds GATEWAY_ROUTING_THRESHOLD_CHARS.
	MaxRoutingThresholdChars = 100_000_000
	// Default monthly budget limits in USD of a workspace and of its indexing, for a scope
	// without limits of its own (`gateway budget set`). No token limit by default.
	DefaultBudgetWorkspaceUSD = "10"
	DefaultBudgetIndexingUSD  = "5"
	// DefaultBudgetSiteUSD is the default daily limit in USD of a site: one abused site can
	// spend at most 10% of the default monthly workspace budget in a day. No token limit.
	DefaultBudgetSiteUSD = "1"
	// DefaultBudgetReaperInterval is how often expired budget reservations are settled.
	DefaultBudgetReaperInterval = 30 * time.Second
	// DefaultKeyRequestsPerMinute is the request quota of an API key without its own.
	DefaultKeyRequestsPerMinute = 60
	// MaxKeyRequestsPerMinute bounds GATEWAY_KEY_REQUESTS_PER_MINUTE and `gateway key quota`;
	// the CHECK of gateway.api_keys (migration 000013) has the same bound.
	MaxKeyRequestsPerMinute = 100_000
	// BudgetOff is the value of a budget limit variable that sets no limit.
	BudgetOff = "off"
)

// Config holds the gateway settings.
type Config struct {
	// InternalAddr is the internal listener address (GATEWAY_INTERNAL_ADDR).
	InternalAddr string
	// PublicAddr is the OpenAI-compatible listener address (GATEWAY_PUBLIC_ADDR).
	PublicAddr string
	// DatabaseURL is the PostgreSQL connection string of the gateway_service role
	// (GATEWAY_DATABASE_URL). Missing settings such as the password come from the PG*
	// environment variables.
	DatabaseURL string
	// PostgresAddr is the host:port the readiness probe dials (GATEWAY_POSTGRES_ADDR).
	PostgresAddr string
	// LLMProvider picks the embedded model catalog: ollama or mock (LLM_PROVIDER, the
	// name used by the spec). The mock is for development, tests and CI only.
	LLMProvider string
	// ModelCatalog is an optional path to a catalog file that replaces the embedded one
	// (GATEWAY_MODEL_CATALOG).
	ModelCatalog string
	// OllamaBaseURL is the Ollama server (GATEWAY_OLLAMA_BASE_URL). Ollama runs on the
	// host, because Docker on a Mac has no Metal GPU.
	OllamaBaseURL string
	// AnthropicAPIKey is the Claude API key (GATEWAY_ANTHROPIC_API_KEY). When it is set,
	// the anthropic adapter is built and the embedded claude entry is added to the catalog.
	// SECRET: never log, print or format it, nor the whole Config, which holds it.
	// Load trims it: blanks around a header value are dropped on the wire, so the
	// plaintext check must see the key as sent, and a key of only blanks counts as unset.
	AnthropicAPIKey string
	// AnthropicBaseURL is the Claude API, or a compatible server such as the mock or
	// Ollama's /v1/messages (GATEWAY_ANTHROPIC_BASE_URL).
	AnthropicBaseURL string
	// AnthropicModel replaces the provider model of the embedded claude entry
	// (GATEWAY_ANTHROPIC_MODEL); empty keeps the embedded one. It does not apply to the
	// anthropic entries of a custom catalog.
	AnthropicModel string
	// MockChunkDelay is the mock adapter's delay before each chunk
	// (GATEWAY_MOCK_CHUNK_DELAY, a Go duration such as "20ms"; 0 disables it).
	MockChunkDelay time.Duration
	// MaxDeadline bounds every request (GATEWAY_MAX_DEADLINE, a Go duration). It applies
	// when X-Request-Deadline-Ms is absent, and a larger header value is clamped to it
	// (gateway.yaml).
	MaxDeadline time.Duration
	// ShutdownDelay is the pause between readiness failing and the public listener closing
	// on shutdown (GATEWAY_SHUTDOWN_DELAY, a Go duration; 0 disables it). It adds to the
	// shutdown time, so it counts toward the grace period.
	ShutdownDelay time.Duration
	// ServiceToken is the static bearer token for /internal/v1/* (GATEWAY_SERVICE_TOKEN).
	// When empty, /internal/v1/* rejects every request with 401.
	ServiceToken string
	// EmbeddingModel is the provider model name for /internal/v1/embeddings
	// (GATEWAY_EMBEDDING_MODEL).
	EmbeddingModel string
	// EmbeddingDimensions is the expected vector length for /internal/v1/embeddings
	// (GATEWAY_EMBEDDING_DIMENSIONS).
	EmbeddingDimensions int
	// EmbeddingMaxBatchSize is the maximum number of texts per /internal/v1/embeddings
	// request (GATEWAY_EMBEDDING_MAX_BATCH_SIZE).
	EmbeddingMaxBatchSize int
	// CondenseModel and GenerateModel are the catalog aliases for the condense and generate
	// operations of /internal/v1/chat/completions (GATEWAY_CONDENSE_MODEL,
	// GATEWAY_GENERATE_MODEL). They are checked against the catalog at startup.
	CondenseModel string
	GenerateModel string
	// RetryMaxAttempts is the most provider attempts of one request, the first included
	// (GATEWAY_RETRY_MAX_ATTEMPTS, 1 to 10; 1 disables retries).
	RetryMaxAttempts int
	// RetryBaseDelay is the backoff cap before the second attempt; it doubles for each
	// later one (GATEWAY_RETRY_BASE_DELAY, a Go duration above 0).
	RetryBaseDelay time.Duration
	// RetryMaxDelay caps the backoff (GATEWAY_RETRY_MAX_DELAY, a Go duration, at least the
	// base delay).
	RetryMaxDelay time.Duration
	// AttemptTimeout bounds one provider attempt; for a stream, only the wait for its first
	// chunk (GATEWAY_ATTEMPT_TIMEOUT, a Go duration, at least 1ms).
	AttemptTimeout time.Duration
	// MinAttemptTime is the least time left that a new attempt needs: none starts with less
	// (GATEWAY_MIN_ATTEMPT_TIME, a Go duration; 0 allows any).
	MinAttemptTime time.Duration
	// BreakerFailures is the number of consecutive failures that open the circuit breaker
	// of a provider model (GATEWAY_BREAKER_FAILURES; 0 disables the breaker).
	BreakerFailures int
	// BreakerOpenDuration is how long an open breaker refuses calls before it lets one
	// probe through (GATEWAY_BREAKER_OPEN_DURATION, a Go duration above 0).
	BreakerOpenDuration time.Duration
	// RoutingThresholdChars is the rule threshold in Unicode code points of message text: a
	// longer request goes to a rule's cloud model first, any other to its local model first
	// (GATEWAY_ROUTING_THRESHOLD_CHARS, 1 to 100000000).
	RoutingThresholdChars int
	// InternalPolicy is the data policy of internal calls (condense, generate), which have
	// no application: GATEWAY_INTERNAL_LOCAL_ONLY (a bool) and
	// GATEWAY_INTERNAL_ALLOWED_PROVIDERS (a comma-separated list; empty allows every
	// provider). It applies to every workspace.
	InternalPolicy catalog.Policy
	// BudgetWorkspace are the monthly limits of a workspace that has none of its own
	// (GATEWAY_BUDGET_WORKSPACE_USD, a decimal, default 10; GATEWAY_BUDGET_WORKSPACE_TOKENS,
	// default off). "off" sets no limit. The gateway does not start with both off when the
	// catalog has a cloud model (spec §6.4).
	BudgetWorkspace store.Limits
	// BudgetIndexing are the same for the indexing scope (GATEWAY_BUDGET_INDEXING_USD,
	// default 5; GATEWAY_BUDGET_INDEXING_TOKENS, default off).
	BudgetIndexing store.Limits
	// BudgetSite are the daily limits (UTC) of a site that has none of its own
	// (GATEWAY_BUDGET_SITE_USD, default 1; GATEWAY_BUDGET_SITE_TOKENS, default off). The
	// gateway does not start with both off when the catalog has a cloud model.
	BudgetSite store.Limits
	// BudgetReaperInterval is how often expired budget reservations are settled
	// (GATEWAY_BUDGET_REAPER_INTERVAL, a Go duration above 0).
	BudgetReaperInterval time.Duration
	// KeyRequestsPerMinute is the request quota of an API key that has none of its own
	// (GATEWAY_KEY_REQUESTS_PER_MINUTE, 1 to 100000): that many requests at once, and the
	// same number again spread over each minute. It cannot be turned off.
	KeyRequestsPerMinute int
}

// Load reads the settings through getenv (os.Getenv in production). An unset or empty
// variable takes its default; an invalid value is an error. All errors are reported
// together.
func Load(getenv func(string) string) (Config, error) {
	llmProvider := or(strings.ToLower(getenv("LLM_PROVIDER")), DefaultLLMProvider)
	defaultEmbedModel := DefaultOllamaEmbeddingModel
	if llmProvider == catalog.ProviderMock {
		defaultEmbedModel = DefaultMockEmbeddingModel
	}
	cfg := Config{
		InternalAddr:          or(getenv("GATEWAY_INTERNAL_ADDR"), DefaultInternalAddr),
		PublicAddr:            or(getenv("GATEWAY_PUBLIC_ADDR"), DefaultPublicAddr),
		DatabaseURL:           or(getenv("GATEWAY_DATABASE_URL"), DefaultDatabaseURL),
		PostgresAddr:          or(getenv("GATEWAY_POSTGRES_ADDR"), DefaultPostgresAddr),
		LLMProvider:           llmProvider,
		ModelCatalog:          getenv("GATEWAY_MODEL_CATALOG"),
		OllamaBaseURL:         or(getenv("GATEWAY_OLLAMA_BASE_URL"), DefaultOllamaBaseURL),
		AnthropicAPIKey:       strings.TrimSpace(getenv("GATEWAY_ANTHROPIC_API_KEY")),
		AnthropicBaseURL:      or(getenv("GATEWAY_ANTHROPIC_BASE_URL"), DefaultAnthropicBaseURL),
		AnthropicModel:        getenv("GATEWAY_ANTHROPIC_MODEL"),
		MockChunkDelay:        DefaultMockChunkDelay,
		MaxDeadline:           DefaultMaxDeadline,
		ShutdownDelay:         DefaultShutdownDelay,
		ServiceToken:          getenv("GATEWAY_SERVICE_TOKEN"),
		EmbeddingModel:        or(getenv("GATEWAY_EMBEDDING_MODEL"), defaultEmbedModel),
		EmbeddingDimensions:   DefaultEmbeddingDimensions,
		EmbeddingMaxBatchSize: DefaultEmbeddingMaxBatchSize,
		CondenseModel:         or(getenv("GATEWAY_CONDENSE_MODEL"), DefaultChatModel),
		GenerateModel:         or(getenv("GATEWAY_GENERATE_MODEL"), DefaultChatModel),
		RetryMaxAttempts:      DefaultRetryMaxAttempts,
		RetryBaseDelay:        DefaultRetryBaseDelay,
		RetryMaxDelay:         DefaultRetryMaxDelay,
		AttemptTimeout:        DefaultAttemptTimeout,
		MinAttemptTime:        DefaultMinAttemptTime,
		BreakerFailures:       DefaultBreakerFailures,
		BreakerOpenDuration:   DefaultBreakerOpenDuration,
		RoutingThresholdChars: DefaultRoutingThresholdChars,
		BudgetWorkspace:       store.Limits{USD: DefaultBudgetWorkspaceUSD},
		BudgetIndexing:        store.Limits{USD: DefaultBudgetIndexingUSD},
		BudgetSite:            store.Limits{USD: DefaultBudgetSiteUSD},
		BudgetReaperInterval:  DefaultBudgetReaperInterval,
		KeyRequestsPerMinute:  DefaultKeyRequestsPerMinute,
	}
	var errs []error

	// Only the providers with a whole embedded catalog: anthropic is turned on by its key.
	if !slices.Contains(catalog.EmbeddedCatalogs, cfg.LLMProvider) {
		errs = append(errs, fmt.Errorf("LLM_PROVIDER: want one of %v, got %q", catalog.EmbeddedCatalogs, cfg.LLMProvider))
	}
	if !absoluteHTTPURL(cfg.OllamaBaseURL) {
		errs = append(errs, fmt.Errorf("GATEWAY_OLLAMA_BASE_URL: want an absolute http(s) URL, got %q", cfg.OllamaBaseURL))
	}
	// Neither message quotes the URL: it can hold proxy credentials, like the DSN below.
	if !absoluteHTTPURL(cfg.AnthropicBaseURL) {
		errs = append(errs, errors.New("GATEWAY_ANTHROPIC_BASE_URL: want an absolute http(s) URL"))
	} else if plaintextRealKey(cfg.AnthropicBaseURL, cfg.AnthropicAPIKey) {
		// The message names neither the key nor anything taken from it.
		errs = append(errs, fmt.Errorf("GATEWAY_ANTHROPIC_BASE_URL: an Anthropic API key (%s...) is sent only over https "+
			"or to a loopback host", anthropicKeyPrefix))
	}
	// The parse error is not wrapped: it may quote the URL, and a URL can hold a password.
	if store.ParseDSN(cfg.DatabaseURL) != nil {
		errs = append(errs, errors.New("GATEWAY_DATABASE_URL: invalid connection string"))
	}
	if v := getenv("GATEWAY_MOCK_CHUNK_DELAY"); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_MOCK_CHUNK_DELAY: %w", err))
		case d < 0:
			errs = append(errs, fmt.Errorf("GATEWAY_MOCK_CHUNK_DELAY: must not be negative, got %q", v))
		default:
			cfg.MockChunkDelay = d
		}
	}
	if v := getenv("GATEWAY_MAX_DEADLINE"); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_MAX_DEADLINE: %w", err))
		case d < time.Millisecond:
			// The deadline header counts milliseconds, so a smaller maximum is meaningless.
			errs = append(errs, fmt.Errorf("GATEWAY_MAX_DEADLINE: must be at least 1ms, got %q", v))
		default:
			cfg.MaxDeadline = d
		}
	}
	if v := getenv("GATEWAY_SHUTDOWN_DELAY"); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_SHUTDOWN_DELAY: %w", err))
		case d < 0:
			errs = append(errs, fmt.Errorf("GATEWAY_SHUTDOWN_DELAY: must not be negative, got %q", v))
		default:
			cfg.ShutdownDelay = d
		}
	}
	if v := getenv("GATEWAY_EMBEDDING_DIMENSIONS"); v != "" {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_EMBEDDING_DIMENSIONS: %w", err))
		case n < 1 || n > MaxEmbeddingDimensions:
			errs = append(errs, fmt.Errorf("GATEWAY_EMBEDDING_DIMENSIONS: must be between 1 and %d, got %q", MaxEmbeddingDimensions, v))
		default:
			cfg.EmbeddingDimensions = n
		}
	}
	if v := getenv("GATEWAY_EMBEDDING_MAX_BATCH_SIZE"); v != "" {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_EMBEDDING_MAX_BATCH_SIZE: %w", err))
		case n < 1:
			errs = append(errs, fmt.Errorf("GATEWAY_EMBEDDING_MAX_BATCH_SIZE: must be at least 1, got %q", v))
		default:
			cfg.EmbeddingMaxBatchSize = n
		}
	}
	if v := getenv("GATEWAY_KEY_REQUESTS_PER_MINUTE"); v != "" {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_KEY_REQUESTS_PER_MINUTE: %w", err))
		case n < 1 || n > MaxKeyRequestsPerMinute:
			errs = append(errs, fmt.Errorf("GATEWAY_KEY_REQUESTS_PER_MINUTE: must be between 1 and %d, got %q",
				MaxKeyRequestsPerMinute, v))
		default:
			cfg.KeyRequestsPerMinute = n
		}
	}
	errs = append(errs, loadRetry(getenv, &cfg)...)
	errs = append(errs, loadRouting(getenv, &cfg)...)
	errs = append(errs, loadBudget(getenv, &cfg)...)

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// loadRetry reads the retry and circuit breaker settings into cfg, which holds their
// defaults, and returns their errors.
func loadRetry(getenv func(string) string, cfg *Config) []error {
	var errs []error
	intVar := func(name string, lo, hi int, dst *int) {
		v := getenv(name)
		if v == "" {
			return
		}
		n, err := strconv.Atoi(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		case n < lo || n > hi:
			errs = append(errs, fmt.Errorf("%s: must be between %d and %d, got %q", name, lo, hi, v))
		default:
			*dst = n
		}
	}
	// durationVar accepts a value of at least lo; positive also rejects 0.
	durationVar := func(name string, lo time.Duration, want string, dst *time.Duration) bool {
		v := getenv(name)
		if v == "" {
			return true
		}
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		case d < lo:
			errs = append(errs, fmt.Errorf("%s: must be %s, got %q", name, want, v))
		default:
			*dst = d
			return true
		}
		return false
	}

	intVar("GATEWAY_RETRY_MAX_ATTEMPTS", 1, MaxRetryMaxAttempts, &cfg.RetryMaxAttempts)
	baseOK := durationVar("GATEWAY_RETRY_BASE_DELAY", 1, "above 0", &cfg.RetryBaseDelay)
	maxOK := durationVar("GATEWAY_RETRY_MAX_DELAY", 1, "above 0", &cfg.RetryMaxDelay)
	if baseOK && maxOK && cfg.RetryMaxDelay < cfg.RetryBaseDelay {
		errs = append(errs, fmt.Errorf("GATEWAY_RETRY_MAX_DELAY: must be at least GATEWAY_RETRY_BASE_DELAY (%s), got %s",
			cfg.RetryBaseDelay, cfg.RetryMaxDelay))
	}
	durationVar("GATEWAY_ATTEMPT_TIMEOUT", time.Millisecond, "at least 1ms", &cfg.AttemptTimeout)
	durationVar("GATEWAY_MIN_ATTEMPT_TIME", 0, "not negative", &cfg.MinAttemptTime)
	intVar("GATEWAY_BREAKER_FAILURES", 0, math.MaxInt32, &cfg.BreakerFailures)
	durationVar("GATEWAY_BREAKER_OPEN_DURATION", 1, "above 0", &cfg.BreakerOpenDuration)
	return errs
}

// loadRouting reads the rule threshold and the data policy of internal calls into cfg,
// which holds their defaults, and returns their errors.
func loadRouting(getenv func(string) string, cfg *Config) []error {
	var errs []error
	if v := getenv("GATEWAY_ROUTING_THRESHOLD_CHARS"); v != "" {
		n, err := strconv.Atoi(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_ROUTING_THRESHOLD_CHARS: %w", err))
		case n < 1 || n > MaxRoutingThresholdChars:
			errs = append(errs, fmt.Errorf("GATEWAY_ROUTING_THRESHOLD_CHARS: must be between 1 and %d, got %q",
				MaxRoutingThresholdChars, v))
		default:
			cfg.RoutingThresholdChars = n
		}
	}
	if v := getenv("GATEWAY_INTERNAL_LOCAL_ONLY"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("GATEWAY_INTERNAL_LOCAL_ONLY: want true or false, got %q", v))
		} else {
			cfg.InternalPolicy.LocalOnly = b
		}
	}
	providers, err := catalog.ParseProviders(getenv("GATEWAY_INTERNAL_ALLOWED_PROVIDERS"))
	if err != nil {
		errs = append(errs, fmt.Errorf("GATEWAY_INTERNAL_ALLOWED_PROVIDERS: %w", err))
	} else {
		cfg.InternalPolicy.AllowedProviders = providers
	}
	return errs
}

// loadBudget reads the default budget limits and the reaper interval into cfg, which holds
// their defaults, and returns their errors. Both limits of a scope off is allowed here;
// startup checks the workspace and site scopes against the catalog (cmd/gateway).
func loadBudget(getenv func(string) string, cfg *Config) []error {
	var errs []error
	usdVar := func(name string, dst *string) {
		v := getenv(name)
		if v == "" {
			return
		}
		usd, err := ParseBudgetUSD(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			return
		}
		*dst = usd
	}
	tokensVar := func(name string, dst **int64) {
		v := getenv(name)
		if v == "" {
			return
		}
		tokens, err := ParseBudgetTokens(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			return
		}
		*dst = tokens
	}
	usdVar("GATEWAY_BUDGET_WORKSPACE_USD", &cfg.BudgetWorkspace.USD)
	tokensVar("GATEWAY_BUDGET_WORKSPACE_TOKENS", &cfg.BudgetWorkspace.Tokens)
	usdVar("GATEWAY_BUDGET_INDEXING_USD", &cfg.BudgetIndexing.USD)
	tokensVar("GATEWAY_BUDGET_INDEXING_TOKENS", &cfg.BudgetIndexing.Tokens)
	usdVar("GATEWAY_BUDGET_SITE_USD", &cfg.BudgetSite.USD)
	tokensVar("GATEWAY_BUDGET_SITE_TOKENS", &cfg.BudgetSite.Tokens)
	if v := getenv("GATEWAY_BUDGET_REAPER_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("GATEWAY_BUDGET_REAPER_INTERVAL: %w", err))
		case d <= 0:
			errs = append(errs, fmt.Errorf("GATEWAY_BUDGET_REAPER_INTERVAL: must be above 0, got %q", v))
		default:
			cfg.BudgetReaperInterval = d
		}
	}
	return errs
}

// budgetUSD is a USD limit that fits numeric(20, 9): up to 11 integer and 9 fraction
// digits, no sign or exponent.
var budgetUSD = regexp.MustCompile(`^[0-9]{1,11}(\.[0-9]{1,9})?$`)

// ParseBudgetUSD parses a USD budget limit: a decimal such as "10" or "0.5", or "off"
// (returned as "", no limit). The value stays decimal text: money never passes through a
// float.
func ParseBudgetUSD(v string) (string, error) {
	if v == BudgetOff {
		return "", nil
	}
	if !budgetUSD.MatchString(v) {
		return "", fmt.Errorf("want a decimal of up to 11 integer and 9 fraction digits, or %q, got %q", BudgetOff, v)
	}
	return v, nil
}

// ParseBudgetTokens parses a token budget limit: a non-negative integer, or "off" (nil, no
// limit).
func ParseBudgetTokens(v string) (*int64, error) {
	if v == BudgetOff {
		return nil, nil //nolint:nilnil // nil is "no limit", not a missing value
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 || !allDigits(v) {
		return nil, fmt.Errorf("want a non-negative integer, or %q, got %q", BudgetOff, v)
	}
	return &n, nil
}

// allDigits reports whether s is a non-empty run of ASCII digits (no sign).
func allDigits(s string) bool {
	return s != "" && strings.TrimLeft(s, "0123456789") == ""
}

// absoluteHTTPURL reports whether v is an absolute http or https URL with a host.
func absoluteHTTPURL(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// anthropicKeyPrefix starts every real Anthropic API key. Placeholder keys, such as the
// mock's or the one local Ollama accepts, do not have it.
const anthropicKeyPrefix = "sk-ant-"

// plaintextRealKey reports a real Anthropic key that would travel in cleartext: an http
// URL whose host is not loopback. Placeholder keys may use http to any host, so the mock
// (http://mock-claude:8080) and local Ollama (http://host.docker.internal:11434) work.
func plaintextRealKey(baseURL, apiKey string) bool {
	if !strings.HasPrefix(apiKey, anthropicKeyPrefix) {
		return false
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	// Exactly lowercase "localhost", never EqualFold: Go's ProxyFromEnvironment bypasses the
	// proxy only for "localhost" and loopback IPs, and the adapter's transport is a clone of
	// http.DefaultTransport, so http://LOCALHOST would send the key to an HTTP_PROXY in cleartext.
	if host == "localhost" {
		return false
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func or(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}
