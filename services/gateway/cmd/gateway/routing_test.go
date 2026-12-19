package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The auto rule comes with the embedded claude entry only.
func TestWithAnthropicAutoRule(t *testing.T) {
	maxOut := 100 // a cloud entry needs default_max_output_tokens (LGW-59)
	local := catalog.Entry{Alias: "default-chat", Provider: "mock", ProviderModel: "echo"}
	cloud := catalog.Entry{
		Alias: "default-chat", Provider: "mock", ProviderModel: "echo", Locality: "cloud", DefaultMaxOutputTokens: &maxOut,
	}
	other := catalog.Entry{Alias: "other", Provider: "mock", ProviderModel: "echo"}
	auto := catalog.Entry{Alias: "auto", Provider: "mock", ProviderModel: "echo"}
	cloudM := catalog.Entry{
		Alias: "m-cloud", Provider: "mock", ProviderModel: "echo", Locality: "cloud", DefaultMaxOutputTokens: &maxOut,
	}
	ownRule := catalog.Rule{Alias: "auto", Local: "default-chat", Cloud: "m-cloud"}
	claudeRule := catalog.Rule{Alias: "auto", Local: "default-chat", Cloud: "claude"}
	ownClaude, err := catalog.AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	ownClaude[0].Alias = "my-claude"

	cases := map[string]struct {
		cat   catalog.Catalog
		key   string
		rules []catalog.Rule
	}{
		"key and local default-chat": {
			cat: catalog.Catalog{Models: []catalog.Entry{local}}, key: "k", rules: []catalog.Rule{claudeRule},
		},
		"no key":                {cat: catalog.Catalog{Models: []catalog.Entry{local}}},
		"no default-chat":       {cat: catalog.Catalog{Models: []catalog.Entry{other}}, key: "k"},
		"cloud default-chat":    {cat: catalog.Catalog{Models: []catalog.Entry{cloud}}, key: "k"},
		"a model named auto":    {cat: catalog.Catalog{Models: []catalog.Entry{local, auto}}, key: "k"},
		"own anthropic entries": {cat: catalog.Catalog{Models: []catalog.Entry{local, ownClaude[0]}}, key: "k"},
		"own rule named auto wins": {
			cat: catalog.Catalog{Models: []catalog.Entry{local, cloudM}, Rules: []catalog.Rule{ownRule}},
			key: "k", rules: []catalog.Rule{ownRule},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := withAnthropic(tc.cat, config.Config{AnthropicAPIKey: tc.key})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Rules, tc.rules) {
				t.Errorf("rules = %+v, want %+v", got.Rules, tc.rules)
			}
			for _, e := range got.Models {
				if e.Fallback != "" {
					t.Errorf("%q got an automatic fallback to %q", e.Alias, e.Fallback)
				}
			}
		})
	}
}

// The internal models must keep a candidate under the internal policy, for short and long
// requests; otherwise the gateway stops before it listens.
func TestRunChecksInternalPolicy(t *testing.T) {
	const condense, generate = "GATEWAY_CONDENSE_MODEL", "GATEWAY_GENERATE_MODEL"
	const localOnly, providers = "GATEWAY_INTERNAL_LOCAL_ONLY", "GATEWAY_INTERNAL_ALLOWED_PROVIDERS"
	cases := map[string]struct {
		env     map[string]string
		wantErr []string // none means run gets as far as listening
	}{
		"local_only empties a cloud model": {
			env:     map[string]string{generate: "mock-cloud", localOnly: "true"},
			wantErr: []string{generate, "allows none", "mock-cloud"},
		},
		"provider list empties both": {
			env:     map[string]string{providers: "anthropic"},
			wantErr: []string{condense, generate, "allows none"},
		},
		"unknown alias is not blamed on the policy": {
			env:     map[string]string{condense: "nope", localOnly: "true"},
			wantErr: []string{condense, "not a model or rule"},
		},
		"rule under local_only":       {env: map[string]string{generate: "mock-auto", localOnly: "true"}},
		"rule":                        {env: map[string]string{generate: "mock-auto", condense: "mock-auto"}},
		"cloud model with a fallback": {env: map[string]string{generate: "mock-fallback", localOnly: "true"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tc.env["LLM_PROVIDER"] = "mock"
			errBoom := errors.New("boom")
			listen := func(context.Context, string) (net.Listener, error) { return nil, errBoom }
			err := run(func(k string) string { return tc.env[k] }, slog.New(slog.DiscardHandler), listen)
			if len(tc.wantErr) == 0 {
				if !errors.Is(err, errBoom) {
					t.Fatalf("run() = %v, want the listen error", err)
				}
				return
			}
			if err == nil || errors.Is(err, errBoom) {
				t.Fatalf("run() = %v, want a config error before listening", err)
			}
			for _, s := range tc.wantErr {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("run() = %v, want it to contain %q", err, s)
				}
			}
		})
	}
}

// Embeddings never fall back, so an internal provider list without the embedder's provider
// stops the gateway before it listens. The internal chat runs on claude here, so only the
// embedder can be what the list leaves out.
func TestRunChecksEmbedderPolicy(t *testing.T) {
	const providers = "GATEWAY_INTERNAL_ALLOWED_PROVIDERS"
	cases := map[string]struct {
		llmProvider string // "" leaves LLM_PROVIDER unset: ollama
		providers   string
		localOnly   bool
		wantErr     string // the embedder's provider in the error; "" means run gets as far as listening
	}{
		"list without ollama":      {llmProvider: "ollama", providers: "anthropic", wantErr: "ollama"},
		"list without the default": {providers: "anthropic", wantErr: "ollama"},
		"list without the mock":    {llmProvider: "mock", providers: "anthropic", wantErr: "mock"},
		"only another local one":   {llmProvider: "mock", providers: "anthropic,ollama", wantErr: "mock"},
		"list with ollama":         {llmProvider: "ollama", providers: "anthropic,ollama"},
		"list with the mock":       {llmProvider: "mock", providers: "anthropic,mock"},
		"names in any case":        {llmProvider: "OLLAMA", providers: " Anthropic , Ollama "},
		"no list":                  {llmProvider: "ollama"},
		// The embedder is local, so local_only has nothing to check.
		"local_only without a list": {llmProvider: "ollama", localOnly: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{
				"LLM_PROVIDER":              tc.llmProvider,
				"GATEWAY_ANTHROPIC_API_KEY": "test-key",
				providers:                   tc.providers,
			}
			// local_only refuses claude, so that case keeps the default local models.
			if tc.localOnly {
				env["GATEWAY_INTERNAL_LOCAL_ONLY"] = "true"
			} else {
				env["GATEWAY_CONDENSE_MODEL"] = "claude"
				env["GATEWAY_GENERATE_MODEL"] = "claude"
			}
			errBoom := errors.New("boom")
			listened := false
			listen := func(context.Context, string) (net.Listener, error) {
				listened = true
				return nil, errBoom
			}
			err := run(func(k string) string { return env[k] }, slog.New(slog.DiscardHandler), listen)
			if tc.wantErr == "" {
				if !errors.Is(err, errBoom) {
					t.Fatalf("run() = %v, want the listen error", err)
				}
				return
			}
			if err == nil || listened {
				t.Fatalf("run() = %v (listened %t), want a config error before listening", err, listened)
			}
			for _, s := range []string{providers, "LLM_PROVIDER=" + tc.wantErr, "embedding"} {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("run() = %v, want it to contain %q", err, s)
				}
			}
		})
	}
}

func TestRunLogsRouting(t *testing.T) {
	var logs bytes.Buffer
	env := map[string]string{"LLM_PROVIDER": "mock", "GATEWAY_INTERNAL_ALLOWED_PROVIDERS": "mock"}
	listen := func(context.Context, string) (net.Listener, error) { return nil, errors.New("boom") }
	_ = run(func(k string) string { return env[k] }, slog.New(slog.NewJSONHandler(&logs, nil)), listen)
	for _, want := range []string{
		`"msg":"fallback","alias":"mock-fallback","fallback":"mock-cloud"`,
		`"msg":"rule","alias":"mock-auto","local":"default-chat","cloud":"mock-cloud","threshold_chars":12000`,
		`"msg":"internal data policy","local_only":false,"allowed_providers":"mock"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %s:\n%s", want, logs.String())
		}
	}
}

// A rule must keep a candidate for both lengths.
func TestInternalChatConfigRule(t *testing.T) {
	cfg := config.Config{
		CondenseModel: "auto", GenerateModel: "auto", RoutingThresholdChars: 100,
		InternalPolicy: catalog.Policy{LocalOnly: true},
	}
	var lengths []int
	router := routerFunc(func(n int) error {
		lengths = append(lengths, n)
		return nil
	})
	got, err := internalChatConfig(cfg, router)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(lengths, 0) || !slices.Contains(lengths, 101) {
		t.Errorf("checked lengths %v, want a short and an over-threshold request", lengths)
	}
	if got.CondenseModel != "auto" || got.GenerateModel != "auto" || !got.Policy.LocalOnly || got.Router == nil {
		t.Errorf("config = %+v", got)
	}
}

// Bad provider names are refused before the config is read, so before any database call.
func TestIssueKeyRejectsBadProviders(t *testing.T) {
	for _, list := range []string{"azure", "ollama,", "ollama,ollama"} {
		t.Run(list, func(t *testing.T) {
			getenv := func(k string) string {
				t.Errorf("getenv(%q) called", k)
				return ""
			}
			var stdout, stderr bytes.Buffer
			err := issueKey(t.Context(), []string{"--allowed-providers", list}, getenv, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "--allowed-providers") {
				t.Errorf("issueKey = %v, want an --allowed-providers error", err)
			}
		})
	}
}

func TestIssuePolicy(t *testing.T) {
	cases := map[string]struct {
		policy catalog.Policy
		want   string
	}{
		"default": {want: " data_policy=cloud_allowed allowed_providers=all pii_mode=redact"},
		"local only with providers": {
			policy: catalog.Policy{LocalOnly: true, AllowedProviders: []string{"ollama", "mock"}},
			want:   " data_policy=local_only allowed_providers=ollama,mock pii_mode=redact",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeIssuer{appID: uuid.Must(uuid.NewV7()), keyID: uuid.Must(uuid.NewV7())}
			var stdout, stderr bytes.Buffer
			err := issue(t.Context(), f, uuid.Must(uuid.NewV7()), "dev", pii.ModeRedact, tc.policy, &stdout, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			if f.gotPolicy.LocalOnly != tc.policy.LocalOnly ||
				!slices.Equal(f.gotPolicy.AllowedProviders, tc.policy.AllowedProviders) {
				t.Errorf("CreateApplication policy = %+v, want %+v", f.gotPolicy, tc.policy)
			}
			first, _, _ := strings.Cut(stderr.String(), "\n")
			if !strings.HasSuffix(first, tc.want) {
				t.Errorf("stderr line = %q, want it to end with %q", first, tc.want)
			}
		})
	}
}

// The flags reach the database. Needs PostgreSQL (scripts/test-db.sh).
func TestIssueKeyPolicyWithStore(t *testing.T) {
	dsn := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GATEWAY_TEST_DATABASE_URL is not set")
	}
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	getenv := func(k string) string { return map[string]string{"GATEWAY_DATABASE_URL": dsn}[k] }
	var stdout, stderr bytes.Buffer
	if err := issueKey(t.Context(), []string{"--local-only", "--allowed-providers", "Ollama, mock"},
		getenv, &stdout, &stderr); err != nil {
		t.Fatalf("issueKey = %v; stderr %s", err, stderr.String())
	}
	p, err := db.LookupKey(t.Context(), apikey.Hash(strings.TrimSpace(stdout.String())))
	if err != nil {
		t.Fatal(err)
	}
	if !p.Policy.LocalOnly || !slices.Equal(p.Policy.AllowedProviders, []string{"ollama", "mock"}) {
		t.Errorf("policy = %+v", p.Policy)
	}
}

// routerFunc is a router that is given the length of the request's first message.
type routerFunc func(chars int) error

func (f routerFunc) Candidates(_ string, msgs []provider.Message, _ catalog.Policy) ([]provider.Route, error) {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
	}
	return nil, f(n)
}
