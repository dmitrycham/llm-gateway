// Package config loads the gateway settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
)

// Defaults.
const (
	DefaultInternalAddr   = ":8081"
	DefaultPostgresAddr   = "postgres:5432"
	DefaultLLMProvider    = catalog.ProviderOllama
	DefaultOllamaBaseURL  = "http://host.docker.internal:11434"
	DefaultMockChunkDelay = 20 * time.Millisecond
)

// Config holds the gateway settings.
type Config struct {
	// InternalAddr is the internal listener address (GATEWAY_INTERNAL_ADDR).
	InternalAddr string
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
	// MockChunkDelay is the mock adapter's delay before each chunk
	// (GATEWAY_MOCK_CHUNK_DELAY, a Go duration such as "20ms"; 0 disables it).
	MockChunkDelay time.Duration
}

// Load reads the settings through getenv (os.Getenv in production). An unset or empty
// variable takes its default; an invalid value is an error. All errors are reported
// together.
func Load(getenv func(string) string) (Config, error) {
	cfg := Config{
		InternalAddr:   or(getenv("GATEWAY_INTERNAL_ADDR"), DefaultInternalAddr),
		PostgresAddr:   or(getenv("GATEWAY_POSTGRES_ADDR"), DefaultPostgresAddr),
		LLMProvider:    or(strings.ToLower(getenv("LLM_PROVIDER")), DefaultLLMProvider),
		ModelCatalog:   getenv("GATEWAY_MODEL_CATALOG"),
		OllamaBaseURL:  or(getenv("GATEWAY_OLLAMA_BASE_URL"), DefaultOllamaBaseURL),
		MockChunkDelay: DefaultMockChunkDelay,
	}
	var errs []error

	if !slices.Contains(catalog.Providers, cfg.LLMProvider) {
		errs = append(errs, fmt.Errorf("LLM_PROVIDER: want one of %v, got %q", catalog.Providers, cfg.LLMProvider))
	}
	if u, err := url.Parse(cfg.OllamaBaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, fmt.Errorf("GATEWAY_OLLAMA_BASE_URL: want an absolute http(s) URL, got %q", cfg.OllamaBaseURL))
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

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func or(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}
