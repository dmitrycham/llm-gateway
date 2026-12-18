package internalapi_test

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// reset is an attempt that may have reached the provider, with an unknown outcome.
func reset() *provider.Error {
	return &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "ollama"}
}

// limited429 is a real provider 429: refused before any work, so NotSent.
func limited429() *provider.Error {
	return &provider.Error{
		Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: time.Second,
		Provider: "ollama", Status: http.StatusTooManyRequests,
	}
}

// overloaded529 is Claude's 529: refused before any work.
func overloaded529() *provider.Error {
	return &provider.Error{
		Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true, Provider: "ollama", Status: 529,
	}
}

// byAttempt answers attempt n with errs[n-1] and every later attempt with the last one.
func byAttempt(errs ...error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return errs[min(provider.AttemptFromContext(ctx), len(errs))-1]
	}
}

func chatFailing(errs ...error) *stubChat {
	step := byAttempt(errs...)
	return &stubChat{fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, step(ctx)
	}}
}

// A final 429 after an attempt that may have been sent is not retryable (and x-should-retry
// is false); a 429 with nothing sent before stays retryable. Retry-After is kept either way.
func TestInternalChatSentAware429(t *testing.T) {
	cases := map[string]struct {
		errs      []error
		retryable bool
	}{
		"reset, then 429":          {[]error{reset(), limited429()}, false},
		"429 as the first attempt": {[]error{limited429()}, true},
		"529, then 429":            {[]error{overloaded529(), limited429()}, true},
		"429, reset, then 429":     {[]error{limited429(), reset(), limited429()}, false},
	}
	for name, tc := range cases {
		for _, op := range []string{"condense", "generate"} {
			t.Run(name+", "+op, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					e := newRetryChatEnv(chatFailing(tc.errs...), retrier(nil))
					rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(op, "")))
					assertAPIError(t, rr, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, tc.retryable, "")
					if got := rr.Header().Get("Retry-After"); got != "1" {
						t.Errorf("Retry-After = %q, want 1", got)
					}
				})
			})
		}
	}
}

// A 429 attempt does not make a later unsent 529 non-retryable.
func TestInternalChat429ThenOverload(t *testing.T) {
	cases := map[string]struct {
		errs      []error
		retryable bool
	}{
		"429, then 529":        {[]error{limited429(), overloaded529()}, true},
		"reset, 429, then 529": {[]error{reset(), limited429(), overloaded529()}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newRetryChatEnv(chatFailing(tc.errs...), retrier(nil))
				rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
				assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, tc.retryable, "")
			})
		})
	}
}

// The attempt that may have been sent is on the primary; the final 429 is the fallback's.
func TestInternalChatSentAware429FromFallback(t *testing.T) {
	cases := map[string]struct {
		primary   *provider.Error
		retryable bool
	}{
		"primary reset":                  {reset(), false},
		"primary refused before sending": {overloaded529(), true},
		"primary 429":                    {limited429(), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cloud := chatFailing(limited429())
				e := newRoutedEnv(t, "local", catalog.Policy{}, chatFailing(tc.primary), cloud)
				rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
				assertAPIError(t, rr, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, tc.retryable, "")
				if got := rr.Header().Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
				if len(cloud.calls()) == 0 {
					t.Error("the fallback was never called")
				}
			})
		})
	}
}

// Embeddings share the rule: a 429 after a possibly sent attempt is not retryable.
func TestEmbeddingsSentAware429(t *testing.T) {
	cases := map[string]struct {
		errs      []error
		retryable bool
	}{
		"reset, then 429":          {[]error{reset(), limited429()}, false},
		"429 as the first attempt": {[]error{limited429()}, true},
		"529, then 429":            {[]error{overloaded529(), limited429()}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				step := byAttempt(tc.errs...)
				stub := &stubEmbedder{fn: func(ctx context.Context, _ provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
					return provider.EmbeddingResult{}, step(ctx)
				}}
				rr := serve(newRetryEmbedChain(stub, &fakeRecorder{}, retrier(nil)), newValidRequest(t.Context(), embedBody))
				assertAPIError(t, rr, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, tc.retryable, "")
				if got := rr.Header().Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
			})
		})
	}
}
