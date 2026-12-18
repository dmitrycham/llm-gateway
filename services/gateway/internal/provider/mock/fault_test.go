package mock

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

func embedReq(model, text string) provider.EmbeddingRequest {
	return provider.EmbeddingRequest{Model: model, Texts: []string{text}, Dimensions: 4}
}

// calls runs Generate, Stream and Embed with text and returns the error of each.
var calls = map[string]func(ctx context.Context, text string) error{
	"generate": func(ctx context.Context, text string) error {
		_, err := New(0).Generate(ctx, req(ModelEcho, text))
		return err
	},
	"stream": func(ctx context.Context, text string) error {
		s, err := New(0).Stream(ctx, req(ModelEcho, text))
		if err != nil {
			return err
		}
		return s.Close()
	},
	"embed": func(ctx context.Context, text string) error {
		_, err := New(0).Embed(ctx, embedReq("embed", text))
		return err
	},
}

func TestFaultStepsByAttempt(t *testing.T) {
	steps := []struct {
		attempt, status int
		class           provider.Class
		retryAfter      time.Duration
		notSent         bool
	}{
		{1, http.StatusTooManyRequests, provider.ClassRateLimited, time.Second, true}, // refused before any work
		{2, http.StatusInternalServerError, provider.ClassProviderError, 0, false},
		{3, 0, "", 0, false},
		{4, 0, "", 0, false}, // the last step repeats
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			for _, s := range steps {
				err := call(provider.WithAttempt(t.Context(), s.attempt), "mock:fault 429,500,ok")
				if s.status == 0 {
					if err != nil {
						t.Errorf("attempt %d: %v, want success", s.attempt, err)
					}
					continue
				}
				pe, ok := errors.AsType[*provider.Error](err)
				if !ok || pe.Status != s.status || pe.Class != s.class || !pe.Retryable || pe.RetryAfter != s.retryAfter || pe.NotSent != s.notSent {
					t.Errorf("attempt %d: %+v, want retryable %s %d with NotSent %v", s.attempt, err, s.class, s.status, s.notSent)
				}
			}
		})
	}
}

func TestFaultOverloaded(t *testing.T) {
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			pe, ok := errors.AsType[*provider.Error](call(t.Context(), "mock:fault 529"))
			if !ok || pe.Status != 529 || pe.Class != provider.ClassProviderUnavailable || !pe.Retryable || !pe.NotSent {
				t.Errorf("error = %+v, want unsent provider_unavailable 529", pe)
			}
		})
	}
}

func TestFaultTimeoutStep(t *testing.T) {
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				start := time.Now()
				err := call(ctx, "mock:fault timeout")
				if time.Since(start) != 3*time.Second || classOf(t, err) != provider.ClassTimeout {
					t.Errorf("after %v: %v; want a timeout when the context ends", time.Since(start), err)
				}

				ctx2, cancel2 := context.WithCancel(t.Context())
				defer cancel2()
				time.AfterFunc(time.Second, cancel2)
				if got := classOf(t, call(ctx2, "mock:fault timeout")); got != provider.ClassCancelled {
					t.Errorf("class = %s, want cancelled", got)
				}
			})
		})
	}
}

func TestFaultSlow(t *testing.T) {
	const text = "mock:fault slow" // answered "Mock answer: mock:fault slow": four chunks
	t.Run("stream", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s, err := New(0).Stream(t.Context(), req(ModelEcho, text))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			for i := range 4 {
				start := time.Now()
				if _, err := s.Recv(); err != nil || time.Since(start) != time.Second {
					t.Errorf("chunk %d after %v: %v; want 1s", i, time.Since(start), err)
				}
			}
			if _, err := s.Recv(); !errors.Is(err, io.EOF) {
				t.Errorf("end = %v, want io.EOF", err)
			}
		})
	})
	t.Run("generate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			res, err := New(0).Generate(t.Context(), req(ModelEcho, text))
			if err != nil || res.Content != "Mock answer: "+text || time.Since(start) != 4*time.Second {
				t.Errorf("%q after %v, %v; want the echo after 4s", res.Content, time.Since(start), err)
			}
		})
	})
	t.Run("embed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			res, err := New(0).Embed(t.Context(), embedReq("embed", text))
			if err != nil || len(res.Vectors) != 1 || time.Since(start) != time.Second {
				t.Errorf("%d vectors after %v, %v; want 1 after 1s", len(res.Vectors), time.Since(start), err)
			}
		})
	})
}

func TestFaultBadDirective(t *testing.T) {
	for _, text := range []string{"mock:fault", "  mock:fault  ", "mock:fault 418", "mock:fault ok,secretword", "mock:fault 429,,ok"} {
		for name, call := range calls {
			t.Run(name+" "+text, func(t *testing.T) {
				err := call(t.Context(), text)
				pe, ok := errors.AsType[*provider.Error](err)
				if !ok || pe.Class != provider.ClassProviderError || pe.Retryable || pe.Status != http.StatusBadRequest {
					t.Fatalf("error = %+v, want a non-retryable 400", err)
				}
				if strings.Contains(err.Error(), "secretword") || strings.Contains(err.Error(), "418") {
					t.Errorf("error quotes the user text: %v", err)
				}
			})
		}
	}
}

func TestFaultDirectiveNotApplied(t *testing.T) {
	a := New(0)
	for _, text := range []string{"please mock:fault 500", "mock:faulty 500"} {
		if res, err := a.Generate(t.Context(), req(ModelEcho, text)); err != nil || res.Content != "Mock answer: "+text {
			t.Errorf("%q: %q, %v; want the echo", text, res.Content, err)
		}
	}
	// Only the last user message counts.
	r := req(ModelEcho, "mock:fault 500")
	r.Messages = append(r.Messages, provider.Message{Role: provider.RoleUser, Content: "hello"})
	if _, err := a.Generate(t.Context(), r); err != nil {
		t.Errorf("earlier directive applied: %v", err)
	}
	// Only the first text of an embedding request counts.
	e := embedReq("embed", "hello")
	e.Texts = append(e.Texts, "mock:fault 500")
	if _, err := a.Embed(t.Context(), e); err != nil {
		t.Errorf("directive in the second text applied: %v", err)
	}
	// The other models ignore it.
	_, err := a.Generate(t.Context(), req(ModelError, "mock:fault ok"))
	if classOf(t, err) != provider.ClassProviderUnavailable {
		t.Errorf("error model = %v", err)
	}
	if _, err := a.Embed(t.Context(), embedReq(ModelError, "mock:fault ok")); err == nil {
		t.Error("embed error model succeeded")
	}
	s, err := a.Stream(t.Context(), req(ModelBrokenStream, "mock:fault 500"))
	if err != nil {
		t.Fatalf("broken-stream applied the directive: %v", err)
	}
	defer s.Close()
	if _, err := drain(t, s); !errors.Is(err, provider.ErrStreamBroken) {
		t.Errorf("broken-stream ended with %v", err)
	}
}

// The package comment limits the broken-stream exception to chat: Embed serves that model
// like any other (valid dimensions) and applies the directive, while the error model ignores
// it in both chat and embeddings.
func TestFaultDirectiveScopeByModel(t *testing.T) {
	a := New(0)
	ctx := provider.WithAttempt(t.Context(), 1)

	_, err := a.Embed(ctx, embedReq(ModelBrokenStream, "mock:fault 500"))
	if pe, ok := errors.AsType[*provider.Error](err); !ok || pe.Status != http.StatusInternalServerError || !pe.Retryable {
		t.Errorf("Embed with broken-stream and a fault = %v, want a retryable 500", err)
	}
	if res, err := a.Embed(ctx, embedReq(ModelBrokenStream, "hello")); err != nil || len(res.Vectors) != 1 {
		t.Errorf("Embed with broken-stream and no fault = %+v, %v; want a normal vector", res, err)
	}

	// The error model fails as an outage whatever the directive says, in embeddings and chat.
	for name, call := range map[string]func() error{
		"embed": func() error { _, err := a.Embed(ctx, embedReq(ModelError, "mock:fault ok")); return err },
		"chat":  func() error { _, err := a.Generate(ctx, req(ModelError, "mock:fault ok")); return err },
	} {
		pe, ok := errors.AsType[*provider.Error](call())
		if !ok || pe.Class != provider.ClassProviderUnavailable || pe.Status != 0 {
			t.Errorf("%s with the error model and a directive = %+v, want the plain outage", name, pe)
		}
	}
}
