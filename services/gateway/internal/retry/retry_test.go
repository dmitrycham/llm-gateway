package retry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

var testKey = Key{Provider: "anthropic", Model: "m1"}

func testPolicy() Policy {
	return Policy{
		MaxAttempts: 3, BaseDelay: 500 * time.Millisecond, MaxDelay: 8 * time.Second,
		AttemptTimeout: 25 * time.Second, MinAttemptTime: 5 * time.Second,
	}
}

// pinned returns a runner whose backoff is jitter(ceiling) instead of a random value.
func pinned(p Policy, b *Breakers, jitter func(time.Duration) time.Duration) *Runner {
	r := New(p, b)
	r.jitter = jitter
	return r
}

func maxJitter(c time.Duration) time.Duration { return c }

func noJitter(time.Duration) time.Duration { return 0 }

func status(code int) error { return provider.FromStatus(testKey.Provider, code, "", "boom") }

func asError(t *testing.T, err error) *provider.Error {
	t.Helper()
	pe, ok := errors.AsType[*provider.Error](err)
	if !ok {
		t.Fatalf("error %v is not a *provider.Error", err)
	}
	return pe
}

func TestRunRetriesThenSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var seen, reported []int
		res, err := pinned(testPolicy(), nil, noJitter).Run(t.Context(), testKey, func(a Attempt) error {
			if got := provider.AttemptFromContext(a.Ctx); got != a.N {
				t.Errorf("attempt in context = %d, want %d", got, a.N)
			}
			seen = append(seen, a.N)
			if a.N == 1 {
				return status(http.StatusInternalServerError)
			}
			return nil
		}, func(n int, _ time.Duration, _ error) { reported = append(reported, n) })
		if err != nil || res.Attempt != 2 {
			t.Errorf("Run = %+v, %v; want attempt 2 and no error", res, err)
		}
		if !slices.Equal(seen, []int{1, 2}) || !slices.Equal(reported, []int{1}) {
			t.Errorf("attempts %v, reported %v; want [1 2] and [1]", seen, reported)
		}
	})
}

func TestRunDoesNotRetry(t *testing.T) {
	cases := map[string]error{
		"400":            status(http.StatusBadRequest),
		"cancelled":      &provider.Error{Class: provider.ClassCancelled},
		"broken stream":  provider.Broken(context.Background(), "anthropic", errors.New("eof")),
		"plain error":    errors.New("plain"),
		"not retryable":  &provider.Error{Class: provider.ClassProviderError},
		"unclassified 4": status(http.StatusNotFound),
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			res, err := pinned(testPolicy(), nil, noJitter).Run(t.Context(), testKey,
				func(Attempt) error { calls++; return failure },
				func(int, time.Duration, error) { t.Error("report called") })
			if calls != 1 || res.Attempt != 1 || !errors.Is(err, failure) {
				t.Errorf("calls %d, result %+v, error %v; want one attempt returning %v", calls, res, err, failure)
			}
		})
	}
}

func TestRunAttemptLimit(t *testing.T) {
	cases := map[string]struct{ max, calls int }{
		"three":            {3, 3},
		"one":              {1, 1},
		"zero is one":      {0, 1},
		"negative is one":  {-2, 1},
		"five of attempts": {5, 5},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.MaxAttempts = tc.max
				var errs []error
				var reported []int
				res, err := pinned(p, nil, noJitter).Run(t.Context(), testKey, func(Attempt) error {
					errs = append(errs, status(http.StatusServiceUnavailable))
					return errs[len(errs)-1]
				}, func(n int, _ time.Duration, _ error) { reported = append(reported, n) })
				if len(errs) != tc.calls || res.Attempt != tc.calls || !errors.Is(err, errs[len(errs)-1]) {
					t.Errorf("calls %d, result %+v, error %v; want %d and the last error", len(errs), res, err, tc.calls)
				}
				want := make([]int, 0, tc.calls)
				for n := 1; n < tc.calls; n++ {
					want = append(want, n)
				}
				if !slices.Equal(reported, want) {
					t.Errorf("reported %v, want %v", reported, want)
				}
			})
		})
	}
}

func TestBackoffWaits(t *testing.T) {
	const ms = time.Millisecond
	cases := map[string]struct {
		jitter func(time.Duration) time.Duration
		want   []time.Duration
	}{
		"maximum": {maxJitter, []time.Duration{500 * ms, 1000 * ms, 2000 * ms, 4000 * ms, 8000 * ms, 8000 * ms}},
		"zero":    {noJitter, []time.Duration{0, 0, 0, 0, 0, 0}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.MaxAttempts = len(tc.want) + 1
				var last time.Time
				var waits []time.Duration
				_, _ = pinned(p, nil, tc.jitter).Run(t.Context(), testKey, func(a Attempt) error {
					if a.N > 1 {
						waits = append(waits, time.Since(last))
					}
					last = time.Now()
					return status(http.StatusInternalServerError)
				}, nil)
				if !slices.Equal(waits, tc.want) {
					t.Errorf("waits = %v, want %v", waits, tc.want)
				}
			})
		})
	}
}

// The random source gives waits in [0, cap) that are not all equal, and a huge attempt
// number does not overflow.
func TestBackoffRandomRange(t *testing.T) {
	r := New(testPolicy(), nil)
	for n, ceiling := range map[int]time.Duration{1: 500 * time.Millisecond, 3: 2 * time.Second, 1000: 8 * time.Second} {
		seen := map[time.Duration]bool{}
		for range 200 {
			d := r.backoff(n)
			if d < 0 || d >= ceiling {
				t.Fatalf("backoff(%d) = %v, want [0, %v)", n, d, ceiling)
			}
			seen[d] = true
		}
		if len(seen) < 2 {
			t.Errorf("backoff(%d) always gave the same wait", n)
		}
	}
	if got := backoffCeiling(time.Hour, math.MaxInt64, 10_000); got != math.MaxInt64 {
		t.Errorf("huge ceiling = %v, want the maximum", got)
	}
	if got := backoffCeiling(0, time.Second, 2); got != 0 {
		t.Errorf("zero base ceiling = %v, want 0", got)
	}
}

func TestRetryAfterAndTimeLeft(t *testing.T) {
	cases := map[string]struct {
		deadline   time.Duration // 0 = none
		failAfter  time.Duration
		retryAfter time.Duration
		calls      int
		wait       time.Duration // between the two attempts
	}{
		"Retry-After longer than the jitter":  {30 * time.Second, 0, 3 * time.Second, 2, 3 * time.Second},
		"jitter longer than Retry-After":      {30 * time.Second, 0, time.Millisecond, 2, 500 * time.Millisecond},
		"Retry-After leaves too little":       {30 * time.Second, 0, 26 * time.Second, 1, 0},
		"Retry-After past the deadline":       {30 * time.Second, 0, time.Hour, 1, 0},
		"exactly the minimum left":            {30 * time.Second, 0, 25 * time.Second, 2, 25 * time.Second},
		"slow attempt leaves too little":      {6 * time.Second, 2 * time.Second, 0, 1, 0},
		"no deadline skips the minimum check": {0, 0, time.Hour, 2, time.Hour},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				p := testPolicy()
				p.MaxAttempts = 2
				failure := &provider.Error{
					Class: provider.ClassRateLimited, Retryable: true, Status: http.StatusTooManyRequests,
					RetryAfter: tc.retryAfter,
				}
				var starts []time.Time
				res, err := pinned(p, nil, maxJitter).Run(ctx, testKey, func(Attempt) error {
					starts = append(starts, time.Now())
					<-time.After(tc.failAfter)
					return failure
				}, nil)
				if len(starts) != tc.calls || res.Attempt != tc.calls || !errors.Is(err, failure) {
					t.Fatalf("calls %d, result %+v, error %v; want %d calls and the 429", len(starts), res, err, tc.calls)
				}
				if tc.calls == 2 {
					if got := starts[1].Sub(starts[0]) - tc.failAfter; got != tc.wait {
						t.Errorf("wait = %v, want %v", got, tc.wait)
					}
				}
			})
		})
	}
}

func TestAttemptTimeout(t *testing.T) {
	cases := map[string]struct {
		// fail is what the adapter returns once its context ended.
		fail   func(ctx context.Context) error
		class  provider.Class
		status int
	}{
		"adapter reports cancelled": {
			func(ctx context.Context) error { return provider.FromContext(ctx, "anthropic") }, provider.ClassTimeout, 0,
		},
		"adapter returns a bare error": {func(ctx context.Context) error { return ctx.Err() }, provider.ClassTimeout, 0},
		"status answer kept": {
			func(context.Context) error { return status(http.StatusInternalServerError) },
			provider.ClassProviderError, http.StatusInternalServerError,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				p := testPolicy()
				p.AttemptTimeout = time.Second
				var reported []*provider.Error
				calls := 0
				res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
					calls++
					<-a.Ctx.Done()
					return tc.fail(a.Ctx)
				}, func(_ int, latency time.Duration, err error) {
					if latency != time.Second {
						t.Errorf("latency = %v, want 1s", latency)
					}
					reported = append(reported, asError(t, err))
				})
				if calls != 3 || res.Attempt != 3 || len(reported) != 2 {
					t.Fatalf("calls %d, result %+v, reported %d; want 3 attempts", calls, res, len(reported))
				}
				for _, pe := range append(reported, asError(t, err)) {
					if pe.Class != tc.class || !pe.Retryable || pe.Status != tc.status {
						t.Errorf("error = %+v, want a retryable %s with status %d", pe, tc.class, tc.status)
					}
				}
			})
		})
	}
}

// The attempt timeout never extends past the request deadline, and a request out of time
// is not retried.
func TestAttemptTimeoutNotPastDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		calls := 0
		res, err := pinned(testPolicy(), nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
			calls++
			<-a.Ctx.Done()
			return provider.FromContext(a.Ctx, "anthropic")
		}, nil)
		if calls != 1 || res.Attempt != 1 || time.Since(start) != time.Second {
			t.Errorf("calls %d, result %+v after %v; want one attempt of 1s", calls, res, time.Since(start))
		}
		if pe := asError(t, err); pe.Class != provider.ClassTimeout || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want the request's own timeout", err)
		}
	})
}

// A stream keeps reading from the context of the successful attempt, long after the
// attempt timeout; the context ends with the request.
func TestSuccessKeepsContextAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var actx context.Context
		if _, err := New(testPolicy(), nil).Run(ctx, testKey, func(a Attempt) error {
			actx = a.Ctx
			return nil
		}, nil); err != nil {
			t.Fatal(err)
		}
		<-time.After(time.Minute)
		if err := actx.Err(); err != nil {
			t.Fatalf("attempt context ended after success: %v", err)
		}
		cancel()
		synctest.Wait()
		if actx.Err() == nil {
			t.Error("attempt context outlived the request context")
		}
	})
}

// Settle before the attempt timer fires returns true and stops the timer: the attempt
// context is never cancelled by the attempt timeout, however long the stream runs.
func TestSettleBeforeTimerStopsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		p := testPolicy()
		p.AttemptTimeout = time.Second
		var actx context.Context
		calls := 0
		res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
			calls++
			actx = a.Ctx
			<-time.After(500 * time.Millisecond)
			if !a.Settle() {
				t.Error("Settle before the timer fired returned false")
			}
			if !a.Settle() {
				t.Error("a second Settle returned false")
			}
			// Well past the attempt timeout: the stopped timer must not cancel the context.
			<-time.After(10 * time.Second)
			if err := a.Ctx.Err(); err != nil {
				t.Errorf("attempt context ended after Settle: %v", err)
			}
			return nil
		}, nil)
		if err != nil || calls != 1 || res.Attempt != 1 {
			t.Fatalf("Run = %+v, %v after %d calls; want one successful attempt", res, err, calls)
		}
		if err := actx.Err(); err != nil {
			t.Errorf("attempt context ended after success: %v", err)
		}
	})
}

// A failure after Settle is the stream's own failure, not an attempt timeout: the timer is
// stopped, so the error keeps its class and status.
func TestSettledFailureIsNotATimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		p := testPolicy()
		p.AttemptTimeout = time.Second
		calls := 0
		res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
			calls++
			if !a.Settle() {
				t.Error("Settle returned false")
			}
			<-time.After(5 * time.Second)
			return status(http.StatusBadRequest)
		}, nil)
		pe := asError(t, err)
		if calls != 1 || res.Attempt != 1 || pe.Class == provider.ClassTimeout || pe.Status != http.StatusBadRequest {
			t.Errorf("Run = %+v, %v after %d calls; want the 400 returned as is", res, err, calls)
		}
	})
}

// Settle after the timer fired returns false: the attempt context is cancelled with the
// attempt timeout already. The fn that then fails is retried as a timeout.
func TestSettleAfterTimerFiredReturnsFalse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		p := testPolicy()
		p.AttemptTimeout = time.Second
		var settled []bool
		var reported []*provider.Error
		res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
			if a.N > 1 {
				if !a.Settle() {
					t.Error("Settle of a fresh attempt returned false")
				}
				return nil
			}
			<-a.Ctx.Done()
			ok := a.Settle()
			settled = append(settled, ok)
			if !ok {
				return provider.FromContext(a.Ctx, testKey.Provider)
			}
			return nil
		}, func(_ int, _ time.Duration, err error) { reported = append(reported, asError(t, err)) })
		if err != nil || res.Attempt != 2 {
			t.Fatalf("Run = %+v, %v; want success on attempt 2", res, err)
		}
		if len(settled) != 1 || settled[0] {
			t.Errorf("Settle results = %v, want [false]", settled)
		}
		if len(reported) != 1 || reported[0].Class != provider.ClassTimeout || !reported[0].Retryable {
			t.Errorf("reported = %+v, want one retryable timeout", reported)
		}
	})
}

// Settle on an Attempt that Run did not build (as a handler test might) has nothing to stop.
func TestSettleWithoutRunner(t *testing.T) {
	if !(Attempt{N: 1, Ctx: t.Context()}).Settle() {
		t.Error("Settle on a bare Attempt returned false")
	}
}

// A nil error from fn is a success even when the attempt timer fired before fn returned:
// a complete result is already paid for and must not be retried.
func TestSuccessAfterTimerFiredIsSuccess(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run("attempt "+strconv.Itoa(n), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				p := testPolicy()
				p.AttemptTimeout = time.Second
				var seen, reported []int
				res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
					seen = append(seen, a.N)
					if a.N < n {
						return status(http.StatusInternalServerError)
					}
					<-a.Ctx.Done() // the attempt timer fires
					if cause := context.Cause(a.Ctx); cause == nil {
						t.Error("attempt context has no cause after Done")
					}
					return nil
				}, func(failedN int, _ time.Duration, _ error) { reported = append(reported, failedN) })
				if err != nil || res.Attempt != n {
					t.Errorf("Run = %+v, %v; want success with attempt %d", res, err, n)
				}
				if len(seen) != n || len(reported) != n-1 {
					t.Errorf("attempts %v, reported %v; want %d attempts and no retry of the success", seen, reported, n)
				}
			})
		})
	}
}

func TestCancel(t *testing.T) {
	cases := map[string]struct {
		block   bool // the adapter blocks until its context ends; else it fails at once
		attempt int
	}{
		"during an attempt":       {block: true, attempt: 1},
		"during the backoff wait": {block: false, attempt: 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				time.AfterFunc(time.Second, cancel)
				start := time.Now()
				calls := 0
				wait := func(time.Duration) time.Duration { return 5 * time.Second }
				res, err := pinned(testPolicy(), nil, wait).Run(ctx, testKey, func(a Attempt) error {
					calls++
					if tc.block {
						<-a.Ctx.Done()
						return provider.FromContext(a.Ctx, "anthropic")
					}
					return status(http.StatusInternalServerError)
				}, nil)
				if calls != 1 || res.Attempt != tc.attempt || time.Since(start) != time.Second {
					t.Errorf("calls %d, result %+v after %v; want one call, attempt %d, 1s",
						calls, res, time.Since(start), tc.attempt)
				}
				if pe := asError(t, err); pe.Class != provider.ClassCancelled {
					t.Errorf("error = %v, want cancelled", err)
				}
			})
		})
	}
}

// A request that ends while the failed attempt is being recorded, when the backoff has
// already elapsed, must not get another attempt (acceptance criterion 8). Both the timer
// and ctx.Done are ready then, so each case is repeated to cover either choice.
func TestCancelWhileReportingStartsNoAttempt(t *testing.T) {
	cases := map[string]struct {
		leave bool // the client cancels; else the request deadline expires
		class provider.Class
	}{
		"client cancels":   {true, provider.ClassCancelled},
		"deadline expires": {false, provider.ClassTimeout},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.MinAttemptTime = 0 // the retry is allowed until the context ends
				r := pinned(p, nil, func(time.Duration) time.Duration { return time.Millisecond })
				const runs = 100
				for i := range runs {
					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
					calls := 0
					res, err := r.Run(ctx, testKey, func(Attempt) error {
						calls++
						return status(http.StatusInternalServerError)
					}, func(int, time.Duration, error) {
						if tc.leave {
							cancel()
						}
						<-time.After(10 * time.Millisecond) // a slow usage insert
					})
					cancel()
					if pe := asError(t, err); calls != 1 || res.Attempt != 0 || pe.Class != tc.class {
						t.Fatalf("run %d: calls %d, result %+v, error %v; want one call, attempt 0, %s",
							i, calls, res, err, tc.class)
					}
				}
			})
		})
	}
}

func TestNilAndSingleRunner(t *testing.T) {
	for name, r := range map[string]*Runner{"nil": nil, "single": Single()} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				res, err := r.Run(t.Context(), testKey, func(a Attempt) error {
					calls++
					<-time.After(time.Hour) // no attempt timeout
					if a.Ctx.Err() != nil {
						t.Errorf("context ended: %v", a.Ctx.Err())
					}
					return status(http.StatusInternalServerError)
				}, nil)
				if calls != 1 || res.Attempt != 1 || res.Latency != time.Hour || err == nil {
					t.Errorf("calls %d, result %+v, error %v; want one attempt of 1h", calls, res, err)
				}
			})
		})
	}
}

func TestRunConcurrent(t *testing.T) {
	r := pinned(testPolicy(), NewBreakers(3, time.Nanosecond, &spyObserver{}, nil), noJitter)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			_, _ = r.Run(t.Context(), testKey, func(a Attempt) error {
				if (i+a.N)%2 == 0 {
					return status(http.StatusInternalServerError)
				}
				return nil
			}, func(int, time.Duration, error) {})
		})
	}
	wg.Wait()
}

// The backoff wait is checked before it starts, but report can take longer than the wait.
// Before a retry starts, the time left is checked again: a retry needs MinAttemptTime, and
// exactly that much is enough. When it stops there, the attempt was already reported, so the
// result has no attempt to record and the error is the last provider error.
func TestSlowReportRechecksTimeLeft(t *testing.T) {
	cases := map[string]struct {
		report time.Duration // how long recording the failed attempt takes
		calls  int
		// attempt is Result.Attempt: 0 when the run stopped after the report.
		attempt int
		retried bool
	}{
		"report longer than the wait leaves too little": {27 * time.Second, 1, 0, false},
		"report just over the limit":                    {25*time.Second + time.Millisecond, 1, 0, false},
		"exactly the minimum left":                      {25 * time.Second, 2, 2, true},
		"quick report":                                  {time.Second, 2, 2, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				p := testPolicy()
				p.MaxAttempts = 2
				p.AttemptTimeout = 0
				// A 25s wait leaves exactly the 5s minimum, so the first check admits the retry.
				r := pinned(p, nil, func(time.Duration) time.Duration { return 25 * time.Second })
				failure := status(http.StatusInternalServerError)
				calls, reports := 0, 0
				res, err := r.Run(ctx, testKey, func(Attempt) error {
					calls++
					if calls == 2 {
						return nil
					}
					return failure
				}, func(int, time.Duration, error) {
					reports++
					<-time.After(tc.report)
				})
				if calls != tc.calls || res.Attempt != tc.attempt || reports != 1 {
					t.Fatalf("calls %d, reports %d, result %+v; want %d calls, one report, attempt %d",
						calls, reports, res, tc.calls, tc.attempt)
				}
				if tc.retried && err != nil {
					t.Errorf("error = %v, want success on the retry", err)
				}
				if !tc.retried && !errors.Is(err, failure) {
					t.Errorf("error = %v, want the last provider error", err)
				}
			})
		})
	}
}

// A 500 the provider returned counts against the breaker even when the client cancels later;
// only a cancel that is already there when the call returns makes it neutral.
func TestCancelAfterFailureStillCountsForBreaker(t *testing.T) {
	t.Run("cancel after the failed attempt", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := NewBreakers(1, time.Hour, nil, nil)
			calls := 0
			// The cancel comes while the failed attempt is recorded, after the breaker heard of it.
			res, err := pinned(testPolicy(), b, noJitter).Run(ctx, testKey, func(Attempt) error {
				calls++
				return status(http.StatusInternalServerError)
			}, func(int, time.Duration, error) { cancel() })
			if calls != 1 || res.Attempt != 0 || asError(t, err).Class != provider.ClassCancelled {
				t.Errorf("calls %d, result %+v, error %v; want one call, attempt 0, cancelled", calls, res, err)
			}
			wantRefused(t, b, testKey, time.Hour)
		})
	})
	t.Run("cancel ends the call in flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			b := NewBreakers(1, time.Hour, nil, nil)
			res, err := pinned(testPolicy(), b, noJitter).Run(ctx, testKey, func(Attempt) error {
				cancel()
				return status(http.StatusInternalServerError)
			}, nil)
			if res.Attempt != 1 || err == nil {
				t.Errorf("result %+v, error %v; want attempt 1 and its error", res, err)
			}
			finish(t, b, testKey, Neutral) // still closed: the cancelled call said nothing about the provider
		})
	})
}

// The provider's requested wait bounds the backoff, also when its answer arrives as the attempt
// timer fires: the answer stays the answer. The timeout wrapper keeps Retry-After too.
func TestAttemptTimeoutKeepsRetryAfter(t *testing.T) {
	t.Run("error wrapper", func(t *testing.T) {
		original := &provider.Error{
			Class: provider.ClassRateLimited, Retryable: true, Status: http.StatusTooManyRequests,
			RetryAfter: 3 * time.Second,
		}
		got := attemptTimeoutError("p", time.Second, original)
		if got.Class != provider.ClassTimeout || !got.Retryable || got.Status != http.StatusTooManyRequests ||
			got.RetryAfter != 3*time.Second || !errors.Is(got, original) {
			t.Errorf("error = %+v, want a retryable timeout with the 429 status and RetryAfter 3s wrapping the original", got)
		}
		if bare := attemptTimeoutError("p", time.Second, nil); bare.RetryAfter != 0 || bare.Status != 0 {
			t.Errorf("error without an original = %+v, want no status and no RetryAfter", bare)
		}
	})
	t.Run("backoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			p := testPolicy()
			p.MaxAttempts = 2
			p.AttemptTimeout = time.Second
			var starts []time.Time
			var reported []*provider.Error
			res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
				starts = append(starts, time.Now())
				if a.N > 1 {
					return nil
				}
				<-a.Ctx.Done()
				// The adapter answers 429 just as its context ends.
				return &provider.Error{
					Class: provider.ClassRateLimited, Retryable: true, Status: http.StatusTooManyRequests,
					RetryAfter: 3 * time.Second,
				}
			}, func(_ int, _ time.Duration, err error) { reported = append(reported, asError(t, err)) })
			if err != nil || res.Attempt != 2 || len(starts) != 2 || len(reported) != 1 {
				t.Fatalf("result %+v, error %v, attempts %d, reported %d; want success on attempt 2", res, err, len(starts), len(reported))
			}
			if reported[0].Class != provider.ClassRateLimited || reported[0].RetryAfter != 3*time.Second {
				t.Errorf("reported = %+v, want the rate_limited answer with RetryAfter 3s", reported[0])
			}
			// 1s until the attempt timeout, then the 3s Retry-After although the jitter is 0.
			if got := starts[1].Sub(starts[0]); got != 4*time.Second {
				t.Errorf("second attempt started after %v, want 4s", got)
			}
		})
	})
}

// cancelOnHalfOpen cancels a request when a breaker moves to half-open, which happens inside
// Allow: the request ends while the breaker admits the call.
type cancelOnHalfOpen struct{ cancel context.CancelFunc }

func (o *cancelOnHalfOpen) SetBreakerState(_, _ string, s State) {
	if s == HalfOpen && o.cancel != nil {
		o.cancel()
	}
}

func (*cancelOnHalfOpen) CountBreakerRejection(string, string) {}

// A request that ended before or while the breaker admitted it makes no provider call, and
// the half-open probe it was handed goes to the next live request.
func TestRequestEndsWhileBreakerAdmits(t *testing.T) {
	wantNoCall := func(t *testing.T, calls int, res Result, err error) {
		t.Helper()
		if calls != 0 || res.Attempt != 0 || asError(t, err).Class != provider.ClassCancelled {
			t.Errorf("calls %d, result %+v, error %v; want no call, attempt 0, cancelled", calls, res, err)
		}
	}
	t.Run("the request ends inside Allow", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			obs := &cancelOnHalfOpen{}
			b := NewBreakers(1, 30*time.Second, obs, nil)
			finish(t, b, testKey, Failure)
			<-time.After(30 * time.Second) // the cooldown is over: the next Allow is the probe
			obs.cancel = cancel

			calls := 0
			res, err := pinned(testPolicy(), b, noJitter).Run(ctx, testKey, func(Attempt) error {
				calls++
				return nil
			}, nil)
			wantNoCall(t, calls, res, err)

			// The probe slot is free: the next live request is admitted as the probe, and its
			// success closes the breaker.
			ticket, perr := b.Allow(testKey)
			if perr != nil {
				t.Fatalf("next request refused after the cancelled probe: %v", perr)
			}
			wantRefused(t, b, testKey, time.Second) // it is the only probe
			ticket.Done(Success)
			finish(t, b, testKey, Neutral)
		})
	})
	t.Run("the request ended before the first Allow", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		b := NewBreakers(1, time.Hour, nil, nil)
		calls := 0
		res, err := New(testPolicy(), b).Run(ctx, testKey, func(Attempt) error {
			calls++
			return nil
		}, nil)
		wantNoCall(t, calls, res, err)
		finish(t, b, testKey, Success) // the breaker is untouched
	})
}

// A request that has already ended makes no call whatever the breaker does: a disabled breaker
// does not let fn run with a dead context, and an open one neither counts a refusal nor
// answers circuit-open instead of the request's own error.
func TestEndedRequestMakesNoAttempt(t *testing.T) {
	expired, stop := context.WithTimeout(context.Background(), time.Nanosecond)
	defer stop()
	<-expired.Done()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := map[string]struct {
		ctx   context.Context //nolint:containedctx // test input
		class provider.Class
	}{
		"client gone":      {cancelled, provider.ClassCancelled},
		"deadline reached": {expired, provider.ClassTimeout},
	}
	for cname, tc := range cases {
		for _, bname := range []string{"no breaker", "closed breaker", "open breaker"} {
			t.Run(cname+"/"+bname, func(t *testing.T) {
				obs := &spyObserver{}
				var b *Breakers
				if bname != "no breaker" {
					b = NewBreakers(1, time.Hour, obs, nil)
				}
				if bname == "open breaker" {
					finish(t, b, testKey, Failure)
				}
				calls, reports := 0, 0
				res, err := pinned(testPolicy(), b, noJitter).Run(tc.ctx, testKey, func(Attempt) error {
					calls++
					return nil
				}, func(int, time.Duration, error) { reports++ })
				if calls != 0 || reports != 0 || res != (Result{}) {
					t.Errorf("calls %d, reports %d, result %+v; want no call, no report, attempt 0", calls, reports, res)
				}
				if pe := asError(t, err); pe.Class != tc.class || errors.Is(err, ErrCircuitOpen) {
					t.Errorf("error = %v, want the request's own %s error, not circuit-open", err, tc.class)
				}
				if obs.rejects != 0 {
					t.Errorf("rejections = %d, want 0: a request that ended is not a refusal", obs.rejects)
				}
			})
		}
	}
}

// An ended request does not take the half-open probe slot either: after the cooldown the
// next live request is the probe.
func TestEndedRequestKeepsProbeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, 30*time.Second, nil, nil)
		finish(t, b, testKey, Failure)
		<-time.After(30 * time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := New(testPolicy(), b).Run(ctx, testKey, func(Attempt) error { return nil }, nil); err == nil {
			t.Fatal("Run on a cancelled request returned no error")
		}
		ticket, perr := b.Allow(testKey)
		if perr != nil {
			t.Fatalf("the live request was refused after an ended one: %v", perr)
		}
		ticket.Done(Success)
	})
}

// slowHalfOpen takes admission time: moving to half-open (inside Allow) lasts d.
type slowHalfOpen struct{ d time.Duration }

func (o slowHalfOpen) SetBreakerState(_, _ string, s State) {
	if s == HalfOpen {
		<-time.After(o.d)
	}
}

func (slowHalfOpen) CountBreakerRejection(string, string) {}

// The time left is checked once more after the breaker admitted a retry: admission that eats
// into the budget stops the retry, frees the probe slot and returns the previous error with
// nothing to record; admission that takes no time leaves exactly MinAttemptTime, which is enough.
func TestRetryBudgetRecheckedAfterAdmission(t *testing.T) {
	cases := map[string]struct {
		admission time.Duration
		calls     int
		attempt   int
	}{
		"admission leaves too little":      {time.Second, 1, 0},
		"admission one tick over":          {time.Nanosecond, 1, 0},
		"admission free, exactly the time": {0, 2, 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				p := testPolicy()
				p.MaxAttempts = 2
				p.AttemptTimeout = 0
				// The breaker opens at attempt 1 and half-opens exactly when the 25s wait ends.
				b := NewBreakers(1, 25*time.Second, slowHalfOpen{tc.admission}, nil)
				failure := status(http.StatusInternalServerError)
				calls, reports := 0, 0
				res, err := pinned(p, b, func(time.Duration) time.Duration { return 25 * time.Second }).Run(ctx, testKey,
					func(Attempt) error {
						calls++
						if calls == 2 {
							return nil
						}
						return failure
					}, func(int, time.Duration, error) { reports++ })
				if calls != tc.calls || res.Attempt != tc.attempt || reports != 1 {
					t.Fatalf("calls %d, reports %d, result %+v; want %d calls, one report, attempt %d",
						calls, reports, res, tc.calls, tc.attempt)
				}
				if tc.calls == 2 {
					if err != nil {
						t.Errorf("error = %v, want success on the retry", err)
					}
					return
				}
				if !errors.Is(err, failure) {
					t.Errorf("error = %v, want the previous provider error", err)
				}
				// The probe was released as neutral: the next caller becomes the probe.
				ticket, perr := b.Allow(testKey)
				if perr != nil {
					t.Fatalf("probe slot still taken after the retry was dropped: %v", perr)
				}
				ticket.Done(Success)
			})
		})
	}
}

// ceilSeconds rounds up to whole seconds, at least one second, and never overflows: a
// duration whose rounded-up value does not fit stays at the largest whole number of seconds.
func TestCeilSeconds(t *testing.T) {
	const maxWholeDuration = time.Duration(math.MaxInt64) / time.Second * time.Second
	cases := map[string]struct{ in, want time.Duration }{
		"zero":                   {0, time.Second},
		"negative":               {-time.Hour, time.Second},
		"one nanosecond":         {1, time.Second},
		"half a second":          {500 * time.Millisecond, time.Second},
		"exactly one second":     {time.Second, time.Second},
		"one second and a tick":  {time.Second + 1, 2 * time.Second},
		"19.5 seconds":           {19*time.Second + 500*time.Millisecond, 20 * time.Second},
		"exactly 30 seconds":     {30 * time.Second, 30 * time.Second},
		"largest whole seconds":  {maxWholeDuration, maxWholeDuration},
		"one tick over the last": {maxWholeDuration + 1, maxWholeDuration},
		"maximum duration":       {math.MaxInt64, maxWholeDuration},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := ceilSeconds(tc.in); got != tc.want {
				t.Errorf("ceilSeconds(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// A cooldown near the maximum duration is still advertised as a long wait, not wrapped
// around to the one-second minimum.
func TestBreakerRetryAfterHugeCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, math.MaxInt64, nil, nil)
		finish(t, b, testKey, Failure)
		const maxWholeDuration = time.Duration(math.MaxInt64) / time.Second * time.Second
		_, perr := b.Allow(testKey)
		if perr == nil {
			t.Fatal("breaker admitted a call during a huge cooldown")
		}
		if perr.RetryAfter < time.Hour || perr.RetryAfter > maxWholeDuration || perr.RetryAfter%time.Second != 0 {
			t.Errorf("RetryAfter = %v, want a whole number of seconds of at least an hour", perr.RetryAfter)
		}
	})
}

// finish reports an attempt timeout only when the timer fired and the error is what a cancelled
// context produces: a provider answer or any other error stays itself.
func TestAttemptFinishTimerCaused(t *testing.T) {
	cancelled := &provider.Error{Class: provider.ClassCancelled}
	cases := map[string]struct {
		fired bool // the timer fires before finish is called
		err   error
		want  bool
	}{
		"400 answer":               {true, status(http.StatusBadRequest), false},
		"429 answer":               {true, status(http.StatusTooManyRequests), false},
		"500 answer":               {true, status(http.StatusInternalServerError), false},
		"unsent 529 answer":        {true, unsent(nil), false},
		"cancelled error":          {true, cancelled, true},
		"wrapped cancelled error":  {true, fmt.Errorf("call: %w", cancelled), true},
		"context.Canceled":         {true, context.Canceled, true},
		"wrapped context.Canceled": {true, fmt.Errorf("call: %w", context.Canceled), true},
		"own DeadlineExceeded":     {true, fmt.Errorf("call: %w", context.DeadlineExceeded), false},
		"adapter's own timeout": {
			true, &provider.Error{Class: provider.ClassTimeout, Retryable: true, Err: context.DeadlineExceeded}, false,
		},
		"plain error":           {true, errors.New("invalid embedding"), false},
		"wrapped attempt cause": {true, errors.Join(errors.New("x"), errAttemptTimeout), true},
		"provider error with attempt cause": {
			true, &provider.Error{Class: provider.ClassCancelled, Err: errAttemptTimeout}, true,
		},
		"cancelled class with a status": {true, &provider.Error{Class: provider.ClassCancelled, Status: 499}, false},
		"status answer wrapping a cancel": {
			true, &provider.Error{Class: provider.ClassProviderError, Status: 500, Err: context.Canceled}, false,
		},
		"status answer wrapping the attempt cause": {
			true, &provider.Error{Class: provider.ClassProviderError, Status: 500, Err: errAttemptTimeout}, false,
		},
		"no status, wrapping a cancel": {
			true, &provider.Error{Class: provider.ClassProviderUnavailable, Err: context.Canceled}, true,
		},
		"broken stream without a cancel": {
			true, &provider.Error{Class: provider.ClassProviderError, Err: provider.ErrStreamBroken}, false,
		},
		"success": {true, nil, false},

		"timer not fired, context.Canceled": {false, context.Canceled, false},
		"timer not fired, cancelled error":  {false, cancelled, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.AttemptTimeout = time.Second
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
				defer cancel()
				at := New(p, nil).newAttempt(ctx, 1, time.Now())
				if tc.fired {
					<-at.ctx.Done()
				}
				if got := at.finish(tc.err); got != tc.want {
					t.Errorf("finish(%v) = %v, want %v", tc.err, got, tc.want)
				}
				if !tc.fired {
					// finish stopped the timer: nothing cancels the context later.
					<-time.After(time.Minute)
					if err := at.ctx.Err(); err != nil {
						t.Errorf("attempt context ended after finish: %v", err)
					}
				}
			})
		})
	}
}

// Without an attempt timeout there is no timer, so finish never reports one.
func TestAttemptFinishWithoutTimer(t *testing.T) {
	p := testPolicy()
	p.AttemptTimeout = 0
	at := New(p, nil).newAttempt(t.Context(), 1, time.Now())
	if at.finish(context.Canceled) {
		t.Error("finish reported a timeout for an attempt without a timer")
	}
}

// finish decides by which cancel came first: the attempt's own timer, or the request's end.
// The cause of the attempt context keeps the first one.
func TestAttemptFinishWhichCancelCameFirst(t *testing.T) {
	cancelled := &provider.Error{Class: provider.ClassCancelled}
	cases := map[string]struct {
		timerFirst bool
		want       bool
	}{
		"the request cancel comes before the timer": {false, false},
		"the timer comes before the request cancel": {true, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.AttemptTimeout = time.Second
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				at := New(p, nil).newAttempt(ctx, 1, time.Now())
				if tc.timerFirst {
					<-at.ctx.Done() // the timer fires at 1s
					cancel()        // the request ends later
				} else {
					cancel()
					<-time.After(2 * time.Second) // the timer fires too, but too late to be the cause
				}
				if got := at.finish(cancelled); got != tc.want {
					t.Errorf("finish = %v, want %v (cause %v)", got, tc.want, context.Cause(at.ctx))
				}
			})
		})
	}
}

// A half-open probe cut by its own attempt timeout counts as a failure and reopens the breaker,
// even when the request deadline passes before the adapter returns. The expired request still
// gets no retry.
func TestProbeAttemptTimeoutBeforeRequestDeadlineReopensBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, 30*time.Second, nil, nil)
		finish(t, b, testKey, Failure)
		<-time.After(30 * time.Second) // the next Allow is the probe

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		p := testPolicy()
		p.AttemptTimeout = time.Second
		calls, reports := 0, 0
		res, err := pinned(p, b, noJitter).Run(ctx, testKey, func(a Attempt) error {
			calls++
			<-a.Ctx.Done()                // the attempt timer fires at 1s
			<-time.After(2 * time.Second) // the adapter unwinds after the request deadline (2s)
			return &provider.Error{Class: provider.ClassCancelled}
		}, func(int, time.Duration, error) { reports++ })
		if calls != 1 || reports != 0 || res.Attempt != 1 {
			t.Errorf("calls %d, reports %d, result %+v; want one attempt, no retry", calls, reports, res)
		}
		if pe := asError(t, err); pe.Class != provider.ClassTimeout || !pe.Retryable {
			t.Errorf("error = %+v, want the retryable attempt timeout", pe)
		}
		// Reopened with a new cooldown from now; without the fix the probe ends neutral and the
		// next caller is admitted at once.
		wantRefused(t, b, testKey, 30*time.Second)
	})
}

// A request cancel that comes before the attempt timer says nothing about the provider: the
// probe ends neutral and the next caller becomes the probe.
func TestProbeRequestCancelBeforeAttemptTimeoutIsNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, 30*time.Second, nil, nil)
		finish(t, b, testKey, Failure)
		<-time.After(30 * time.Second)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := testPolicy()
		p.AttemptTimeout = time.Second
		calls := 0
		res, err := pinned(p, b, noJitter).Run(ctx, testKey, func(Attempt) error {
			calls++
			cancel()
			<-time.After(2 * time.Second) // the attempt timer fires after the cancel
			return &provider.Error{Class: provider.ClassCancelled}
		}, nil)
		if calls != 1 || res.Attempt != 1 {
			t.Errorf("calls %d, result %+v; want one attempt", calls, res)
		}
		if pe := asError(t, err); pe.Class != provider.ClassCancelled {
			t.Errorf("error = %+v, want the cancelled error, not a timeout", pe)
		}
		finish(t, b, testKey, Neutral) // admitted as the new probe: the cancel left no failure
	})
}

// unsent is a retryable 529 that certainly never reached the provider.
func unsent(cause error) error {
	return &provider.Error{
		Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true,
		Status: 529, Provider: testKey.Provider, Err: cause,
	}
}

// The error of the whole request is "not sent" only when no attempt of it may have reached the
// provider. After a sent attempt, a breaker refusal or a final unsent error comes back without
// NotSent, so the reply does not promise that repeating the request is free.
func TestRunNotSentAfterEarlierAttempt(t *testing.T) {
	cause := errors.New("cause")
	sent500 := func() error { return status(http.StatusInternalServerError) }
	unsent529 := func() error { return unsent(cause) }
	cases := map[string]struct {
		failures    int // breaker failures; 0 = no breaker
		maxAttempts int
		steps       []func() error // the error of attempt 1, 2, ...; the last one repeats
		wantCalls   int
		wantAttempt int
		wantNotSent bool
		wantOpen    bool // the error is the breaker refusal
	}{
		"breaker refuses after a sent attempt": {
			failures: 1, maxAttempts: 3, steps: []func() error{sent500},
			wantCalls: 1, wantAttempt: 0, wantNotSent: false, wantOpen: true,
		},
		"breaker refuses after an unsent attempt": {
			failures: 1, maxAttempts: 3, steps: []func() error{unsent529},
			wantCalls: 1, wantAttempt: 0, wantNotSent: true, wantOpen: true,
		},
		"unsent final attempt after a sent one": {
			maxAttempts: 2, steps: []func() error{sent500, unsent529},
			wantCalls: 2, wantAttempt: 2, wantNotSent: false,
		},
		"unsent final attempt after an unsent one": {
			maxAttempts: 2, steps: []func() error{unsent529},
			wantCalls: 2, wantAttempt: 2, wantNotSent: true,
		},
		"single unsent attempt": {
			maxAttempts: 1, steps: []func() error{unsent529},
			wantCalls: 1, wantAttempt: 1, wantNotSent: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				p := testPolicy()
				p.MaxAttempts = tc.maxAttempts
				b := NewBreakers(tc.failures, 30*time.Second, nil, nil)
				calls := 0
				res, err := pinned(p, b, noJitter).Run(ctx, testKey, func(Attempt) error {
					calls++
					return tc.steps[min(calls, len(tc.steps))-1]()
				}, nil)
				if calls != tc.wantCalls || res.Attempt != tc.wantAttempt {
					t.Fatalf("calls %d, attempt %d; want %d and %d (error %v)", calls, res.Attempt, tc.wantCalls, tc.wantAttempt, err)
				}
				pe := asError(t, err)
				if pe.NotSent != tc.wantNotSent {
					t.Errorf("NotSent = %v, want %v", pe.NotSent, tc.wantNotSent)
				}
				if !pe.Retryable || pe.Class != provider.ClassProviderUnavailable {
					t.Errorf("error = %+v, want a retryable provider_unavailable", pe)
				}
				if tc.wantOpen {
					// The copy that drops NotSent keeps the refusal's identity and wait.
					if !errors.Is(err, ErrCircuitOpen) || pe.RetryAfter != 30*time.Second {
						t.Errorf("error = %+v, want the breaker refusal with RetryAfter 30s", pe)
					}
				} else if pe.Status != 529 || !errors.Is(err, cause) {
					t.Errorf("error = %+v, want status 529 and the original cause kept", pe)
				}
			})
		})
	}
}

// A refusal of a breaker that is already open before the first attempt stays "not sent": the
// caller may repeat the request for free.
func TestRunNotSentWhenBreakerAlreadyOpen(t *testing.T) {
	b := NewBreakers(1, 30*time.Second, nil, nil)
	finish(t, b, testKey, Failure)
	calls := 0
	res, err := New(testPolicy(), b).Run(t.Context(), testKey, func(Attempt) error {
		calls++
		return nil
	}, nil)
	pe := asError(t, err)
	if calls != 0 || res.Attempt != 0 || !pe.NotSent || !pe.Retryable || !errors.Is(err, ErrCircuitOpen) {
		t.Errorf("calls %d, result %+v, error %+v; want a retryable, unsent circuit-open refusal", calls, res, pe)
	}
}

// An unsent attempt stays unsent when the attempt timer fired, whether the adapter's answer is
// kept or replaced by the timeout: it is not taken for a possibly billed one.
func TestAttemptTimeoutKeepsNotSent(t *testing.T) {
	t.Run("error wrapper", func(t *testing.T) {
		if got := attemptTimeoutError("p", time.Second, unsent(nil)); !got.NotSent {
			t.Errorf("error = %+v, want NotSent kept", got)
		}
		if got := attemptTimeoutError("p", time.Second, status(http.StatusInternalServerError)); got.NotSent {
			t.Errorf("error = %+v, want NotSent unset for a sent attempt", got)
		}
	})
	t.Run("through Run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			p := testPolicy()
			p.MaxAttempts = 2
			p.AttemptTimeout = time.Second
			var reported []*provider.Error
			res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
				if a.N > 1 {
					return nil
				}
				<-a.Ctx.Done()
				return unsent(nil) // the adapter answers an unsent 529 as its context ends
			}, func(_ int, _ time.Duration, err error) { reported = append(reported, asError(t, err)) })
			if err != nil || res.Attempt != 2 || len(reported) != 1 {
				t.Fatalf("result %+v, error %v, reported %d; want success on attempt 2 after one report", res, err, len(reported))
			}
			if got := reported[0]; got.Class != provider.ClassProviderUnavailable || !got.NotSent || got.Status != 529 {
				t.Errorf("reported = %+v, want the provider_unavailable answer with NotSent and status 529", got)
			}
		})
	})
	t.Run("through Run, cancelled before sending", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			p := testPolicy()
			p.MaxAttempts = 2
			p.AttemptTimeout = time.Second
			var reported []*provider.Error
			res, err := pinned(p, nil, noJitter).Run(ctx, testKey, func(a Attempt) error {
				if a.N > 1 {
					return nil
				}
				<-a.Ctx.Done()
				return &provider.Error{Class: provider.ClassCancelled, NotSent: true}
			}, func(_ int, _ time.Duration, err error) { reported = append(reported, asError(t, err)) })
			if err != nil || res.Attempt != 2 || len(reported) != 1 {
				t.Fatalf("result %+v, error %v, reported %d; want success on attempt 2 after one report", res, err, len(reported))
			}
			if got := reported[0]; got.Class != provider.ClassTimeout || !got.Retryable || !got.NotSent {
				t.Errorf("reported = %+v, want a retryable timeout with NotSent", got)
			}
		})
	})
}

// An answer that arrives after the attempt timer fired reaches the caller unchanged and counts
// for the breaker as it would without the timer: a 4xx is a success, a 5xx or any other error
// that is not a *provider.Error is a failure.
func TestAnswerAfterAttemptTimerKeepsItsOutcome(t *testing.T) {
	cases := map[string]struct {
		answer error
		opens  bool // the breaker of threshold 1 opens
	}{
		"400":          {status(http.StatusBadRequest), false},
		"429":          {provider.FromStatus(testKey.Provider, http.StatusTooManyRequests, "3", "boom"), false},
		"500":          {status(http.StatusInternalServerError), true},
		"unsent 529":   {unsent(nil), true},
		"plain error":  {errors.New("invalid result"), true},
		"own deadline": {fmt.Errorf("call: %w", context.DeadlineExceeded), true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.MaxAttempts = 1
				p.AttemptTimeout = time.Second
				r := pinned(p, NewBreakers(1, 30*time.Second, nil, nil), noJitter)
				var want provider.Error
				pe, isProvider := errors.AsType[*provider.Error](tc.answer)
				if isProvider {
					want = *pe
				}
				res, err := r.Run(t.Context(), testKey, func(a Attempt) error {
					<-a.Ctx.Done()
					return tc.answer
				}, nil)
				if res.Attempt != 1 || !errors.Is(err, tc.answer) {
					t.Fatalf("result %+v, error %v; want attempt 1 and %v", res, err, tc.answer)
				}
				got, ok := errors.AsType[*provider.Error](err)
				if ok != isProvider {
					t.Fatalf("error = %#v, want the answer's own type", err)
				}
				if ok && (got.Class != want.Class || got.Retryable != want.Retryable || got.Status != want.Status ||
					got.RetryAfter != want.RetryAfter || got.NotSent != want.NotSent) {
					t.Errorf("error = %+v, want %+v", got, &want)
				}

				admitted := false
				_, err = r.Run(t.Context(), testKey, func(Attempt) error {
					admitted = true
					return nil
				}, nil)
				if admitted == tc.opens || errors.Is(err, ErrCircuitOpen) != tc.opens {
					t.Errorf("second run admitted = %v, error %v; want breaker open = %v", admitted, err, tc.opens)
				}
			})
		})
	}
}

// An error the timer did not cause is not retried as a timeout: a non-retryable 400 or a plain
// validation error makes one call, although attempts are left.
func TestAnswerAfterAttemptTimerIsNotRetried(t *testing.T) {
	cases := map[string]error{
		"400":         status(http.StatusBadRequest),
		"plain error": errors.New("invalid result"),
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := testPolicy()
				p.AttemptTimeout = time.Second
				calls, reports := 0, 0
				res, err := pinned(p, nil, noJitter).Run(t.Context(), testKey, func(a Attempt) error {
					calls++
					<-a.Ctx.Done()
					return answer
				}, func(int, time.Duration, error) { reports++ })
				if calls != 1 || reports != 0 || res.Attempt != 1 {
					t.Errorf("calls %d, reports %d, result %+v; want one attempt, no retry", calls, reports, res)
				}
				// The very error the adapter returned, not a timeout around it.
				if err != answer { //nolint:errorlint // identity is the assertion
					t.Errorf("error = %v, want %v unchanged", err, answer)
				}
			})
		})
	}
}
