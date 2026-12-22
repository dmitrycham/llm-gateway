package config_test

import (
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := config.Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := config.Config{
		HTTPAddr:           ":8090",
		InternalAddr:       ":8092",
		ShutdownTimeout:    15 * time.Second,
		LogLevel:           slog.LevelInfo,
		DBMaxConns:         20,
		RedisAddr:          "redis:6379",
		AIServiceURL:       "http://ai-service:8000",
		MessageDeadline:    60 * time.Second,
		DeadlineMargin:     2 * time.Second,
		SessionTTL:         24 * time.Hour,
		HistoryMaxMessages: 6,
		AdminSessionTTL:    8 * time.Hour,
		UploadMaxBytes:     10485760,
		UploadDeadline:     60 * time.Second,
		SessionsPerMinute:  5,
		SessionsPerDay:     30,
		MessagesPerMinute:  10,
		MessagesPerHour:    60,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := config.Load(env(map[string]string{
		"GO_API_HTTP_ADDR":        "127.0.0.1:9000",
		"GO_API_INTERNAL_ADDR":    "127.0.0.1:9001",
		"GO_API_SHUTDOWN_TIMEOUT": "2500ms",
		"GO_API_LOG_LEVEL":        "DEBUG",

		"GO_API_DATABASE_URL":         "postgres://app_service@db:5432/x?sslmode=disable",
		"GO_API_DB_MAX_CONNS":         "7",
		"GO_API_REDIS_ADDR":           "cache:1234",
		"GO_API_AI_SERVICE_URL":       "https://ai.example:9999",
		"GO_API_AI_SERVICE_TOKEN":     "tok-123~!",
		"GO_API_MESSAGE_DEADLINE":     "30s",
		"GO_API_DEADLINE_MARGIN":      "500ms",
		"GO_API_SESSION_TTL":          "2h",
		"GO_API_HISTORY_MAX_MESSAGES": "0",
		"GO_API_ADMIN_SESSION_TTL":    "90m",
		"GO_API_ADMIN_UI_ORIGIN":      "https://admin.example.org",
		"GO_API_UPLOAD_MAX_BYTES":     "2048",
		"GO_API_UPLOAD_DEADLINE":      "90s",
		"GO_API_SESSIONS_PER_MINUTE":  "7",
		"GO_API_SESSIONS_PER_DAY":     "70",
		"GO_API_MESSAGES_PER_MINUTE":  "11",
		"GO_API_MESSAGES_PER_HOUR":    "110",
		"GO_API_TRUSTED_PROXIES":      "10.0.0.0/8",
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := config.Config{
		HTTPAddr:        "127.0.0.1:9000",
		InternalAddr:    "127.0.0.1:9001",
		ShutdownTimeout: 2500 * time.Millisecond,
		LogLevel:        slog.LevelDebug,

		DatabaseURL:        "postgres://app_service@db:5432/x?sslmode=disable",
		DBMaxConns:         7,
		RedisAddr:          "cache:1234",
		AIServiceURL:       "https://ai.example:9999",
		AIServiceToken:     "tok-123~!",
		MessageDeadline:    30 * time.Second,
		DeadlineMargin:     500 * time.Millisecond,
		SessionTTL:         2 * time.Hour,
		HistoryMaxMessages: 0,
		AdminSessionTTL:    90 * time.Minute,
		AdminUIOrigin:      "https://admin.example.org",
		UploadMaxBytes:     2048,
		UploadDeadline:     90 * time.Second,
		SessionsPerMinute:  7,
		SessionsPerDay:     70,
		MessagesPerMinute:  11,
		MessagesPerHour:    110,
		TrustedProxies:     []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load() = %+v, want %+v", cfg, want)
	}
}

func TestInternalAddr(t *testing.T) {
	cases := []struct {
		name string
		vars map[string]string
		want string
	}{
		{"unset", nil, ":8092"},
		{"empty", map[string]string{"GO_API_INTERNAL_ADDR": ""}, ":8092"},
		{"override", map[string]string{"GO_API_INTERNAL_ADDR": "127.0.0.1:1"}, "127.0.0.1:1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Load(env(tc.vars))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.InternalAddr != tc.want || cfg.HTTPAddr != ":8090" {
				t.Errorf("addresses = %q, %q; want %q, :8090", cfg.InternalAddr, cfg.HTTPAddr, tc.want)
			}
			if want := "internal_addr=" + tc.want; !strings.Contains(cfg.String(), want) {
				t.Errorf("String() = %s, want %s", cfg.String(), want)
			}
		})
	}
}

func TestLoadInvalid(t *testing.T) {
	cases := map[string]map[string]string{
		"bad duration":      {"GO_API_SHUTDOWN_TIMEOUT": "15"},
		"zero duration":     {"GO_API_SHUTDOWN_TIMEOUT": "0s"},
		"negative duration": {"GO_API_SHUTDOWN_TIMEOUT": "-1s"},
		"bad level":         {"GO_API_LOG_LEVEL": "verbose"},
		"level offset up":   {"GO_API_LOG_LEVEL": "ERROR+1"},
		"level offset down": {"GO_API_LOG_LEVEL": "info-4"},
		"numeric level":     {"GO_API_LOG_LEVEL": "8"},

		"database url":            {"GO_API_DATABASE_URL": "postgres://u@h:bad-port/db"},
		"pool zero":               {"GO_API_DB_MAX_CONNS": "0"},
		"pool too big":            {"GO_API_DB_MAX_CONNS": "101"},
		"pool not a number":       {"GO_API_DB_MAX_CONNS": "many"},
		"ai url without scheme":   {"GO_API_AI_SERVICE_URL": "ai-service:8000"},
		"ai url other scheme":     {"GO_API_AI_SERVICE_URL": "ftp://ai-service"},
		"ai url without host":     {"GO_API_AI_SERVICE_URL": "http://"},
		"token with space":        {"GO_API_AI_SERVICE_TOKEN": "a b"},
		"token with newline":      {"GO_API_AI_SERVICE_TOKEN": "abc\n"},
		"token not ascii":         {"GO_API_AI_SERVICE_TOKEN": "tokén"},
		"deadline too short":      {"GO_API_MESSAGE_DEADLINE": "4999ms"},
		"deadline too long":       {"GO_API_MESSAGE_DEADLINE": "5m1s"},
		"deadline not a duration": {"GO_API_MESSAGE_DEADLINE": "60"},
		"negative margin":         {"GO_API_DEADLINE_MARGIN": "-1s"},
		"margin not a duration":   {"GO_API_DEADLINE_MARGIN": "x"},
		"margin equal to deadline": {
			"GO_API_DEADLINE_MARGIN": "10s", "GO_API_MESSAGE_DEADLINE": "10s",
		},
		"margin above the default deadline": {"GO_API_DEADLINE_MARGIN": "61s"},
		"ttl too short":                     {"GO_API_SESSION_TTL": "59s"},
		"ttl too long":                      {"GO_API_SESSION_TTL": "721h"},
		"history negative":                  {"GO_API_HISTORY_MAX_MESSAGES": "-1"},
		"history too big":                   {"GO_API_HISTORY_MAX_MESSAGES": "21"},

		"admin ttl too short":         {"GO_API_ADMIN_SESSION_TTL": "4m59s"},
		"admin ttl too long":          {"GO_API_ADMIN_SESSION_TTL": "168h1s"},
		"admin ttl not a duration":    {"GO_API_ADMIN_SESSION_TTL": "8"},
		"origin with a slash":         {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org/"},
		"origin with a path":          {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org/ui"},
		"origin with a query":         {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org?a=1"},
		"origin without a scheme":     {"GO_API_ADMIN_UI_ORIGIN": "admin.example.org"},
		"origin with another scheme":  {"GO_API_ADMIN_UI_ORIGIN": "ftp://admin.example.org"},
		"origin with upper case":      {"GO_API_ADMIN_UI_ORIGIN": "https://Admin.example.org"},
		"origin null":                 {"GO_API_ADMIN_UI_ORIGIN": "null"},
		"origin wildcard":             {"GO_API_ADMIN_UI_ORIGIN": "*"},
		"origin without a host":       {"GO_API_ADMIN_UI_ORIGIN": "https://"},
		"origin with a space":         {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org "},
		"two origins":                 {"GO_API_ADMIN_UI_ORIGIN": "https://a.example,https://b.example"},
		"origin with an empty port":   {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org:"},
		"origin with port 0":          {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org:0"},
		"origin with port over 65535": {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org:65536"},
		"origin with the https port":  {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org:443"},
		"origin with the http port":   {"GO_API_ADMIN_UI_ORIGIN": "http://admin.example.org:80"},
		"origin with port 0443":       {"GO_API_ADMIN_UI_ORIGIN": "https://admin.example.org:0443"},
		"origin with port 08080":      {"GO_API_ADMIN_UI_ORIGIN": "http://admin.example.org:08080"},

		"upload size zero":          {"GO_API_UPLOAD_MAX_BYTES": "0"},
		"upload size negative":      {"GO_API_UPLOAD_MAX_BYTES": "-1"},
		"upload size too big":       {"GO_API_UPLOAD_MAX_BYTES": "104857601"},
		"upload size with a unit":   {"GO_API_UPLOAD_MAX_BYTES": "10MB"},
		"upload deadline too short": {"GO_API_UPLOAD_DEADLINE": "4999ms"},
		"upload deadline too long":  {"GO_API_UPLOAD_DEADLINE": "5m1s"},
		"upload deadline no unit":   {"GO_API_UPLOAD_DEADLINE": "60"},
		"margin equal to the upload deadline": {
			"GO_API_DEADLINE_MARGIN": "10s", "GO_API_UPLOAD_DEADLINE": "10s",
		},
	}
	for name, vars := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := config.Load(env(vars))
			if err == nil {
				t.Fatal("Load() error = nil, want an error")
			}
			for k := range vars {
				if !strings.Contains(err.Error(), k) {
					t.Errorf("error %q does not name %s", err, k)
				}
			}
		})
	}
}

func TestLoadBoundsAreValid(t *testing.T) {
	cases := map[string]map[string]string{
		"lowest": {
			"GO_API_DB_MAX_CONNS": "1", "GO_API_MESSAGE_DEADLINE": "5s", "GO_API_DEADLINE_MARGIN": "0s",
			"GO_API_SESSION_TTL": "1m", "GO_API_HISTORY_MAX_MESSAGES": "0", "GO_API_ADMIN_SESSION_TTL": "5m",
			"GO_API_UPLOAD_MAX_BYTES": "1", "GO_API_UPLOAD_DEADLINE": "5s",
		},
		"highest": {
			"GO_API_DB_MAX_CONNS": "100", "GO_API_MESSAGE_DEADLINE": "5m", "GO_API_DEADLINE_MARGIN": "4m59s",
			"GO_API_SESSION_TTL": "720h", "GO_API_HISTORY_MAX_MESSAGES": "20", "GO_API_ADMIN_SESSION_TTL": "168h",
			"GO_API_UPLOAD_MAX_BYTES": "104857600", "GO_API_UPLOAD_DEADLINE": "5m",
		},
	}
	for name, vars := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := config.Load(env(vars)); err != nil {
				t.Errorf("Load() error = %v", err)
			}
		})
	}
}

func TestAdminUIOrigin(t *testing.T) {
	for _, origin := range []string{
		"", "https://admin.example.org", "http://localhost:5173", "http://127.0.0.1:8091", "http://admin:65535",
		"http://admin.example.org:443", "https://admin.example.org:80", "https://admin.example.org:8443",
	} {
		t.Run(origin, func(t *testing.T) {
			cfg, err := config.Load(env(map[string]string{"GO_API_ADMIN_UI_ORIGIN": origin}))
			if err != nil || cfg.AdminUIOrigin != origin {
				t.Fatalf("AdminUIOrigin = %q, %v; want %q", cfg.AdminUIOrigin, err, origin)
			}
			for _, want := range []string{"admin_ui_origin=" + origin, "admin_session_ttl=8h0m0s"} {
				if !strings.Contains(cfg.String(), want) {
					t.Errorf("String() = %s, want %s", cfg.String(), want)
				}
			}
		})
	}
}

func TestLoadErrorsAndStringHideSecrets(t *testing.T) {
	const secret = "s3cretmarker"
	t.Run("errors", func(t *testing.T) {
		for name, vars := range map[string]map[string]string{
			"database url": {"GO_API_DATABASE_URL": "postgres://u:" + secret + "@h:bad-port/db"},
			"ai url":       {"GO_API_AI_SERVICE_URL": "ftp://u:" + secret + "@h"},
			"token":        {"GO_API_AI_SERVICE_TOKEN": secret + " x"},
			"admin origin": {"GO_API_ADMIN_UI_ORIGIN": "https://u:" + secret + "@admin.example.org"},
		} {
			_, err := config.Load(env(vars))
			if err == nil {
				t.Fatalf("%s: Load() error = nil", name)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error quotes the secret: %v", name, err)
			}
		}
	})
	t.Run("printing", func(t *testing.T) {
		cfg, err := config.Load(env(map[string]string{
			"GO_API_DATABASE_URL":     "postgres://u:" + secret + "@h:5432/db",
			"GO_API_AI_SERVICE_URL":   "http://u:" + secret + "@h",
			"GO_API_AI_SERVICE_TOKEN": secret,
		}))
		if err != nil {
			t.Fatal(err)
		}
		var buf strings.Builder
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "config", cfg, "pointer", &cfg)
		for _, out := range []string{
			cfg.String(), fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg),
			fmt.Sprintf("%v", &cfg), buf.String(),
		} {
			if strings.Contains(out, secret) {
				t.Errorf("output holds the secret: %s", out)
			}
		}
	})
}

func TestLoadReportsAllErrors(t *testing.T) {
	_, err := config.Load(env(map[string]string{
		"GO_API_SHUTDOWN_TIMEOUT": "soon",
		"GO_API_LOG_LEVEL":        "loud",
	}))
	if err == nil || !strings.Contains(err.Error(), "SHUTDOWN_TIMEOUT") ||
		!strings.Contains(err.Error(), "LOG_LEVEL") {
		t.Errorf("Load() error = %v, want both variables named", err)
	}
}
