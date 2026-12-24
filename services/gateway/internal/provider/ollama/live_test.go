package ollama

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// TestOllamaLive calls a real Ollama server. It is skipped unless
// GATEWAY_OLLAMA_LIVE_URL is set (for example http://127.0.0.1:11434), so CI never
// needs a model. The model, reasoning_effort and the two defaults come from default-chat
// in the embedded ollama catalog; GATEWAY_OLLAMA_LIVE_MODEL overrides the model only.
func TestOllamaLive(t *testing.T) {
	base := os.Getenv("GATEWAY_OLLAMA_LIVE_URL")
	if base == "" {
		t.Skip("GATEWAY_OLLAMA_LIVE_URL is not set")
	}
	cat, err := catalog.Load(catalog.ProviderOllama, "")
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := cat.Lookup("default-chat")
	if !ok {
		t.Fatal("embedded ollama catalog has no default-chat")
	}
	m := os.Getenv("GATEWAY_OLLAMA_LIVE_MODEL")
	if m == "" {
		m = entry.ProviderModel
	}
	a := New(base, nil)
	req := provider.ChatRequest{
		Model:           m,
		Messages:        []provider.Message{{Role: provider.RoleUser, Content: "Name three prime numbers. Answer in one short line."}},
		MaxOutputTokens: ptr(400),
		ReasoningEffort: entry.ReasoningEffort,
		Temperature:     entry.DefaultTemperature,
		PresencePenalty: entry.DefaultPresencePenalty,
	}
	// With thinking limited, the short answer must fit the 400-token budget (LGW-40).
	// Without a setting the provider default may think past it, so the finish is not checked.
	checkFinish := func(t *testing.T, finish string) {
		t.Helper()
		if req.ReasoningEffort != "" && finish != provider.FinishStop {
			t.Errorf("finish = %s, want stop with reasoning_effort %q", finish, req.ReasoningEffort)
		}
	}

	t.Run("plain", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		res, err := a.Generate(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("model=%s effort=%q content=%q finish=%s usage=%+v (%s) latency=%s",
			m, req.ReasoningEffort, res.Content, res.FinishReason, res.Usage, res.UsageSource, res.Latency)
		if res.Content == "" && res.FinishReason != provider.FinishLength {
			t.Error("empty answer")
		}
		checkFinish(t, res.FinishReason)
	})

	t.Run("stream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		s, err := a.Stream(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		start, n := time.Now(), 0
		var first time.Duration
		for {
			c, err := s.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				first = time.Since(start)
			}
			n++
			_ = c
		}
		res := s.Result()
		t.Logf("model=%s effort=%q chunks=%d first_chunk=%s content=%q finish=%s usage=%+v (%s) latency=%s",
			m, req.ReasoningEffort, n, first, res.Content, res.FinishReason, res.Usage, res.UsageSource, res.Latency)
		checkFinish(t, res.FinishReason)
		if res.UsageSource != provider.UsageFromProvider {
			t.Errorf("usage source = %s, want provider (include_usage)", res.UsageSource)
		}
	})
}
