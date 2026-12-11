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
		InternalAddr:          DefaultInternalAddr,
		PublicAddr:            DefaultPublicAddr,
		DatabaseURL:           DefaultDatabaseURL,
		PostgresAddr:          DefaultPostgresAddr,
		LLMProvider:           "ollama",
		OllamaBaseURL:         DefaultOllamaBaseURL,
		MockChunkDelay:        DefaultMockChunkDelay,
		MaxDeadline:           DefaultMaxDeadline,
		ShutdownDelay:         DefaultShutdownDelay,
		ServiceToken:          "",
		EmbeddingModel:        DefaultOllamaEmbeddingModel,
		EmbeddingDimensions:   DefaultEmbeddingDimensions,
		EmbeddingMaxBatchSize: DefaultEmbeddingMaxBatchSize,
		CondenseModel:         "default-chat",
		GenerateModel:         "default-chat",
	}
	if cfg != want {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

func TestOverrides(t *testing.T) {
	cfg, err := Load(env(map[string]string{
		"GATEWAY_INTERNAL_ADDR":            ":9999",
		"GATEWAY_PUBLIC_ADDR":              ":7777",
		"GATEWAY_DATABASE_URL":             "postgres://gateway_service@db:5433/test?sslmode=disable",
		"GATEWAY_POSTGRES_ADDR":            "db:5433",
		"LLM_PROVIDER":                     "MOCK",
		"GATEWAY_MODEL_CATALOG":            "/etc/gateway/models.json",
		"GATEWAY_OLLAMA_BASE_URL":          "http://127.0.0.1:11434",
		"GATEWAY_MOCK_CHUNK_DELAY":         "0",
		"GATEWAY_MAX_DEADLINE":             "30s",
		"GATEWAY_SHUTDOWN_DELAY":           "2s",
		"GATEWAY_SERVICE_TOKEN":            "test-svc-token",
		"GATEWAY_EMBEDDING_MODEL":          "custom-embed",
		"GATEWAY_EMBEDDING_DIMENSIONS":     "1536",
		"GATEWAY_EMBEDDING_MAX_BATCH_SIZE": "32",
		"GATEWAY_CONDENSE_MODEL":           "small-chat",
		"GATEWAY_GENERATE_MODEL":           "large-chat",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		InternalAddr:          ":9999",
		PublicAddr:            ":7777",
		DatabaseURL:           "postgres://gateway_service@db:5433/test?sslmode=disable",
		PostgresAddr:          "db:5433",
		LLMProvider:           "mock",
		ModelCatalog:          "/etc/gateway/models.json",
		OllamaBaseURL:         "http://127.0.0.1:11434",
		MockChunkDelay:        0,
		MaxDeadline:           30 * time.Second,
		ShutdownDelay:         2 * time.Second,
		ServiceToken:          "test-svc-token",
		EmbeddingModel:        "custom-embed",
		EmbeddingDimensions:   1536,
		EmbeddingMaxBatchSize: 32,
		CondenseModel:         "small-chat",
		GenerateModel:         "large-chat",
	}
	if cfg != want {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

// LGW-55: each operation has its own variable, and an unset or empty one (Compose passes
// empty strings) means default-chat for either provider.
func TestInternalChatModels(t *testing.T) {
	cases := map[string]struct {
		env                map[string]string
		condense, generate string
	}{
		"unset":         {nil, "default-chat", "default-chat"},
		"unset, mock":   {map[string]string{"LLM_PROVIDER": "mock"}, "default-chat", "default-chat"},
		"empty":         {map[string]string{"GATEWAY_CONDENSE_MODEL": "", "GATEWAY_GENERATE_MODEL": ""}, "default-chat", "default-chat"},
		"only condense": {map[string]string{"GATEWAY_CONDENSE_MODEL": "small-chat"}, "small-chat", "default-chat"},
		"only generate": {map[string]string{"GATEWAY_GENERATE_MODEL": "large-chat"}, "default-chat", "large-chat"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.CondenseModel != tc.condense || cfg.GenerateModel != tc.generate {
				t.Errorf("CondenseModel %q, GenerateModel %q; want %q, %q",
					cfg.CondenseModel, cfg.GenerateModel, tc.condense, tc.generate)
			}
		})
	}
}

func TestInvalidValues(t *testing.T) {
	_, err := Load(env(map[string]string{
		"LLM_PROVIDER":                     "openai",
		"GATEWAY_OLLAMA_BASE_URL":          "host.docker.internal:11434",
		"GATEWAY_MOCK_CHUNK_DELAY":         "-1s",
		"GATEWAY_DATABASE_URL":             "postgres://u:secretpw@h:bad-port/db",
		"GATEWAY_SHUTDOWN_DELAY":           "-1s",
		"GATEWAY_EMBEDDING_DIMENSIONS":     "0",
		"GATEWAY_EMBEDDING_MAX_BATCH_SIZE": "0",
	}))
	if err == nil {
		t.Fatal("Load accepted invalid values")
	}
	// Every bad variable is reported at once.
	for _, name := range []string{
		"LLM_PROVIDER", "GATEWAY_OLLAMA_BASE_URL", "GATEWAY_MOCK_CHUNK_DELAY", "GATEWAY_DATABASE_URL",
		"GATEWAY_SHUTDOWN_DELAY", "GATEWAY_EMBEDDING_DIMENSIONS", "GATEWAY_EMBEDDING_MAX_BATCH_SIZE",
	} {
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

func TestMaxDeadline(t *testing.T) {
	if DefaultMaxDeadline != 60*time.Second {
		t.Errorf("DefaultMaxDeadline = %v, want 60s", DefaultMaxDeadline)
	}
	valid := map[string]time.Duration{
		"":       DefaultMaxDeadline,
		"30s":    30 * time.Second,
		"1500ms": 1500 * time.Millisecond,
		"2m":     2 * time.Minute,
		"1ms":    time.Millisecond,
	}
	for v, want := range valid {
		cfg, err := Load(env(map[string]string{"GATEWAY_MAX_DEADLINE": v}))
		if err != nil || cfg.MaxDeadline != want {
			t.Errorf("GATEWAY_MAX_DEADLINE=%q: Load() = %v, %v; want %v", v, cfg.MaxDeadline, err, want)
		}
	}
	// Below 1ms the budget is zero in X-Request-Deadline-Ms units.
	for _, v := range []string{"0", "0s", "-1s", "abc", "60", "500us", "999999ns"} {
		_, err := Load(env(map[string]string{"GATEWAY_MAX_DEADLINE": v}))
		if err == nil {
			t.Errorf("GATEWAY_MAX_DEADLINE=%q accepted", v)
			continue
		}
		if !strings.Contains(err.Error(), "GATEWAY_MAX_DEADLINE") {
			t.Errorf("GATEWAY_MAX_DEADLINE=%q: error does not name the variable: %v", v, err)
		}
	}
}

// LGW-45: GATEWAY_SHUTDOWN_DELAY is a Go duration, 5s when unset; 0 disables the pause.
func TestShutdownDelay(t *testing.T) {
	if DefaultShutdownDelay != 5*time.Second {
		t.Errorf("DefaultShutdownDelay = %v, want 5s", DefaultShutdownDelay)
	}
	valid := map[string]struct {
		value string
		want  time.Duration
	}{
		"unset":          {"", DefaultShutdownDelay},
		"zero seconds":   {"0s", 0},
		"bare zero":      {"0", 0},
		"seconds":        {"2s", 2 * time.Second},
		"milliseconds":   {"1500ms", 1500 * time.Millisecond},
		"minutes":        {"1m", time.Minute},
		"one nanosecond": {"1ns", time.Nanosecond},
	}
	for name, tc := range valid {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(map[string]string{"GATEWAY_SHUTDOWN_DELAY": tc.value}))
			if err != nil || cfg.ShutdownDelay != tc.want {
				t.Errorf("GATEWAY_SHUTDOWN_DELAY=%q: Load() = %v, %v; want %v", tc.value, cfg.ShutdownDelay, err, tc.want)
			}
		})
	}

	invalid := map[string]struct {
		value string
		want  string // in the error, besides the variable name
	}{
		"negative":            {"-1s", `must not be negative, got "-1s"`},
		"negative nanosecond": {"-1ns", `must not be negative, got "-1ns"`},
		"not a duration":      {"abc", "invalid duration"},
		"no unit":             {"5", "missing unit"},
		"unknown unit":        {"1d", "unknown unit"},
	}
	for name, tc := range invalid {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(map[string]string{"GATEWAY_SHUTDOWN_DELAY": tc.value}))
			if err == nil {
				t.Fatalf("GATEWAY_SHUTDOWN_DELAY=%q accepted", tc.value)
			}
			if !strings.Contains(err.Error(), "GATEWAY_SHUTDOWN_DELAY: ") {
				t.Errorf("GATEWAY_SHUTDOWN_DELAY=%q: error does not name the variable: %v", tc.value, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("GATEWAY_SHUTDOWN_DELAY=%q: error = %v, want it to contain %q", tc.value, err, tc.want)
			}
		})
	}
}

func TestEmbeddingDefaultsByProvider(t *testing.T) {
	cases := map[string]struct {
		provider  string
		wantModel string
	}{
		"default (ollama)": {"", DefaultOllamaEmbeddingModel},
		"explicit ollama":  {"ollama", DefaultOllamaEmbeddingModel},
		"mock":             {"mock", DefaultMockEmbeddingModel},
		"mock upper case":  {"MOCK", DefaultMockEmbeddingModel},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(map[string]string{"LLM_PROVIDER": tc.provider}))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.EmbeddingModel != tc.wantModel {
				t.Errorf("EmbeddingModel = %q, want %q", cfg.EmbeddingModel, tc.wantModel)
			}
			if cfg.EmbeddingDimensions != 768 {
				t.Errorf("EmbeddingDimensions = %d, want 768", cfg.EmbeddingDimensions)
			}
			if cfg.EmbeddingMaxBatchSize != 64 {
				t.Errorf("EmbeddingMaxBatchSize = %d, want 64", cfg.EmbeddingMaxBatchSize)
			}
			if cfg.ServiceToken != "" {
				t.Errorf("ServiceToken = %q, want empty", cfg.ServiceToken)
			}
		})
	}
}

func TestEmbeddingConfigValidation(t *testing.T) {
	t.Run("valid dimensions", func(t *testing.T) {
		for _, tc := range []struct {
			val  string
			want int
		}{
			{"1", 1},
			{"768", 768},
			{"1536", 1536},
			{"16000", MaxEmbeddingDimensions},
		} {
			cfg, err := Load(env(map[string]string{"GATEWAY_EMBEDDING_DIMENSIONS": tc.val}))
			if err != nil || cfg.EmbeddingDimensions != tc.want {
				t.Errorf("GATEWAY_EMBEDDING_DIMENSIONS=%q: Load() = %d, %v; want %d", tc.val, cfg.EmbeddingDimensions, err, tc.want)
			}
		}
	})

	t.Run("invalid dimensions", func(t *testing.T) {
		for name, val := range map[string]string{
			"zero":      "0",
			"negative":  "-1",
			"above max": "16001",
			"non-int":   "abc",
			"float":     "768.5",
			"overflow":  "99999999999999999999999",
		} {
			t.Run(name, func(t *testing.T) {
				_, err := Load(env(map[string]string{"GATEWAY_EMBEDDING_DIMENSIONS": val}))
				if err == nil {
					t.Fatalf("GATEWAY_EMBEDDING_DIMENSIONS=%q accepted", val)
				}
				if !strings.Contains(err.Error(), "GATEWAY_EMBEDDING_DIMENSIONS") {
					t.Errorf("error lacks variable name: %v", err)
				}
			})
		}
	})

	t.Run("valid max batch size", func(t *testing.T) {
		for _, tc := range []struct {
			val  string
			want int
		}{
			{"1", 1},
			{"64", 64},
			{"512", 512},
		} {
			cfg, err := Load(env(map[string]string{"GATEWAY_EMBEDDING_MAX_BATCH_SIZE": tc.val}))
			if err != nil || cfg.EmbeddingMaxBatchSize != tc.want {
				t.Errorf("GATEWAY_EMBEDDING_MAX_BATCH_SIZE=%q: Load() = %d, %v; want %d", tc.val, cfg.EmbeddingMaxBatchSize, err, tc.want)
			}
		}
	})

	t.Run("invalid max batch size", func(t *testing.T) {
		for name, val := range map[string]string{
			"zero":     "0",
			"negative": "-1",
			"non-int":  "many",
			"float":    "64.5",
		} {
			t.Run(name, func(t *testing.T) {
				_, err := Load(env(map[string]string{"GATEWAY_EMBEDDING_MAX_BATCH_SIZE": val}))
				if err == nil {
					t.Fatalf("GATEWAY_EMBEDDING_MAX_BATCH_SIZE=%q accepted", val)
				}
				if !strings.Contains(err.Error(), "GATEWAY_EMBEDDING_MAX_BATCH_SIZE") {
					t.Errorf("error lacks variable name: %v", err)
				}
			})
		}
	})
}
