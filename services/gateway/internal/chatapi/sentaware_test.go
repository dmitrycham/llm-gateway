package chatapi_test

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// reset is an attempt that may have reached the provider and has an unknown outcome:
// provider_unavailable without NotSent.
func reset() *provider.Error {
	return &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake"}
}

// limited429 is a real provider 429: refused before any work, so NotSent.
func limited429() *provider.Error {
	return &provider.Error{
		Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: time.Second,
		Provider: "fake", Status: http.StatusTooManyRequests,
	}
}

// overloaded529 is Claude's 529: refused before any work.
func overloaded529() *provider.Error {
	return &provider.Error{
		Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true, Provider: "fake", Status: 529,
	}
}

// byAttempt answers the attempt numbered n with errs[n-1] and every later one with the last.
func byAttempt(errs ...error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		return errs[min(provider.AttemptFromContext(ctx), len(errs))-1]
	}
}

func failBy(step func(context.Context) error) func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
	return func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, step(ctx)
	}
}

// A final 429 after an attempt that may have been sent is not safe to repeat, so the reply
// says retryable false (and x-should-retry false); a 429 with nothing sent before stays
// retryable. The Retry-After header is kept in both cases.
func TestSentAware429(t *testing.T) {
	cases := map[string]struct {
		errs      []error
		retryable bool
	}{
		"reset, then 429":           {[]error{reset(), limited429()}, false},
		"429 as the first attempt":  {[]error{limited429()}, true},
		"429 every time":            {[]error{limited429(), limited429(), limited429()}, true},
		"529, then 429":             {[]error{overloaded529(), limited429()}, true},
		"429, reset, then 429":      {[]error{limited429(), reset(), limited429()}, false},
		"reset, reset, then 429":    {[]error{reset(), reset(), limited429()}, false},
		"reset, 529, then 429 last": {[]error{reset(), overloaded529(), limited429()}, false},
	}
	for name, tc := range cases {
		t.Run(name+"/plain", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{retry: retrier(nil), fn: failBy(byAttempt(tc.errs...))})
				rec := e.post(t, chatBody(aliasFake, ""), nil)
				wantError(t, rec, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, "", tc.retryable)
				if got := sent(rec).Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
			})
		})
		t.Run(name+"/stream before the first chunk", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				step := byAttempt(tc.errs...)
				e := newEnv(t, setup{retry: retrier(nil), stream: &streamScript{
					open: func(ctx context.Context) error { return step(ctx) },
				}})
				rec := e.post(t, chatBody(aliasFake, `"stream":true`), nil)
				wantError(t, rec, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, "", tc.retryable)
				if got := sent(rec).Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
			})
		})
		t.Run(name+"/stream first Recv", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				step := byAttempt(tc.errs...)
				e := newEnv(t, setup{retry: retrier(nil), stream: &streamScript{
					recv: func(ctx context.Context, _ int) (string, error) { return "", step(ctx) },
				}})
				rec := e.post(t, chatBody(aliasFake, `"stream":true`), nil)
				wantError(t, rec, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, "", tc.retryable)
			})
		})
	}
}

// A 429 attempt is a refusal before any work, so it does not make a later unsent 529
// non-retryable; a reset before it still does.
func TestSentAware429ThenOverload(t *testing.T) {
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
				e := newEnv(t, setup{retry: retrier(nil), fn: failBy(byAttempt(tc.errs...))})
				rec := e.post(t, chatBody(aliasFake, ""), nil)
				wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", tc.retryable)
			})
		})
	}
}

// The attempt that may have been sent is on the primary; the final 429 comes from the fallback.
func TestSentAware429FromFallback(t *testing.T) {
	cases := map[string]struct {
		primary   *provider.Error
		retryable bool
	}{
		"primary reset":                  {reset(), false},
		"primary refused before sending": {overloaded529(), true},
		"primary 429":                    {limited429(), true},
	}
	for name, tc := range cases {
		t.Run(name+"/plain", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newRouteEnv(t, routeSetup{local: alwaysFail(tc.primary), cloud: alwaysFail(limited429())})
				rec := e.post(t, body("primary", "hi", ""), nil)
				wantError(t, rec, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, "", tc.retryable)
				if got := sent(rec).Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
				if len(e.cloud.calls()) == 0 {
					t.Error("the fallback was never called")
				}
			})
		})
		t.Run(name+"/stream", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newRouteEnv(t, routeSetup{
					localStream: &streamScript{open: func(context.Context) error { return tc.primary }},
					cloudStream: &streamScript{open: func(context.Context) error { return limited429() }},
				})
				rec := e.post(t, body("primary", "hi", `"stream":true`), nil)
				wantError(t, rec, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, "", tc.retryable)
				if got := sent(rec).Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
			})
		})
	}
}
