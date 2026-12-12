package anthropic

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// TestAnthropicLive calls a real Messages API server: the Claude API, or the
// Anthropic-compatible /v1/messages of a local Ollama. It is skipped unless
// GATEWAY_ANTHROPIC_LIVE_URL is set, so CI never needs a key or a model. It also checks the
// hand-written SSE fixtures of anthropictest against a real server.
//
// GATEWAY_ANTHROPIC_LIVE_KEY is the key (default "ollama", which local Ollama accepts);
// GATEWAY_ANTHROPIC_LIVE_MODEL the model (default: the embedded claude entry's model). For
// local Ollama:
//
//	GATEWAY_ANTHROPIC_LIVE_URL=http://127.0.0.1:11434 GATEWAY_ANTHROPIC_LIVE_MODEL=qwen3.5:4b \
//	  go test -run Live ./internal/provider/anthropic/
//
// It checks no exact text and no cache tokens: neither is stable, and Ollama reports none.
func TestAnthropicLive(t *testing.T) {
	base := os.Getenv("GATEWAY_ANTHROPIC_LIVE_URL")
	if base == "" {
		t.Skip("GATEWAY_ANTHROPIC_LIVE_URL is not set")
	}
	entries, err := catalog.AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	var entry catalog.Entry
	for _, e := range entries {
		if e.Alias == "claude" {
			entry = e
		}
	}
	if entry.Alias == "" {
		t.Fatal("the embedded anthropic entries have no claude")
	}
	key := os.Getenv("GATEWAY_ANTHROPIC_LIVE_KEY")
	if key == "" {
		key = "ollama"
	}
	m := os.Getenv("GATEWAY_ANTHROPIC_LIVE_MODEL")
	if m == "" {
		m = entry.ProviderModel
	}
	a := New(base, key, nil)
	req := provider.ChatRequest{
		Model:    m,
		Messages: []provider.Message{{Role: provider.RoleUser, Content: "Name three prime numbers. Answer in one short line."}},
		// qwen3.5:4b thinks first: with 200 tokens it spent the whole budget on thinking.
		MaxOutputTokens:        ptr(4096),
		ReasoningEffort:        entry.ReasoningEffort,
		DefaultMaxOutputTokens: entry.MaxOutputTokensDefault(),
	}
	mapped := []string{provider.FinishStop, provider.FinishLength, provider.FinishContentFilter}
	checkResult := func(t *testing.T, res provider.ChatResult) {
		t.Helper()
		if !slices.Contains(mapped, res.FinishReason) {
			t.Errorf("finish = %q, want a mapped finish reason", res.FinishReason)
		}
		if res.Content == "" && res.FinishReason != provider.FinishLength {
			t.Error("empty answer")
		}
		if res.Provider != "anthropic" || res.Model != m {
			t.Errorf("provider %q, model %q; want anthropic and %q", res.Provider, res.Model, m)
		}
		if res.UsageSource != provider.UsageFromProvider || res.Usage.InputTokens <= 0 || res.Usage.OutputTokens <= 0 {
			t.Errorf("usage = %+v (%s), want provider counts with input and output", res.Usage, res.UsageSource)
		}
	}

	t.Run("plain", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		res, err := a.Generate(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("model=%s content=%q finish=%s usage=%+v (%s) latency=%s",
			m, res.Content, res.FinishReason, res.Usage, res.UsageSource, res.Latency)
		checkResult(t, res)
	})

	t.Run("stream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		s, err := a.Stream(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		var b strings.Builder
		for {
			c, err := s.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			b.WriteString(c)
		}
		res := s.Result()
		t.Logf("model=%s content=%q finish=%s usage=%+v (%s) latency=%s",
			m, res.Content, res.FinishReason, res.Usage, res.UsageSource, res.Latency)
		if res.Content != b.String() {
			t.Errorf("result content %q, deltas joined %q; want the same", res.Content, b.String())
		}
		checkResult(t, res)
	})
}
