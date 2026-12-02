package mock

import (
	"context"
	"errors"
	"io"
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
