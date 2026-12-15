package internalapi_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

func retrier(b *retry.Breakers) *retry.Runner {
	return retry.New(retry.Policy{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}, b)
}

// newRetryChatEnv is newChatEnv with a retry runner.
func newRetryChatEnv(stub *stubChat, r *retry.Runner) *chatEnv {
	e := &chatEnv{stub: stub, rec: &fakeRecorder{}, obs: &fakeObserver{}, logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	route := provider.Route{Entry: localEntry(), Adapter: stub}
	e.h = chatChain(internalapi.NewChat(internalapi.ChatConfig{
		Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
	}, e.rec, e.obs, logger).WithRetry(r))
	return e
}

func newRetryEmbedChain(embedder provider.EmbeddingProvider, rec *fakeRecorder, r *retry.Runner) http.Handler {
	h := internalapi.NewEmbeddings(embedder, defaultConfig(), rec, &fakeObserver{}, slog.New(slog.DiscardHandler))
	return internalapi.Arrival(requestid.Middleware(h.WithRetry(r)))
}

func serverError(msg string) error {
	return provider.FromStatus("ollama", http.StatusInternalServerError, "", msg)
}

// wantRows checks one row per wanted outcome, numbered from 1.
func wantRows(t *testing.T, rec *fakeRecorder, outcomes ...string) {
	t.Helper()
	got := rec.all()
	if len(got) != len(outcomes) {
		t.Fatalf("RecordAttempt calls = %+v, want %d", got, len(outcomes))
	}
	for i, a := range got {
		if int(a.usage.Attempt) != i+1 || int(a.audit.Attempt) != i+1 || a.usage.Outcome != outcomes[i] ||
			a.audit.Outcome != outcomes[i] || a.usage.RequestID != testRequestID || a.ctxErr != nil {
			t.Errorf("row %d = %+v (ctx %v), want attempt %d %s", i, a.usage, a.ctxErr, i+1, outcomes[i])
		}
	}
}

func TestInternalChatRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const leak = "provider-text-quoting-the-prompt"
		stub := &stubChat{}
		stub.fn = func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
			if provider.AttemptFromContext(ctx) == 1 {
				return provider.ChatResult{}, serverError(leak)
			}
			return provider.ChatResult{Content: "ok", Model: req.Model, FinishReason: provider.FinishStop}, nil
		}
		e := newRetryChatEnv(stub, retrier(nil))
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("condense", "")))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body %s", rr.Code, rr.Body)
		}
		wantRows(t, e.rec, store.OutcomeError, store.OutcomeSuccess)
		if strings.Contains(e.logs.String(), leak) {
			t.Errorf("logs hold the provider's error text:\n%s", e.logs)
		}
		if !strings.Contains(e.logs.String(), `"msg":"retrying provider attempt"`) {
			t.Errorf("no retry log:\n%s", e.logs)
		}
	})
}

func TestInternalChatBreakerOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, serverError("boom")
		}}
		e := newRetryChatEnv(stub, retry.New(retry.Policy{MaxAttempts: 1},
			retry.NewBreakers(1, 30*time.Second, nil, nil)))
		serve(e.h, newChatRequest(t.Context(), internalChatBody("condense", ""))) // opens the breaker
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, "")
		if got := rr.Header().Get("Retry-After"); got != "30" {
			t.Errorf("Retry-After = %q, want 30", got)
		}
		if n := len(stub.calls()); n != 1 {
			t.Errorf("provider calls = %d, want 1", n)
		}
		wantRows(t, e.rec, store.OutcomeError)
	})
}

func TestInternalChatCancelWithRetry(t *testing.T) {
	cases := map[string]struct {
		block   bool // the call blocks until its context ends; else it fails and waits
		outcome string
	}{
		"during an attempt":       {true, store.OutcomeCancelled},
		"during the backoff wait": {false, store.OutcomeError},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				time.AfterFunc(time.Second, cancel)
				stub := &stubChat{fn: func(callCtx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
					if tc.block {
						<-callCtx.Done()
						return provider.ChatResult{}, provider.FromContext(callCtx, "ollama")
					}
					return provider.ChatResult{}, provider.FromStatus("ollama", http.StatusInternalServerError, "3", "boom")
				}}
				e := newRetryChatEnv(stub, retrier(nil))
				start := time.Now()
				rr := serve(e.h, newChatRequest(ctx, internalChatBody("condense", "")))
				if rr.Body.Len() != 0 || time.Since(start) != time.Second || len(stub.calls()) != 1 {
					t.Errorf("after %v: body %q, calls %d; want no reply after 1s, one call",
						time.Since(start), rr.Body, len(stub.calls()))
				}
				wantRows(t, e.rec, tc.outcome)
			})
		})
	}
}

func goodEmbedding(req provider.EmbeddingRequest) provider.EmbeddingResult {
	return provider.EmbeddingResult{
		Vectors: [][]float64{{1, 0, 0, 0}}, Provider: "mock", Model: req.Model, Dimensions: 4,
		Usage: provider.Usage{InputTokens: 1}, UsageSource: provider.UsageEstimated,
	}
}

const embedBody = `{"operation":"embed_query","texts":["hello"]}`

func TestEmbeddingsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubEmbedder{fn: func(ctx context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
			if provider.AttemptFromContext(ctx) == 1 {
				return provider.EmbeddingResult{}, serverError("boom")
			}
			return goodEmbedding(req), nil
		}}
		rec := &fakeRecorder{}
		rr := serve(newRetryEmbedChain(stub, rec, retrier(nil)), newValidRequest(t.Context(), embedBody))
		if rr.Code != http.StatusOK || stub.calls != 2 || stub.lastReq.Model != "embed" {
			t.Fatalf("status %d, calls %d, model %q; body %s", rr.Code, stub.calls, stub.lastReq.Model, rr.Body)
		}
		wantRows(t, rec, store.OutcomeError, store.OutcomeSuccess)
	})
}

func TestEmbeddingsMockFaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := &fakeRecorder{}
		h := newRetryEmbedChain(mock.New(0), rec, retrier(nil))
		rr := serve(h, newValidRequest(t.Context(), `{"operation":"embed_query","texts":["mock:fault 500,ok"]}`))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body %s", rr.Code, rr.Body)
		}
		wantRows(t, rec, store.OutcomeError, store.OutcomeSuccess)
	})
}

func TestEmbeddingsAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubEmbedder{fn: func(ctx context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
			if provider.AttemptFromContext(ctx) == 1 {
				<-ctx.Done()
				return provider.EmbeddingResult{}, provider.FromContext(ctx, "mock")
			}
			return goodEmbedding(req), nil
		}}
		rec := &fakeRecorder{}
		r := retry.New(retry.Policy{MaxAttempts: 2, AttemptTimeout: time.Second}, nil)
		rr := serve(newRetryEmbedChain(stub, rec, r), newValidRequest(t.Context(), embedBody))
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d; body %s", rr.Code, rr.Body)
		}
		wantRows(t, rec, store.OutcomeError, store.OutcomeSuccess)
		if code := rec.all()[0].usage.ErrorCode; code != "timeout" {
			t.Errorf("attempt 1 error_code = %q, want timeout", code)
		}
	})
}

// slowRecordDelay is how long the fake recorder takes to store a row. It stays below the 2s
// usage write timeout (usageWriteTimeout), so the delay timer and the write deadline never
// fire at the same fake instant inside synctest.
const slowRecordDelay = 1500 * time.Millisecond

// slowRecordRunner admits a retry after a first failure of a 6s request (the 1ms wait leaves
// the 5s minimum), but the 1.5s insert of the failed attempt then leaves about 4.5s, which is
// below the minimum: no retry.
func slowRecordRunner() *retry.Runner {
	return retry.New(retry.Policy{
		MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, MinAttemptTime: 5 * time.Second,
	}, nil)
}

// When recording a failed attempt uses up the time a retry needs, no attempt starts and the
// attempt just recorded is not recorded a second time.
func TestInternalChatSlowRecordingEndsRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, serverError("boom")
		}}
		e := newRetryChatEnv(stub, slowRecordRunner())
		e.rec.delay = slowRecordDelay
		req := newChatRequest(t.Context(), internalChatBody("condense", ""))
		req.Header.Set(internalapi.DeadlineHeader, "6000")
		rr := serve(e.h, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503; body %s", rr.Code, rr.Body)
		}
		wantRows(t, e.rec, store.OutcomeError)
		if calls, observed := len(stub.calls()), len(e.obs.all()); calls != 1 || observed != 1 {
			t.Errorf("provider calls %d, observed attempts %d; want 1 and 1", calls, observed)
		}
	})
}

func TestEmbeddingsSlowRecordingEndsRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{}, serverError("boom")
		}}
		rec := &fakeRecorder{delay: slowRecordDelay}
		req := newValidRequest(t.Context(), embedBody)
		req.Header.Set(internalapi.DeadlineHeader, "6000")
		rr := serve(newRetryEmbedChain(stub, rec, slowRecordRunner()), req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503; body %s", rr.Code, rr.Body)
		}
		wantRows(t, rec, store.OutcomeError)
		if stub.calls != 1 {
			t.Errorf("provider calls = %d, want 1", stub.calls)
		}
	})
}

// The breaker opens during the retries of one request, after two provider failures: both are
// recorded, the refused third attempt is not. Two provider calls were sent, so the 503 is not
// retryable: a caller that repeated the request could pay for the generation again.
func TestInternalChatBreakerOpensDuringRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, serverError("boom")
		}}
		e := newRetryChatEnv(stub, retrier(retry.NewBreakers(2, 30*time.Second, nil, nil)))
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("condense", "")))
		assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, false, "")
		if got := rr.Header().Get("Retry-After"); got != "30" {
			t.Errorf("Retry-After = %q, want 30", got)
		}
		wantRows(t, e.rec, store.OutcomeError, store.OutcomeError)
		if calls, observed := len(stub.calls()), len(e.obs.all()); calls != 2 || observed != 2 {
			t.Errorf("provider calls %d, observed attempts %d; want 2 and 2", calls, observed)
		}
	})
}

// Same for embeddings: after two sent attempts the refusal is not marked retryable.
func TestEmbeddingsBreakerOpensDuringRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{}, serverError("boom")
		}}
		rec := &fakeRecorder{}
		h := newRetryEmbedChain(stub, rec, retrier(retry.NewBreakers(2, 30*time.Second, nil, nil)))
		rr := serve(h, newValidRequest(t.Context(), embedBody))
		assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, false, "")
		if got := rr.Header().Get("Retry-After"); got != "30" {
			t.Errorf("Retry-After = %q, want 30", got)
		}
		wantRows(t, rec, store.OutcomeError, store.OutcomeError)
		if stub.calls != 2 {
			t.Errorf("provider calls = %d, want 2", stub.calls)
		}
	})
}

// A malformed result is not retried, counts as a breaker failure, and the open breaker
// then refuses without a provider call or a record.
func TestEmbeddingsMalformedResultAndBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubEmbedder{fn: func(context.Context, provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
			return provider.EmbeddingResult{Dimensions: 4}, nil // no vectors
		}}
		rec := &fakeRecorder{}
		h := newRetryEmbedChain(stub, rec, retrier(retry.NewBreakers(1, 30*time.Second, nil, nil)))
		if rr := serve(h, newValidRequest(t.Context(), embedBody)); rr.Code != http.StatusBadGateway {
			t.Errorf("status = %d, want 502; body %s", rr.Code, rr.Body)
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, newValidRequest(t.Context(), embedBody))
		assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, "")
		if got := rr.Header().Get("Retry-After"); got != "30" {
			t.Errorf("Retry-After = %q, want 30", got)
		}
		if stub.calls != 1 {
			t.Errorf("provider calls = %d, want 1", stub.calls)
		}
		wantRows(t, rec, store.OutcomeError)
	})
}
