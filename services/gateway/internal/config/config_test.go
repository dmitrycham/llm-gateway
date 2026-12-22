package config

import (
	"math"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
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
		AnthropicBaseURL:      DefaultAnthropicBaseURL,
		MockChunkDelay:        DefaultMockChunkDelay,
		MaxDeadline:           DefaultMaxDeadline,
		ShutdownDelay:         DefaultShutdownDelay,
		ServiceToken:          "",
		EmbeddingModel:        DefaultOllamaEmbeddingModel,
		EmbeddingDimensions:   DefaultEmbeddingDimensions,
		EmbeddingMaxBatchSize: DefaultEmbeddingMaxBatchSize,
		CondenseModel:         "default-chat",
		GenerateModel:         "default-chat",
		RetryMaxAttempts:      3,
		RetryBaseDelay:        500 * time.Millisecond,
		RetryMaxDelay:         8 * time.Second,
		AttemptTimeout:        25 * time.Second,
		MinAttemptTime:        5 * time.Second,
		BreakerFailures:       5,
		BreakerOpenDuration:   30 * time.Second,
		RoutingThresholdChars: 12000,
		BudgetWorkspace:       store.Limits{USD: "10"},
		BudgetIndexing:        store.Limits{USD: "5"},
		BudgetSite:            store.Limits{USD: "1"},
		BudgetReaperInterval:  30 * time.Second,
		KeyRequestsPerMinute:  60,
	}
	// InternalPolicy holds a slice, so Config is not comparable.
	if !reflect.DeepEqual(cfg, want) {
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
		"GATEWAY_RETRY_MAX_ATTEMPTS":       "4",
		"GATEWAY_RETRY_BASE_DELAY":         "1s",
		"GATEWAY_RETRY_MAX_DELAY":          "10s",
		"GATEWAY_ATTEMPT_TIMEOUT":          "20s",
		"GATEWAY_MIN_ATTEMPT_TIME":         "2s",
		"GATEWAY_BREAKER_FAILURES":         "7",
		"GATEWAY_BREAKER_OPEN_DURATION":    "1m",
		"GATEWAY_BUDGET_WORKSPACE_USD":     "25.5",
		"GATEWAY_BUDGET_WORKSPACE_TOKENS":  "1000000",
		"GATEWAY_BUDGET_INDEXING_USD":      "off",
		"GATEWAY_BUDGET_INDEXING_TOKENS":   "500",
		"GATEWAY_BUDGET_SITE_USD":          "2.5",
		"GATEWAY_BUDGET_SITE_TOKENS":       "300",
		"GATEWAY_BUDGET_REAPER_INTERVAL":   "5s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	workspaceTokens, indexingTokens, siteTokens := int64(1_000_000), int64(500), int64(300)
	want := Config{
		InternalAddr:          ":9999",
		PublicAddr:            ":7777",
		DatabaseURL:           "postgres://gateway_service@db:5433/test?sslmode=disable",
		PostgresAddr:          "db:5433",
		LLMProvider:           "mock",
		ModelCatalog:          "/etc/gateway/models.json",
		OllamaBaseURL:         "http://127.0.0.1:11434",
		AnthropicBaseURL:      DefaultAnthropicBaseURL,
		MockChunkDelay:        0,
		MaxDeadline:           30 * time.Second,
		ShutdownDelay:         2 * time.Second,
		ServiceToken:          "test-svc-token",
		EmbeddingModel:        "custom-embed",
		EmbeddingDimensions:   1536,
		EmbeddingMaxBatchSize: 32,
		CondenseModel:         "small-chat",
		GenerateModel:         "large-chat",
		RetryMaxAttempts:      4,
		RetryBaseDelay:        time.Second,
		RetryMaxDelay:         10 * time.Second,
		AttemptTimeout:        20 * time.Second,
		MinAttemptTime:        2 * time.Second,
		BreakerFailures:       7,
		BreakerOpenDuration:   time.Minute,
		RoutingThresholdChars: DefaultRoutingThresholdChars,
		BudgetWorkspace:       store.Limits{USD: "25.5", Tokens: &workspaceTokens},
		BudgetIndexing:        store.Limits{Tokens: &indexingTokens},
		BudgetSite:            store.Limits{USD: "2.5", Tokens: &siteTokens},
		BudgetReaperInterval:  5 * time.Second,
		KeyRequestsPerMinute:  60,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

// LGW-80: the default request quota of an API key.
func TestKeyRequestsPerMinute(t *testing.T) {
	const name = "GATEWAY_KEY_REQUESTS_PER_MINUTE"
	for value, want := range map[string]int{"": DefaultKeyRequestsPerMinute, "1": 1, "100000": 100_000} {
		t.Run("valid "+value, func(t *testing.T) {
			cfg, err := Load(env(map[string]string{name: value}))
			if err != nil || cfg.KeyRequestsPerMinute != want {
				t.Errorf("Load() = %d, %v; want %d", cfg.KeyRequestsPerMinute, err, want)
			}
		})
	}
	for _, value := range []string{"0", "-1", "100001", "abc", "1.5", "off"} {
		t.Run("invalid "+value, func(t *testing.T) {
			_, err := Load(env(map[string]string{name: value}))
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("Load() = %v, want an error naming %s", err, name)
			}
		})
	}
}

// LGW-57: the retry and breaker settings. Boundary values are accepted; every invalid one
// names its variable.
func TestRetrySettings(t *testing.T) {
	valid := map[string]map[string]string{
		"one attempt":           {"GATEWAY_RETRY_MAX_ATTEMPTS": "1"},
		"ten attempts":          {"GATEWAY_RETRY_MAX_ATTEMPTS": "10"},
		"max delay equals base": {"GATEWAY_RETRY_BASE_DELAY": "2s", "GATEWAY_RETRY_MAX_DELAY": "2s"},
		"1ms attempt timeout":   {"GATEWAY_ATTEMPT_TIMEOUT": "1ms"},
		"no minimum time":       {"GATEWAY_MIN_ATTEMPT_TIME": "0"},
		"breaker disabled":      {"GATEWAY_BREAKER_FAILURES": "0"},
	}
	for name, vars := range valid {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(env(vars)); err != nil {
				t.Errorf("Load(%v) = %v", vars, err)
			}
		})
	}

	invalid := []struct{ name, value string }{
		{"GATEWAY_RETRY_MAX_ATTEMPTS", "0"},
		{"GATEWAY_RETRY_MAX_ATTEMPTS", "11"},
		{"GATEWAY_RETRY_MAX_ATTEMPTS", "many"},
		{"GATEWAY_RETRY_BASE_DELAY", "0"},
		{"GATEWAY_RETRY_BASE_DELAY", "-1s"},
		{"GATEWAY_RETRY_BASE_DELAY", "soon"},
		{"GATEWAY_RETRY_MAX_DELAY", "0"},
		{"GATEWAY_RETRY_MAX_DELAY", "100ms"}, // below the default base delay
		{"GATEWAY_ATTEMPT_TIMEOUT", "0"},
		{"GATEWAY_ATTEMPT_TIMEOUT", "999us"},
		{"GATEWAY_ATTEMPT_TIMEOUT", "25"},
		{"GATEWAY_MIN_ATTEMPT_TIME", "-1ns"},
		{"GATEWAY_BREAKER_FAILURES", "-1"},
		{"GATEWAY_BREAKER_FAILURES", "1.5"},
		{"GATEWAY_BREAKER_OPEN_DURATION", "0"},
		{"GATEWAY_BREAKER_OPEN_DURATION", "-30s"},
	}
	for _, tc := range invalid {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			_, err := Load(env(map[string]string{tc.name: tc.value}))
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Errorf("Load() = %v, want an error naming %s", err, tc.name)
			}
		})
	}

	t.Run("all reported together", func(t *testing.T) {
		names := []string{
			"GATEWAY_RETRY_MAX_ATTEMPTS", "GATEWAY_RETRY_BASE_DELAY", "GATEWAY_RETRY_MAX_DELAY",
			"GATEWAY_ATTEMPT_TIMEOUT", "GATEWAY_MIN_ATTEMPT_TIME", "GATEWAY_BREAKER_FAILURES",
			"GATEWAY_BREAKER_OPEN_DURATION",
		}
		vars := map[string]string{}
		for _, n := range names {
			vars[n] = "-1"
		}
		_, err := Load(env(vars))
		if err == nil {
			t.Fatal("Load accepted invalid values")
		}
		for _, n := range names {
			if !strings.Contains(err.Error(), n) {
				t.Errorf("error lacks %s: %v", n, err)
			}
		}
	})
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

// LGW-56: the three Claude settings. Empty means the default, as Compose passes empty
// strings; the key is trimmed and the model is kept as given.
func TestAnthropicSettings(t *testing.T) {
	cases := map[string]struct {
		env                 map[string]string
		key, baseURL, model string
	}{
		"unset": {nil, "", DefaultAnthropicBaseURL, ""},
		"empty": {
			map[string]string{"GATEWAY_ANTHROPIC_API_KEY": "", "GATEWAY_ANTHROPIC_BASE_URL": "", "GATEWAY_ANTHROPIC_MODEL": ""},
			"", DefaultAnthropicBaseURL, "",
		},
		// Load trims the key, so a key of only blanks counts as unset and Claude stays off.
		"key of only blanks": {
			map[string]string{"GATEWAY_ANTHROPIC_API_KEY": " \t \n"},
			"", DefaultAnthropicBaseURL, "",
		},
		"mock server": {
			map[string]string{"GATEWAY_ANTHROPIC_API_KEY": "mock-key-not-secret", "GATEWAY_ANTHROPIC_BASE_URL": "http://mock-claude:8080"},
			"mock-key-not-secret", "http://mock-claude:8080", "",
		},
		"local ollama": {
			map[string]string{
				"GATEWAY_ANTHROPIC_API_KEY": "ollama", "GATEWAY_ANTHROPIC_BASE_URL": "http://host.docker.internal:11434",
				"GATEWAY_ANTHROPIC_MODEL": "qwen3.5:4b",
			},
			"ollama", "http://host.docker.internal:11434", "qwen3.5:4b",
		},
		"https with a path": {
			map[string]string{"GATEWAY_ANTHROPIC_BASE_URL": "https://proxy.example.com/claude/"},
			"", "https://proxy.example.com/claude/", "",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.AnthropicAPIKey != tc.key || cfg.AnthropicBaseURL != tc.baseURL || cfg.AnthropicModel != tc.model {
				t.Errorf("key set %v, base URL %q, model %q; want key set %v, %q, %q",
					cfg.AnthropicAPIKey != "", cfg.AnthropicBaseURL, cfg.AnthropicModel, tc.key != "", tc.baseURL, tc.model)
			}
		})
	}
	if DefaultAnthropicBaseURL != "https://api.anthropic.com" {
		t.Errorf("DefaultAnthropicBaseURL = %q, want the Claude API", DefaultAnthropicBaseURL)
	}
}

// An invalid base URL names the variable but never quotes the URL: it can hold proxy
// credentials, so it is treated like the DSN.
func TestInvalidAnthropicBaseURL(t *testing.T) {
	const marker = "sk-ant-marker-key-0001"
	for name, v := range map[string]string{
		"no scheme":            "api.anthropic.com",
		"host and port":        "mock-claude:8080",
		"ftp":                  "ftp://api.anthropic.com",
		"no host":              "https://",
		"relative":             "/v1/messages",
		"bad escape":           "http://%zz",
		"ftp with credentials": "ftp://proxyuser:proxy-pass-0004@proxy.example.com/claude",
		"no host, credentials": "https://proxyuser:proxy-pass-0004@",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(map[string]string{"GATEWAY_ANTHROPIC_BASE_URL": v, "GATEWAY_ANTHROPIC_API_KEY": marker}))
			if err == nil {
				t.Fatalf("GATEWAY_ANTHROPIC_BASE_URL=%q accepted", v)
			}
			msg := err.Error()
			if !strings.Contains(msg, "GATEWAY_ANTHROPIC_BASE_URL") {
				t.Errorf("error does not name the variable: %v", err)
			}
			if strings.Contains(msg, marker) {
				t.Errorf("error holds the API key: %v", err)
			}
			if strings.Contains(msg, v) || strings.Contains(msg, "proxy-pass-0004") || strings.Contains(msg, "proxyuser") {
				t.Errorf("error quotes the URL or its credentials: %v", err)
			}
		})
	}
}

// A real Anthropic key (sk-ant-...) never travels over plaintext http to a host other than
// loopback: that combination stops the gateway at startup with an error that names
// GATEWAY_ANTHROPIC_BASE_URL and not the key. Placeholder keys (the mock's, Ollama's) may use
// http to any host, and https is always allowed.
func TestAnthropicPlaintextRealKey(t *testing.T) {
	const realKey = "sk-ant-api03-marker-key-0002"
	cases := map[string]struct {
		key, baseURL string
		rejected     bool
	}{
		"real key, mock server over http":    {realKey, "http://mock-claude:8080", true},
		"real key, docker host over http":    {realKey, "http://host.docker.internal:11434", true},
		"real key, Claude API over http":     {realKey, "http://api.anthropic.com", true},
		"real key, upper-case HTTP scheme":   {realKey, "HTTP://api.anthropic.com", true},
		"real key, private IP over http":     {realKey, "http://10.0.0.5:8080", true},
		"real key, unspecified IP over http": {realKey, "http://0.0.0.0:11434", true},
		"real key, localhost lookalike":      {realKey, "http://localhost.example.com:11434", true},
		"real key, 127 in a host name":       {realKey, "http://127.0.0.1.nip.io:11434", true},
		"real key, IPv6 non-loopback":        {realKey, "http://[2001:db8::1]:11434", true},
		"real key, admin key prefix":         {"sk-ant-admin01-marker-0003", "http://mock-claude:8080", true},
		"real key, Claude API":               {realKey, "https://api.anthropic.com", false},
		"real key, https proxy":              {realKey, "https://proxy.example.com/claude/", false},
		"real key, default URL":              {realKey, "", false},
		// Only the exact lowercase "localhost" is exempt: Go's ProxyFromEnvironment skips the
		// proxy only for that spelling and loopback IPs, so http://LOCALHOST would send the key
		// to an HTTP_PROXY in cleartext.
		"real key, LOCALHOST":                {realKey, "http://LOCALHOST:11434", true},
		"real key, Localhost":                {realKey, "http://Localhost:11434", true},
		"real key, localHost":                {realKey, "http://localHost:11434", true},
		"real key, LOCALHOST without port":   {realKey, "http://LOCALHOST", true},
		"real key, proxy credentials in URL": {realKey, "http://proxyuser:proxy-pass-0005@mock-claude:8080", true},
		"real key, localhost":                {realKey, "http://localhost:11434", false},
		"real key, localhost without port":   {realKey, "http://localhost", false},
		"real key, LOCALHOST over https":     {realKey, "https://LOCALHOST:11434", false},
		"real key, 127.0.0.1":                {realKey, "http://127.0.0.1:11434", false},
		"real key, other 127/8 address":      {realKey, "http://127.10.20.30:8080", false},
		"real key, IPv6 loopback":            {realKey, "http://[::1]:11434", false},
		"real key, IPv4-mapped loopback":     {realKey, "http://[::ffff:127.0.0.1]:11434", false},
		"mock key, mock server over http":    {"mock-key-not-secret", "http://mock-claude:8080", false},
		"ollama key, docker host over http":  {"ollama", "http://host.docker.internal:11434", false},
		"no key, any http host":              {"", "http://mock-claude:8080", false},
		// HTTP header values lose leading blanks on the wire, so the API still gets the key.
		"real key with a leading space, http": {" " + realKey, "http://mock-claude:8080", true},
		"real key with a leading tab, http":   {"\t" + realKey, "http://mock-claude:8080", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(env(map[string]string{"GATEWAY_ANTHROPIC_API_KEY": tc.key, "GATEWAY_ANTHROPIC_BASE_URL": tc.baseURL}))
			if !tc.rejected {
				if err != nil {
					t.Fatalf("Load() = %v, want it accepted", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Load() accepted a real key over http to %s", tc.baseURL)
			}
			if !strings.Contains(err.Error(), "GATEWAY_ANTHROPIC_BASE_URL") {
				t.Errorf("error does not name the variable: %v", err)
			}
			if k := strings.TrimSpace(tc.key); strings.Contains(err.Error(), k) || strings.Contains(err.Error(), k[len("sk-ant-"):]) {
				t.Errorf("error holds the key or its secret part: %v", err)
			}
			// The URL can hold proxy credentials, so the error quotes neither it nor its parts.
			u, perr := url.Parse(tc.baseURL)
			if perr != nil {
				t.Fatalf("test URL %q: %v", tc.baseURL, perr)
			}
			for _, part := range []string{tc.baseURL, u.Host, u.User.String()} {
				if part != "" && strings.Contains(err.Error(), part) {
					t.Errorf("error quotes %q from the URL: %v", part, err)
				}
			}
		})
	}
}

// LLM_PROVIDER picks a whole embedded catalog; Claude is turned on by its key instead.
func TestLLMProviderAnthropicRejected(t *testing.T) {
	for _, v := range []string{"anthropic", "ANTHROPIC"} {
		_, err := Load(env(map[string]string{"LLM_PROVIDER": v, "GATEWAY_ANTHROPIC_API_KEY": "k"}))
		if err == nil || !strings.Contains(err.Error(), "LLM_PROVIDER") {
			t.Errorf("LLM_PROVIDER=%s: Load() = %v, want an LLM_PROVIDER error", v, err)
		}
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

// LGW-59: the default budget limits and the reaper interval. "off" means no limit and an
// empty value means the default; every invalid value names its variable.
func TestBudgetSettings(t *testing.T) {
	tokens := func(n int64) *int64 { return &n }
	valid := map[string]struct {
		env       map[string]string
		workspace store.Limits
		indexing  store.Limits
	}{
		"defaults": {nil, store.Limits{USD: "10"}, store.Limits{USD: "5"}},
		"empty means default": {
			map[string]string{"GATEWAY_BUDGET_WORKSPACE_USD": "", "GATEWAY_BUDGET_WORKSPACE_TOKENS": ""},
			store.Limits{USD: "10"}, store.Limits{USD: "5"},
		},
		"usd off, tokens set": {
			map[string]string{"GATEWAY_BUDGET_WORKSPACE_USD": "off", "GATEWAY_BUDGET_WORKSPACE_TOKENS": "1000"},
			store.Limits{Tokens: tokens(1000)}, store.Limits{USD: "5"},
		},
		"both off is allowed by Load": {
			map[string]string{"GATEWAY_BUDGET_WORKSPACE_USD": "off", "GATEWAY_BUDGET_INDEXING_USD": "off"},
			store.Limits{}, store.Limits{},
		},
		"zero usd":    {map[string]string{"GATEWAY_BUDGET_WORKSPACE_USD": "0"}, store.Limits{USD: "0"}, store.Limits{USD: "5"}},
		"zero tokens": {map[string]string{"GATEWAY_BUDGET_INDEXING_TOKENS": "0"}, store.Limits{USD: "10"}, store.Limits{USD: "5", Tokens: tokens(0)}},
		"max integer part": {
			map[string]string{"GATEWAY_BUDGET_WORKSPACE_USD": "99999999999"}, store.Limits{USD: "99999999999"}, store.Limits{USD: "5"},
		},
		"nine fraction digits": {
			map[string]string{"GATEWAY_BUDGET_WORKSPACE_USD": "0.123456789"}, store.Limits{USD: "0.123456789"}, store.Limits{USD: "5"},
		},
		"max int64 tokens": {
			map[string]string{"GATEWAY_BUDGET_WORKSPACE_TOKENS": "9223372036854775807"},
			store.Limits{USD: "10", Tokens: tokens(math.MaxInt64)}, store.Limits{USD: "5"},
		},
	}
	for name, tc := range valid {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(env(tc.env))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.BudgetWorkspace, tc.workspace) || !reflect.DeepEqual(cfg.BudgetIndexing, tc.indexing) {
				t.Errorf("workspace %+v, indexing %+v; want %+v, %+v",
					cfg.BudgetWorkspace, cfg.BudgetIndexing, tc.workspace, tc.indexing)
			}
		})
	}

	invalid := []struct{ name, value string }{
		{"GATEWAY_BUDGET_WORKSPACE_USD", "1e3"},
		{"GATEWAY_BUDGET_WORKSPACE_USD", "-1"},
		{"GATEWAY_BUDGET_WORKSPACE_USD", "+1"},
		{"GATEWAY_BUDGET_WORKSPACE_USD", "1.0000000001"}, // 10 fraction digits
		{"GATEWAY_BUDGET_WORKSPACE_USD", "123456789012"}, // 12 integer digits
		{"GATEWAY_BUDGET_WORKSPACE_USD", ".5"},
		{"GATEWAY_BUDGET_WORKSPACE_USD", "5."},
		{"GATEWAY_BUDGET_WORKSPACE_USD", "ten"},
		{"GATEWAY_BUDGET_WORKSPACE_USD", "OFF"},
		{"GATEWAY_BUDGET_WORKSPACE_USD", " 1"},
		{"GATEWAY_BUDGET_INDEXING_USD", "$5"},
		{"GATEWAY_BUDGET_WORKSPACE_TOKENS", "-1"},
		{"GATEWAY_BUDGET_WORKSPACE_TOKENS", "+5"},
		{"GATEWAY_BUDGET_WORKSPACE_TOKENS", "1.5"},
		{"GATEWAY_BUDGET_WORKSPACE_TOKENS", "many"},
		{"GATEWAY_BUDGET_WORKSPACE_TOKENS", "9223372036854775808"}, // above int64
		{"GATEWAY_BUDGET_INDEXING_TOKENS", "1e6"},
		{"GATEWAY_BUDGET_SITE_USD", "1e3"},
		{"GATEWAY_BUDGET_SITE_USD", "-1"},
		{"GATEWAY_BUDGET_SITE_USD", "OFF"},
		{"GATEWAY_BUDGET_SITE_USD", "1.0000000001"},
		{"GATEWAY_BUDGET_SITE_TOKENS", "-1"},
		{"GATEWAY_BUDGET_SITE_TOKENS", "1.5"},
		{"GATEWAY_BUDGET_SITE_TOKENS", "9223372036854775808"},
		{"GATEWAY_BUDGET_REAPER_INTERVAL", "0"},
		{"GATEWAY_BUDGET_REAPER_INTERVAL", "-5s"},
		{"GATEWAY_BUDGET_REAPER_INTERVAL", "30"},
		{"GATEWAY_BUDGET_REAPER_INTERVAL", "soon"},
	}
	for _, tc := range invalid {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			_, err := Load(env(map[string]string{tc.name: tc.value}))
			if err == nil || !strings.Contains(err.Error(), tc.name) {
				t.Errorf("Load() = %v, want an error naming %s", err, tc.name)
			}
		})
	}

	// LGW-67: the daily site defaults are read like the workspace pair and do not touch it.
	t.Run("site limits", func(t *testing.T) {
		cases := map[string]struct {
			env  map[string]string
			want store.Limits
		}{
			"default":             {nil, store.Limits{USD: "1"}},
			"empty means default": {map[string]string{"GATEWAY_BUDGET_SITE_USD": "", "GATEWAY_BUDGET_SITE_TOKENS": ""}, store.Limits{USD: "1"}},
			"usd":                 {map[string]string{"GATEWAY_BUDGET_SITE_USD": "0.25"}, store.Limits{USD: "0.25"}},
			"usd off, tokens":     {map[string]string{"GATEWAY_BUDGET_SITE_USD": "off", "GATEWAY_BUDGET_SITE_TOKENS": "900"}, store.Limits{Tokens: tokens(900)}},
			"tokens only added":   {map[string]string{"GATEWAY_BUDGET_SITE_TOKENS": "900"}, store.Limits{USD: "1", Tokens: tokens(900)}},
			"zero tokens":         {map[string]string{"GATEWAY_BUDGET_SITE_TOKENS": "0"}, store.Limits{USD: "1", Tokens: tokens(0)}},
			"both off is allowed by Load": {
				map[string]string{"GATEWAY_BUDGET_SITE_USD": "off", "GATEWAY_BUDGET_SITE_TOKENS": "off"}, store.Limits{},
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				cfg, err := Load(env(tc.env))
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(cfg.BudgetSite, tc.want) {
					t.Errorf("BudgetSite = %+v, want %+v", cfg.BudgetSite, tc.want)
				}
				if !reflect.DeepEqual(cfg.BudgetWorkspace, store.Limits{USD: "10"}) {
					t.Errorf("BudgetWorkspace = %+v, want the default: a site variable must not change it", cfg.BudgetWorkspace)
				}
			})
		}
	})

	t.Run("a valid interval", func(t *testing.T) {
		cfg, err := Load(env(map[string]string{"GATEWAY_BUDGET_REAPER_INTERVAL": "1ms"}))
		if err != nil || cfg.BudgetReaperInterval != time.Millisecond {
			t.Errorf("Load() = %v, %v", cfg.BudgetReaperInterval, err)
		}
	})
}

func TestParseBudgetValues(t *testing.T) {
	if got, err := ParseBudgetUSD("off"); got != "" || err != nil {
		t.Errorf("ParseBudgetUSD(off) = %q, %v", got, err)
	}
	if got, err := ParseBudgetUSD("0.50"); got != "0.50" || err != nil {
		t.Errorf("ParseBudgetUSD(0.50) = %q, %v: the text must stay as written", got, err)
	}
	if got, err := ParseBudgetTokens("off"); got != nil || err != nil {
		t.Errorf("ParseBudgetTokens(off) = %v, %v", got, err)
	}
	if got, err := ParseBudgetTokens("007"); err != nil || got == nil || *got != 7 {
		t.Errorf("ParseBudgetTokens(007) = %v, %v", got, err)
	}
	if _, err := ParseBudgetTokens(""); err == nil {
		t.Error("ParseBudgetTokens(empty) accepted")
	}
	if _, err := ParseBudgetUSD(""); err == nil {
		t.Error("ParseBudgetUSD(empty) accepted")
	}
}
