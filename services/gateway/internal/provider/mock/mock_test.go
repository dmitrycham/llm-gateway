package mock

import (
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

func req(model, text string) provider.ChatRequest {
	return provider.ChatRequest{
		Model: model,
		Messages: []provider.Message{
			{Role: provider.RoleSystem, Content: "be brief"},
			{Role: provider.RoleUser, Content: text},
		},
	}
}

// drain reads the stream to its end and returns the text and the final error.
func drain(t *testing.T, s provider.ChatStream) (string, error) {
	t.Helper()
	var b strings.Builder
	for {
		c, err := s.Recv()
		if err != nil {
			return b.String(), err
		}
		b.WriteString(c)
	}
}

func classOf(t *testing.T, err error) provider.Class {
	t.Helper()
	var pe *provider.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is not a *provider.Error", err)
	}
	return pe.Class
}

func TestGenerateIsDeterministic(t *testing.T) {
	a := New(0)
	r := req(ModelEcho, "what is two plus two")
	first, err := a.Generate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.Generate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Mock answer: what is two plus two"; first.Content != want {
		t.Errorf("content = %q, want %q", first.Content, want)
	}
	if first.Content != second.Content {
		t.Errorf("answers differ: %q vs %q", first.Content, second.Content)
	}
	if first.FinishReason != provider.FinishStop || first.Provider != "mock" || first.Model != ModelEcho {
		t.Errorf("result = %+v", first)
	}
	if first.UsageSource != provider.UsageEstimated || first.Usage.InputTokens != 7 || first.Usage.OutputTokens != 7 {
		t.Errorf("usage = %+v (%s), want 7/7 estimated", first.Usage, first.UsageSource)
	}
}

func TestStreamMatchesGenerate(t *testing.T) {
	a := New(time.Millisecond)
	r := req(ModelEcho, "hello there")
	plain, err := a.Generate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.Stream(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text, err := drain(t, s)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("stream ended with %v, want io.EOF", err)
	}
	if text != plain.Content || s.Result().Content != plain.Content {
		t.Errorf("stream text %q / result %q, want %q", text, s.Result().Content, plain.Content)
	}
	if s.Result().FinishReason != provider.FinishStop {
		t.Errorf("finish = %q", s.Result().FinishReason)
	}
	if _, err := s.Recv(); !errors.Is(err, io.EOF) {
		t.Errorf("Recv after the end = %v, want io.EOF again", err)
	}
}

func TestMaxOutputTokensTruncates(t *testing.T) {
	r := req(ModelEcho, "one two three four")
	limit := 3
	r.MaxOutputTokens = &limit
	res, err := New(0).Generate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "Mock answer: one" || res.FinishReason != provider.FinishLength {
		t.Errorf("got %q / %q, want truncated with length", res.Content, res.FinishReason)
	}
}

func TestBrokenStream(t *testing.T) {
	s, err := New(0).Stream(t.Context(), req(ModelBrokenStream, "tell me a story"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text, err := drain(t, s)
	if !errors.Is(err, provider.ErrStreamBroken) {
		t.Fatalf("stream ended with %v, want ErrStreamBroken", err)
	}
	if text != "Mock answer:" {
		t.Errorf("text before the break = %q, want two chunks", text)
	}
	if c := classOf(t, err); c != provider.ClassProviderError {
		t.Errorf("class = %s", c)
	}

	if _, err := New(0).Generate(t.Context(), req(ModelBrokenStream, "x")); classOf(t, err) != provider.ClassProviderError {
		t.Errorf("plain broken-stream call = %v, want provider_error", err)
	}
}

func TestErrorAndUnknownModels(t *testing.T) {
	a := New(0)
	if _, err := a.Stream(t.Context(), req(ModelError, "x")); classOf(t, err) != provider.ClassProviderUnavailable {
		t.Errorf("error model stream = %v", err)
	}
	if _, err := a.Generate(t.Context(), req(ModelError, "x")); classOf(t, err) != provider.ClassProviderUnavailable {
		t.Errorf("error model plain = %v", err)
	}
	_, err := a.Generate(t.Context(), req("nope", "x"))
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.Class != provider.ClassProviderError || pe.Retryable {
		t.Errorf("unknown model = %v, want a non-retryable provider_error", err)
	}
}

// The error model fails before any call is made, so a retry cannot double-bill.
func TestErrorModelNotSent(t *testing.T) {
	a := New(0)
	_, plainErr := a.Generate(t.Context(), req(ModelError, "x"))
	_, streamErr := a.Stream(t.Context(), req(ModelError, "x"))
	for mode, err := range map[string]error{"plain": plainErr, "stream": streamErr} {
		var pe *provider.Error
		if !errors.As(err, &pe) || !pe.NotSent || !pe.Retryable || pe.Class != provider.ClassProviderUnavailable {
			t.Errorf("%s error model = %+v, want a retryable provider_unavailable with NotSent", mode, err)
		}
	}
}

func TestDeadlineAndCancel(t *testing.T) {
	a := New(time.Hour) // every chunk waits on the context

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := a.Generate(ctx, req(ModelEcho, "x")); classOf(t, err) != provider.ClassTimeout {
		t.Errorf("plain past the deadline = %v, want timeout", err)
	}

	ctx, cancel = context.WithCancel(t.Context())
	s, err := a.Stream(ctx, req(ModelEcho, "x"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cancel()
	_, err = s.Recv()
	if classOf(t, err) != provider.ClassCancelled || !errors.Is(err, provider.ErrStreamBroken) {
		t.Errorf("Recv after cancel = %v, want a cancelled broken stream", err)
	}
}

func TestEmbedDeterministicOrderAndUnitLength(t *testing.T) {
	a := New(0)
	texts := []string{"first document", "second document here", "first document"}
	const dims = 10 // non-multiple of 8 exercises the SHA-256 block loop boundary
	res, err := a.Embed(t.Context(), provider.EmbeddingRequest{
		Model:      "embed",
		Texts:      texts,
		Dimensions: dims,
		Operation:  "embed_document",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "mock" || res.Model != "embed" || res.Dimensions != dims {
		t.Errorf("result metadata = %+v", res)
	}
	if res.UsageSource != provider.UsageEstimated || res.Usage.InputTokens != 7 || res.Usage.OutputTokens != 0 {
		t.Errorf("usage = %+v (%s), want input=7 output=0 estimated", res.Usage, res.UsageSource)
	}
	if len(res.Vectors) != len(texts) {
		t.Fatalf("got %d vectors, want %d", len(res.Vectors), len(texts))
	}
	for i, vec := range res.Vectors {
		if len(vec) != dims {
			t.Fatalf("vector %d length = %d, want %d", i, len(vec), dims)
		}
		var sumSq float64
		for _, v := range vec {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				t.Fatalf("vector %d has non-finite value %v", i, v)
			}
			sumSq += v * v
		}
		if norm := math.Sqrt(sumSq); math.Abs(norm-1) > 1e-9 {
			t.Errorf("vector %d L2 norm = %v, want 1", i, norm)
		}
	}
	if !slices.Equal(res.Vectors[0], res.Vectors[2]) {
		t.Error("identical texts produced different vectors")
	}
	if slices.Equal(res.Vectors[0], res.Vectors[1]) {
		t.Error("distinct texts produced identical vectors")
	}

	// Reversing input order reverses output vector order deterministically.
	rev, err := a.Embed(t.Context(), provider.EmbeddingRequest{
		Model:      "embed",
		Texts:      []string{"second document here", "first document"},
		Dimensions: dims,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rev.Vectors[0], res.Vectors[1]) || !slices.Equal(rev.Vectors[1], res.Vectors[0]) {
		t.Error("reversing input order did not preserve text-to-vector mapping")
	}

	// Dimension 768 (default) also produces exact length and unit norm.
	res768, err := a.Embed(t.Context(), provider.EmbeddingRequest{
		Model:      "embed",
		Texts:      []string{"query"},
		Dimensions: 768,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res768.Vectors) != 1 || len(res768.Vectors[0]) != 768 {
		t.Fatalf("768-dim result = %d vectors of len %d", len(res768.Vectors), len(res768.Vectors[0]))
	}
}

func TestEmbedErrors(t *testing.T) {
	t.Run("error model is retryable NotSent", func(t *testing.T) {
		_, err := New(0).Embed(t.Context(), provider.EmbeddingRequest{
			Model: ModelError, Texts: []string{"hello"}, Dimensions: 8,
		})
		var pe *provider.Error
		if !errors.As(err, &pe) || pe.Class != provider.ClassProviderUnavailable || !pe.Retryable || !pe.NotSent {
			t.Errorf("Embed(error) = %+v, want retryable provider_unavailable with NotSent", err)
		}
	})

	for name, dims := range map[string]int{"zero": 0, "negative": -5} {
		t.Run("invalid dimensions "+name, func(t *testing.T) {
			_, err := New(0).Embed(t.Context(), provider.EmbeddingRequest{
				Model: "embed", Texts: []string{"hello"}, Dimensions: dims,
			})
			var pe *provider.Error
			if !errors.As(err, &pe) || pe.Class != provider.ClassProviderError || pe.Retryable {
				t.Errorf("Embed(dims=%d) = %+v, want non-retryable provider_error", dims, err)
			}
		})
	}

	t.Run("cancelled context before call", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := New(0).Embed(ctx, provider.EmbeddingRequest{
			Model: "embed", Texts: []string{"hello"}, Dimensions: 8,
		})
		if classOf(t, err) != provider.ClassCancelled {
			t.Errorf("Embed(cancelled) = %v, want cancelled", err)
		}
	})

	t.Run("deadline exceeded during delay", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		_, err := New(time.Hour).Embed(ctx, provider.EmbeddingRequest{
			Model: "embed", Texts: []string{"hello"}, Dimensions: 8,
		})
		if classOf(t, err) != provider.ClassTimeout {
			t.Errorf("Embed(timeout) = %v, want timeout", err)
		}
	})
}
