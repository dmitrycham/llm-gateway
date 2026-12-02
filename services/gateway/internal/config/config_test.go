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
		PublicAddr:     DefaultPublicAddr,
		DatabaseURL:    DefaultDatabaseURL,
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
		"GATEWAY_PUBLIC_ADDR":      ":7777",
		"GATEWAY_DATABASE_URL":     "postgres://gateway_service@db:5433/test?sslmode=disable",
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
		PublicAddr:     ":7777",
		DatabaseURL:    "postgres://gateway_service@db:5433/test?sslmode=disable",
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
		"GATEWAY_DATABASE_URL":     "postgres://u:secretpw@h:bad-port/db",
	}))
	if err == nil {
		t.Fatal("Load accepted invalid values")
	}
	// Every bad variable is reported at once.
	for _, name := range []string{"LLM_PROVIDER", "GATEWAY_OLLAMA_BASE_URL", "GATEWAY_MOCK_CHUNK_DELAY", "GATEWAY_DATABASE_URL"} {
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

// A URL can hold a password, so the error names the variable but never quotes the value.
func TestInvalidDatabaseURL(t *testing.T) {
	cases := map[string]string{
		"bad port":         "postgres://u:secretpw@h:bad-port/db",
		"bad sslmode":      "postgres://u:secretpw@h:5432/db?sslmode=bogus",
		"bad keyword":      "host=h password=secretpw sslmode=bogus",
		"bad escape":       "postgres://u:secretpw%zz@h:5432/db",
		"not a dsn at all": "secretpw",
	}
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(map[string]string{"GATEWAY_DATABASE_URL": dsn}))
			if err == nil {
				t.Fatalf("Load accepted GATEWAY_DATABASE_URL=%q", dsn)
			}
			if !strings.Contains(err.Error(), "GATEWAY_DATABASE_URL") {
				t.Errorf("error does not name the variable: %v", err)
			}
			if strings.Contains(err.Error(), "secretpw") {
				t.Errorf("error leaks the password: %v", err)
			}
		})
	}
}

func TestDatabaseURLFormats(t *testing.T) {
	for _, dsn := range []string{
		"postgres://gateway_service@127.0.0.1:5432/llm_gateway?sslmode=disable",
		"postgresql://gateway_service:pw@postgres/llm_gateway",
		"host=postgres user=gateway_service dbname=llm_gateway sslmode=disable",
	} {
		cfg, err := Load(env(map[string]string{"GATEWAY_DATABASE_URL": dsn}))
		if err != nil {
			t.Errorf("Load(%q) = %v", dsn, err)
			continue
		}
		if cfg.DatabaseURL != dsn {
			t.Errorf("DatabaseURL = %q, want %q", cfg.DatabaseURL, dsn)
		}
	}
}

func TestDelayParsed(t *testing.T) {
	cfg, err := Load(env(map[string]string{"GATEWAY_MOCK_CHUNK_DELAY": "150ms"}))
	if err != nil || cfg.MockChunkDelay != 150*time.Millisecond {
		t.Errorf("Load() = %v, %v", cfg.MockChunkDelay, err)
	}
}
