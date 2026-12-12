// Package config loads the gateway settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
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

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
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
