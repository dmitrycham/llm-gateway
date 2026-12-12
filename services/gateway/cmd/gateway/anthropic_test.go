package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
)

// anthropicMarkerKey is a marker: it must never appear in a log line or an error (AC4).
const anthropicMarkerKey = "sk-ant-startup-marker-9c1e"

// placeholderMarkerKey is a placeholder key, as the mock and local Ollama take (no sk-ant-
// prefix); it must not be logged either.
const placeholderMarkerKey = "placeholder-startup-marker-4b7d"

// writeCatalog writes data as a model catalog and returns its path.
func writeCatalog(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// ownClaudeCatalog has default-chat on the mock and its own anthropic entry, my-claude.
func ownClaudeCatalog(t *testing.T) string {
	t.Helper()
	return writeCatalog(t, `{"models":[
		{"alias":"default-chat","provider":"mock","provider_model":"echo"},
		{"alias":"my-claude","provider":"anthropic","provider_model":"claude-custom","capabilities":["stop"],
		 "locality":"cloud","default_max_output_tokens":1024}]}`)
}

// claudeAliasCatalog uses the alias claude for a mock model and has no anthropic entry.
func claudeAliasCatalog(t *testing.T) string {
	t.Helper()
	return writeCatalog(t, `{"models":[
		{"alias":"default-chat","provider":"mock","provider_model":"echo"},
		{"alias":"claude","provider":"mock","provider_model":"echo"}]}`)
}

// LGW-56: the key turns the embedded claude entry on; without it the catalog is unchanged.
// GATEWAY_ANTHROPIC_MODEL replaces only the embedded entry's model.
func TestWithAnthropic(t *testing.T) {
	const key, model = "GATEWAY_ANTHROPIC_API_KEY", "GATEWAY_ANTHROPIC_MODEL"
	cases := map[string]struct {
		env     map[string]string
		claude  string            // the provider model of the added claude entry; "" means none is added
		models  map[string]string // other aliases and the provider model they must keep
		wantErr []string          // substrings of the error
	}{
		"no key, ollama": {
			env: map[string]string{"LLM_PROVIDER": "ollama"}, models: map[string]string{"default-chat": "qwen3.5:4b"},
		},
		"no key, mock": {
			env: map[string]string{"LLM_PROVIDER": "mock"}, models: map[string]string{"default-chat": "echo"},
		},
		"key, ollama": {
			env:    map[string]string{"LLM_PROVIDER": "ollama", key: anthropicMarkerKey},
			claude: "claude-opus-5-5", models: map[string]string{"default-chat": "qwen3.5:4b"},
		},
		"key, mock": {
			env:    map[string]string{"LLM_PROVIDER": "mock", key: anthropicMarkerKey},
			claude: "claude-opus-5-5", models: map[string]string{"default-chat": "echo"},
		},
		"key and model": {
			env:    map[string]string{"LLM_PROVIDER": "ollama", key: anthropicMarkerKey, model: "qwen3.5:4b"},
			claude: "qwen3.5:4b", models: map[string]string{"default-chat": "qwen3.5:4b"},
		},
		"model without key changes nothing": {
			env: map[string]string{"LLM_PROVIDER": "mock", model: "qwen3.5:4b"}, models: map[string]string{"default-chat": "echo"},
		},
		"own anthropic entry, key": {
			env:    map[string]string{"GATEWAY_MODEL_CATALOG": ownClaudeCatalog(t), key: anthropicMarkerKey},
			models: map[string]string{"default-chat": "echo", "my-claude": "claude-custom"},
		},
		"own anthropic entry, key and model": {
			env: map[string]string{
				"GATEWAY_MODEL_CATALOG": ownClaudeCatalog(t), key: anthropicMarkerKey, model: "qwen3.5:4b",
			},
			models: map[string]string{"default-chat": "echo", "my-claude": "claude-custom"},
		},
		"own anthropic entry, no key": {
			env:     map[string]string{"GATEWAY_MODEL_CATALOG": ownClaudeCatalog(t)},
			wantErr: []string{key, "my-claude"},
		},
		"alias claude taken, key": {
			env:     map[string]string{"GATEWAY_MODEL_CATALOG": claudeAliasCatalog(t), key: anthropicMarkerKey},
			wantErr: []string{`duplicate alias "claude"`},
		},
		"alias claude taken, no key": {
			env:    map[string]string{"GATEWAY_MODEL_CATALOG": claudeAliasCatalog(t)},
			models: map[string]string{"default-chat": "echo", "claude": "echo"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.Load(func(k string) string { return tc.env[k] })
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := catalog.Load(cfg.LLMProvider, cfg.ModelCatalog)
			if err != nil {
				t.Fatal(err)
			}
			got, err := withAnthropic(loaded, cfg)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("withAnthropic = %v, want an error", got.Aliases())
				}
				for _, s := range tc.wantErr {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("error %q lacks %q", err, s)
					}
				}
				if strings.Contains(err.Error(), anthropicMarkerKey) {
					t.Errorf("error holds the key: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("withAnthropic = %v", err)
			}
			for alias, providerModel := range tc.models {
				if e, ok := got.Lookup(alias); !ok || e.ProviderModel != providerModel {
					t.Errorf("%s = %+v (found %v), want provider model %s", alias, e, ok, providerModel)
				}
			}
			added := 0
			if tc.claude != "" {
				added = 1
				e, ok := got.Lookup("claude")
				if !ok || e.Provider != catalog.ProviderAnthropic || e.ProviderModel != tc.claude || !e.Cloud() {
					t.Errorf("claude = %+v (found %v), want a cloud anthropic entry with model %s", e, ok, tc.claude)
				}
			} else if e, ok := got.Lookup("claude"); ok && e.Provider == catalog.ProviderAnthropic {
				t.Errorf("claude = %+v, want no embedded claude entry", e)
			}
			if len(got.Models) != len(loaded.Models)+added {
				t.Errorf("aliases = %v, want the %d loaded ones plus %d", got.Aliases(), len(loaded.Models), added)
			}
		})
	}
	// GATEWAY_ANTHROPIC_MODEL changed a copy: the embedded entry keeps its model.
	entries, err := catalog.AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	if entries[0].ProviderModel != "claude-opus-5-5" {
		t.Errorf("embedded claude model = %q after the override, want claude-opus-5-5", entries[0].ProviderModel)
	}
}

// LGW-56 through run: a catalog that needs the key, or an alias clash, stops the gateway
// before it listens; otherwise it starts and logs the Claude base URL's host (with a warning
// when it is not the Claude API), and never the key, not even at debug level.
func TestRunWithClaude(t *testing.T) {
	const key = "GATEWAY_ANTHROPIC_API_KEY"
	cases := map[string]struct {
		env     map[string]string
		listens bool     // run gets as far as listening
		wantErr []string // substrings of the error when it does not listen
		logs    []string // substrings of the log
		noLogs  []string
	}{
		"no key": {
			env: map[string]string{"LLM_PROVIDER": "mock"}, listens: true,
			noLogs: []string{`"alias":"claude"`, `"msg":"anthropic`},
		},
		"key, Claude API": {
			env: map[string]string{"LLM_PROVIDER": "mock", key: anthropicMarkerKey}, listens: true,
			logs: []string{
				`"msg":"model","alias":"claude","provider":"anthropic","provider_model":"claude-opus-5-5"`,
				`"level":"INFO","msg":"anthropic","base_url_host":"api.anthropic.com"`,
			},
			noLogs: []string{"anthropic base URL overridden"},
		},
		"key, Claude API with a trailing slash": {
			env: map[string]string{
				"LLM_PROVIDER": "mock", key: anthropicMarkerKey, "GATEWAY_ANTHROPIC_BASE_URL": "https://api.anthropic.com/",
			},
			listens: true, noLogs: []string{"anthropic base URL overridden"},
		},
		// The mock and local Ollama take placeholder keys, which may go over http to any host.
		"placeholder key, mock server": {
			env: map[string]string{
				"LLM_PROVIDER": "mock", key: placeholderMarkerKey, "GATEWAY_ANTHROPIC_BASE_URL": "http://mock-claude:8080",
			},
			listens: true,
			logs:    []string{`"level":"WARN","msg":"anthropic base URL overridden","base_url_host":"mock-claude:8080"`},
		},
		"placeholder key, local ollama": {
			env: map[string]string{
				"LLM_PROVIDER": "ollama", key: placeholderMarkerKey,
				"GATEWAY_ANTHROPIC_BASE_URL": "http://host.docker.internal:11434", "GATEWAY_ANTHROPIC_MODEL": "qwen3.5:4b",
			},
			listens: true,
			logs: []string{
				`"msg":"model","alias":"claude","provider":"anthropic","provider_model":"qwen3.5:4b"`,
				`"msg":"anthropic base URL overridden","base_url_host":"host.docker.internal:11434"`,
			},
		},
		// A real key (sk-ant-...) over plaintext http to another host stops the gateway
		// before it listens; to a loopback host it may.
		"real key, mock server over http": {
			env: map[string]string{
				"LLM_PROVIDER": "mock", key: anthropicMarkerKey, "GATEWAY_ANTHROPIC_BASE_URL": "http://mock-claude:8080",
			},
			wantErr: []string{"GATEWAY_ANTHROPIC_BASE_URL"},
		},
		"real key, docker host over http": {
			env: map[string]string{
				"LLM_PROVIDER": "ollama", key: anthropicMarkerKey,
				"GATEWAY_ANTHROPIC_BASE_URL": "http://host.docker.internal:11434", "GATEWAY_ANTHROPIC_MODEL": "qwen3.5:4b",
			},
			wantErr: []string{"GATEWAY_ANTHROPIC_BASE_URL"},
		},
		// Only the exact lowercase localhost skips an HTTP_PROXY, so other spellings are refused.
		"real key, LOCALHOST over http": {
			env: map[string]string{
				"LLM_PROVIDER": "mock", key: anthropicMarkerKey, "GATEWAY_ANTHROPIC_BASE_URL": "http://LOCALHOST:11434",
			},
			wantErr: []string{"GATEWAY_ANTHROPIC_BASE_URL"},
		},
		"real key, localhost over http": {
			env: map[string]string{
				"LLM_PROVIDER": "mock", key: anthropicMarkerKey, "GATEWAY_ANTHROPIC_BASE_URL": "http://localhost:11434",
			},
			listens: true,
			logs:    []string{`"msg":"anthropic base URL overridden","base_url_host":"localhost:11434"`},
		},
		"real key, loopback over http": {
			env: map[string]string{
				"LLM_PROVIDER": "mock", key: anthropicMarkerKey, "GATEWAY_ANTHROPIC_BASE_URL": "http://127.0.0.1:11434",
			},
			listens: true,
			logs:    []string{`"msg":"anthropic base URL overridden","base_url_host":"127.0.0.1:11434"`},
		},
		"generate on claude with the key": {
			env:     map[string]string{"LLM_PROVIDER": "mock", key: anthropicMarkerKey, "GATEWAY_GENERATE_MODEL": "claude"},
			listens: true, logs: []string{`"condense_model":"default-chat","generate_model":"claude"`},
		},
		"generate on claude without the key": {
			env:     map[string]string{"LLM_PROVIDER": "mock", "GATEWAY_GENERATE_MODEL": "claude"},
			wantErr: []string{"GATEWAY_GENERATE_MODEL", "claude"},
		},
		"own anthropic entry without the key": {
			env:     map[string]string{"GATEWAY_MODEL_CATALOG": ownClaudeCatalog(t)},
			wantErr: []string{key, "my-claude"},
		},
		"own anthropic entry with the key": {
			env:     map[string]string{"GATEWAY_MODEL_CATALOG": ownClaudeCatalog(t), key: anthropicMarkerKey},
			listens: true, logs: []string{`"alias":"my-claude","provider":"anthropic"`}, noLogs: []string{`"alias":"claude"`},
		},
		"alias claude taken, with the key": {
			env:     map[string]string{"GATEWAY_MODEL_CATALOG": claudeAliasCatalog(t), key: anthropicMarkerKey},
			wantErr: []string{`duplicate alias "claude"`},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			errBoom := errors.New("boom")
			listen := func(context.Context, string) (net.Listener, error) {
				if !tc.listens {
					t.Error("run listened despite a bad Claude setup")
				}
				return nil, errBoom
			}
			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			err := run(func(k string) string { return tc.env[k] }, logger, listen)
			switch {
			case tc.listens && !errors.Is(err, errBoom):
				t.Fatalf("run() = %v, want the listen error", err)
			case !tc.listens:
				if err == nil || errors.Is(err, errBoom) {
					t.Fatalf("run() = %v, want a startup error", err)
				}
				for _, s := range tc.wantErr {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("run() = %v, want it to contain %q", err, s)
					}
				}
			}
			out := logs.String()
			for _, k := range []string{anthropicMarkerKey, placeholderMarkerKey} {
				if strings.Contains(err.Error(), k) {
					t.Errorf("run() error holds the key: %v", err)
				}
				if strings.Contains(out, k) {
					t.Errorf("the log holds the key:\n%s", out)
				}
			}
			for _, s := range tc.logs {
				if !strings.Contains(out, s) {
					t.Errorf("log lacks %s:\n%s", s, out)
				}
			}
			for _, s := range tc.noLogs {
				if strings.Contains(out, s) {
					t.Errorf("log has %s:\n%s", s, out)
				}
			}
		})
	}
}
