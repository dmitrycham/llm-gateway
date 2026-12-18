package retry

import (
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// A provider 429 is a refusal before any work (NotSent), exactly like Claude's 529: it does not
// make a later reply "possibly sent", and a final 429 loses NotSent only when an earlier attempt
// may have been sent.
func TestRunRateLimitedNotSent(t *testing.T) {
	cause := errors.New("cause")
	sent500 := func(Attempt) error { return status(http.StatusInternalServerError) }
	limited := func(Attempt) error {
		return provider.FromStatus(testKey.Provider, http.StatusTooManyRequests, "3", "slow down")
	}
	unsent529 := func(Attempt) error { return unsent(cause) }
	// The adapter waits for its attempt timeout and gives up: an unknown outcome.
	timesOut := func(a Attempt) error {
		<-a.Ctx.Done()
		return provider.FromContext(a.Ctx, testKey.Provider)
	}
	cases := map[string]struct {
		maxAttempts int
		steps       []func(Attempt) error // attempt 1, 2, ...; the last one repeats
		wantCalls   int
		wantClass   provider.Class
		wantNotSent bool
	}{
		"429 as the only attempt": {
			maxAttempts: 1, steps: []func(Attempt) error{limited},
			wantCalls: 1, wantClass: provider.ClassRateLimited, wantNotSent: true,
		},
		"429 after a sent attempt": {
			maxAttempts: 2, steps: []func(Attempt) error{sent500, limited},
			wantCalls: 2, wantClass: provider.ClassRateLimited, wantNotSent: false,
		},
		"429 after an attempt timeout": {
			maxAttempts: 2, steps: []func(Attempt) error{timesOut, limited},
			wantCalls: 2, wantClass: provider.ClassRateLimited, wantNotSent: false,
		},
		"429 after a 429": {
			maxAttempts: 2, steps: []func(Attempt) error{limited},
			wantCalls: 2, wantClass: provider.ClassRateLimited, wantNotSent: true,
		},
		"429 after an unsent 529": {
			maxAttempts: 2, steps: []func(Attempt) error{unsent529, limited},
			wantCalls: 2, wantClass: provider.ClassRateLimited, wantNotSent: true,
		},
		"429 after a sent attempt and a 429": {
			maxAttempts: 3, steps: []func(Attempt) error{sent500, limited},
			wantCalls: 3, wantClass: provider.ClassRateLimited, wantNotSent: false,
		},
		"unsent 529 after a 429": {
			maxAttempts: 2, steps: []func(Attempt) error{limited, unsent529},
			wantCalls: 2, wantClass: provider.ClassProviderUnavailable, wantNotSent: true,
		},
		"unsent 529 after a sent attempt and a 429": {
			maxAttempts: 3, steps: []func(Attempt) error{sent500, limited, unsent529},
			wantCalls: 3, wantClass: provider.ClassProviderUnavailable, wantNotSent: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.MaxAttempts = tc.maxAttempts
				calls := 0
				_, err := pinned(p, nil, noJitter).Run(deadline(t, time.Minute), testKey, func(a Attempt) error {
					calls++
					return tc.steps[min(calls, len(tc.steps))-1](a)
				}, nil)
				if calls != tc.wantCalls {
					t.Fatalf("calls = %d, want %d (error %v)", calls, tc.wantCalls, err)
				}
				pe := asError(t, err)
				if pe.Class != tc.wantClass || pe.NotSent != tc.wantNotSent || !pe.Retryable {
					t.Errorf("error = %+v, want a retryable %s with NotSent %v", pe, tc.wantClass, tc.wantNotSent)
				}
				if tc.wantClass == provider.ClassRateLimited &&
					(pe.RetryAfter != 3*time.Second || pe.Status != http.StatusTooManyRequests) {
					t.Errorf("error = %+v, want status 429 and RetryAfter 3s kept", pe)
				}
			})
		})
	}
}

// The same rule across candidates: the fallback's 429 is NotSent only when no attempt on the
// primary may have been sent.
func TestRunRouteRateLimitedNotSent(t *testing.T) {
	cause := errors.New("cause")
	sent500 := status(http.StatusInternalServerError)
	unsent529 := unsent(cause)
	limited := provider.FromStatus("anthropic", http.StatusTooManyRequests, "3", "slow down")
	cases := map[string]struct {
		primary     func(Attempt) error
		wantNotSent bool
	}{
		"primary sent":    {fails(sent500), false},
		"primary unsent":  {fails(unsent529), true},
		"primary 429":     {fails(limited), true},
		"primary timeout": {hangs, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.MaxAttempts = 1
				rr := runRoute(deadline(t, time.Minute), t, pinned(p, nil, noJitter), routeKeys, tc.primary, fails(limited))
				if got := rr.attempts(t); len(got) != 2 || got[0] != 0 || got[1] != 1 {
					t.Fatalf("candidates called = %v, want the primary then the fallback", got)
				}
				pe := asError(t, rr.err)
				if pe.Class != provider.ClassRateLimited || pe.NotSent != tc.wantNotSent || !pe.Retryable ||
					pe.RetryAfter != 3*time.Second {
					t.Errorf("error = %+v, want a retryable rate_limited with NotSent %v and RetryAfter 3s", pe, tc.wantNotSent)
				}
			})
		})
	}
}
