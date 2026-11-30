package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaults(t *testing.T) {
	cfg, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		InternalAddr:   DefaultInternalAddr,
		PostgresAddr:   DefaultPostgresAddr,
		LLMProvider:    "ollama",
		OllamaBaseURL:  DefaultOllamaBaseURL,
		MockChunkDelay: DefaultMockChunkDelay,
	}
	if cfg != want {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

func TestOverrides(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"GATEWAY_INTERNAL_ADDR":    ":9999",
		"GATEWAY_POSTGRES_ADDR":    "db:5433",
		"LLM_PROVIDER":             "MOCK",
		"GATEWAY_MODEL_CATALOG":    "/etc/gateway/models.json",
		"GATEWAY_OLLAMA_BASE_URL":  "http://127.0.0.1:11434",
		"GATEWAY_MOCK_CHUNK_DELAY": "0",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		InternalAddr:   ":9999",
		PostgresAddr:   "db:5433",
		LLMProvider:    "mock",
		ModelCatalog:   "/etc/gateway/models.json",
		OllamaBaseURL:  "http://127.0.0.1:11434",
		MockChunkDelay: 0,
	}
	if cfg != want {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

func TestInvalidValues(t *testing.T) {
	_, err := Load(env(map[string]string{
		"LLM_PROVIDER":             "openai",
		"GATEWAY_OLLAMA_BASE_URL":  "host.docker.internal:11434",
		"GATEWAY_MOCK_CHUNK_DELAY": "-1s",
	}))
	if err == nil {
		t.Fatal("Load accepted invalid values")
	}
	// Every bad variable is reported at once.
	for _, name := range []string{"LLM_PROVIDER", "GATEWAY_OLLAMA_BASE_URL", "GATEWAY_MOCK_CHUNK_DELAY"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("error lacks %s: %v", name, err)
		}
	}

	if _, err := Load(env(map[string]string{"GATEWAY_MOCK_CHUNK_DELAY": "soon"})); err == nil {
		t.Error("unparsable delay accepted")
	}
	if _, err := Load(env(map[string]string{"GATEWAY_OLLAMA_BASE_URL": "ftp://x"})); err == nil {
		t.Error("non-http URL accepted")
	}
}

func TestDelayParsed(t *testing.T) {
	cfg, err := Load(env(map[string]string{"GATEWAY_MOCK_CHUNK_DELAY": "150ms"}))
	if err != nil || cfg.MockChunkDelay != 150*time.Millisecond {
		t.Errorf("Load() = %v, %v", cfg.MockChunkDelay, err)
	}
}
