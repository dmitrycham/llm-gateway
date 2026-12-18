package retry

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

var (
	primaryKey   = Key{Provider: "ollama", Model: "primary"}
	secondaryKey = Key{Provider: "anthropic", Model: "secondary"}
	routeKeys    = []Key{primaryKey, secondaryKey}
)

// call is one attempt as fn saw it.
type call struct {
	candidate, n int
	at           time.Duration // since the start of the run
}

// routeRunOf runs RunRoute with the behaviour of each candidate and records the calls and
// reports.
type routeResult struct {
	calls   []call
	reports []FailedAttempt
	res     Result
	err     error
}

func runRoute(ctx context.Context, t *testing.T, r *Runner, keys []Key, fns ...func(a Attempt) error) routeResult {
	t.Helper()
	var out routeResult
	start := time.Now()
	out.res, out.err = r.RunRoute(ctx, keys, func(a Attempt) error {
		out.calls = append(out.calls, call{a.Candidate, a.N, time.Since(start)})
		if got := provider.AttemptFromContext(a.Ctx); got != a.N {
			t.Errorf("AttemptFromContext = %d, want %d", got, a.N)
		}
		return fns[a.Candidate](a)
	}, func(f FailedAttempt) { out.reports = append(out.reports, f) })
	return out
}

func fails(err error) func(Attempt) error { return func(Attempt) error { return err } }

func succeeds(Attempt) error { return nil }

// inTurn returns the errors one per call.
func inTurn(errs ...error) func(Attempt) error {
	return func(Attempt) error {
		err := errs[0]
		errs = errs[1:]
		return err
	}
}

func hangs(a Attempt) error {
	<-a.Ctx.Done()
	return provider.FromContext(a.Ctx, "ollama")
}

// attempts lists the candidate of each call, checking that the numbers run on from 1.
func (rr routeResult) attempts(t *testing.T) []int {
	t.Helper()
	var out []int
	for i, c := range rr.calls {
		if c.n != i+1 {
			t.Errorf("call %d has attempt number %d", i, c.n)
		}
		out = append(out, c.candidate)
	}
	return out
}

// next lists FailedAttempt.Next of each report.
func (rr routeResult) next(t *testing.T) []int {
	t.Helper()
	var out []int
	for i, f := range rr.reports {
		if f.N != i+1 || f.Err == nil {
			t.Errorf("report %d = %+v", i, f)
		}
		out = append(out, f.Next)
	}
	return out
}

func wantRun(t *testing.T, rr routeResult, attempts, next []int, attempt, candidate int) {
	t.Helper()
	if got := rr.attempts(t); !slices.Equal(got, attempts) {
		t.Errorf("candidates called = %v, want %v", got, attempts)
	}
	if got := rr.next(t); !slices.Equal(got, next) {
		t.Errorf("reported Next = %v, want %v", got, next)
	}
	if rr.res.Attempt != attempt || rr.res.Candidate != candidate {
		t.Errorf("result = %+v, want attempt %d of candidate %d", rr.res, attempt, candidate)
	}
}

func deadline(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestRunRouteFallback(t *testing.T) {
	unavailable := status(http.StatusServiceUnavailable)
	cases := map[string]struct {
		primary, secondary func(Attempt) error
		attempts, next     []int
		attempt, candidate int
		wantStatus         int // 0 means success
	}{
		"primary succeeds": {
			primary: succeeds, secondary: succeeds, attempts: []int{0}, attempt: 1,
		},
		"retries then fallback": {
			primary: fails(unavailable), secondary: succeeds,
			attempts: []int{0, 0, 0, 1}, next: []int{0, 0, 1}, attempt: 4, candidate: 1,
		},
		"final error, no fallback": {
			primary: fails(status(http.StatusBadRequest)), secondary: succeeds,
			attempts: []int{0}, attempt: 1, wantStatus: http.StatusBadRequest,
		},
		"final error on a retry, no fallback": {
			primary: inTurn(unavailable, status(http.StatusBadRequest)), secondary: succeeds,
			attempts: []int{0, 0}, next: []int{0}, attempt: 2, wantStatus: http.StatusBadRequest,
		},
		"non-provider error, no fallback": {
			primary: fails(errors.New("bug")), secondary: succeeds, attempts: []int{0}, attempt: 1, wantStatus: -1,
		},
		"both fail": {
			primary: fails(unavailable), secondary: fails(status(http.StatusInternalServerError)),
			attempts: []int{0, 0, 0, 1, 1, 1}, next: []int{0, 0, 1, 1, 1}, attempt: 6, candidate: 1,
			wantStatus: http.StatusInternalServerError,
		},
		"secondary final error": {
			primary: fails(unavailable), secondary: fails(status(http.StatusBadRequest)),
			attempts: []int{0, 0, 0, 1}, next: []int{0, 0, 1}, attempt: 4, candidate: 1,
			wantStatus: http.StatusBadRequest,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := pinned(testPolicy(), nil, noJitter)
				rr := runRoute(deadline(t, time.Minute), t, r, routeKeys, tc.primary, tc.secondary)
				wantRun(t, rr, tc.attempts, tc.next, tc.attempt, tc.candidate)
				switch tc.wantStatus {
				case 0:
					if rr.err != nil {
						t.Errorf("error = %v", rr.err)
					}
				case -1:
					if rr.err == nil {
						t.Error("error = nil")
					}
				default:
					if pe := asError(t, rr.err); pe.Status != tc.wantStatus {
						t.Errorf("status = %d, want %d", pe.Status, tc.wantStatus)
					}
				}
			})
		})
	}
}

// The fallback starts with no backoff wait, and each candidate has its own backoff
// exponent.
func TestRunRouteBackoffPerCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, maxJitter)
		rr := runRoute(deadline(t, time.Minute), t, r, routeKeys,
			fails(status(http.StatusServiceUnavailable)), fails(status(http.StatusServiceUnavailable)))
		var at []time.Duration
		for _, c := range rr.calls {
			at = append(at, c.at)
		}
		ms := time.Millisecond
		want := []time.Duration{0, 500 * ms, 1500 * ms, 1500 * ms, 2000 * ms, 3000 * ms}
		if !slices.Equal(at, want) {
			t.Errorf("attempt times = %v, want %v", at, want)
		}
	})
}

func TestRunRouteAttemptTimeout(t *testing.T) {
	t.Run("with a secondary there is no retry on the slow model", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := pinned(testPolicy(), nil, maxJitter)
			rr := runRoute(deadline(t, time.Minute), t, r, routeKeys, hangs, succeeds)
			wantRun(t, rr, []int{0, 1}, []int{1}, 2, 1)
			if rr.err != nil || rr.calls[len(rr.calls)-1].at != 25*time.Second {
				t.Errorf("error %v, calls %+v; want the secondary at 25s", rr.err, rr.calls)
			}
		})
	})
	t.Run("without a secondary it is retried", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := pinned(testPolicy(), nil, noJitter)
			rr := runRoute(deadline(t, time.Minute), t, r, routeKeys[:1], hangs)
			wantRun(t, rr, []int{0, 0, 0}, []int{0, 0}, 3, 0)
		})
	})
	t.Run("the last candidate is retried", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := pinned(testPolicy(), nil, noJitter)
			rr := runRoute(deadline(t, 2*time.Minute), t, r, routeKeys, hangs, hangs)
			wantRun(t, rr, []int{0, 1, 1, 1}, []int{1, 1, 1}, 4, 1)
		})
	})
}

func TestRunRouteRetryAfterTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		limited := provider.FromStatus("ollama", http.StatusTooManyRequests, "60", "slow down")
		rr := runRoute(deadline(t, 30*time.Second), t, r, routeKeys, fails(limited), succeeds)
		wantRun(t, rr, []int{0, 1}, []int{1}, 2, 1)
		if rr.err != nil || rr.calls[len(rr.calls)-1].at != 0 {
			t.Errorf("error %v, calls %+v; want the fallback at once", rr.err, rr.calls)
		}
	})
}

func TestRunRouteNoTimeForFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		unavailable := status(http.StatusServiceUnavailable)
		rr := runRoute(deadline(t, 8*time.Second), t, r, routeKeys, func(Attempt) error {
			<-time.After(4 * time.Second)
			return unavailable
		}, succeeds)
		wantRun(t, rr, []int{0}, nil, 1, 0)
		if !errors.Is(rr.err, unavailable) {
			t.Errorf("error = %v, want the primary's", rr.err)
		}
	})
}

func TestRunRouteCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		r := pinned(testPolicy(), nil, noJitter)
		rr := runRoute(ctx, t, r, routeKeys, hangs, succeeds)
		wantRun(t, rr, []int{0}, nil, 1, 0)
		if pe := asError(t, rr.err); pe.Class != provider.ClassCancelled {
			t.Errorf("class = %s, want cancelled", pe.Class)
		}
	})
}

// openBreaker returns breakers that open after one failure, with key's already open.
func openBreaker(t *testing.T, keys ...Key) *Breakers {
	t.Helper()
	b := NewBreakers(1, time.Hour, nil, nil)
	for _, key := range keys {
		r := New(Policy{MaxAttempts: 1}, b)
		_, _ = r.Run(t.Context(), key, fails(status(http.StatusInternalServerError)), nil)
	}
	return b
}

func TestRunRouteBreaker(t *testing.T) {
	t.Run("primary open: the secondary makes the first attempt however short the time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := pinned(testPolicy(), openBreaker(t, primaryKey), noJitter)
			rr := runRoute(deadline(t, time.Second), t, r, routeKeys, succeeds, succeeds)
			wantRun(t, rr, []int{1}, nil, 1, 1)
			if rr.err != nil {
				t.Errorf("error = %v", rr.err)
			}
		})
	})
	t.Run("both open: nothing is called", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := pinned(testPolicy(), openBreaker(t, primaryKey, secondaryKey), noJitter)
			rr := runRoute(deadline(t, time.Minute), t, r, routeKeys, succeeds, succeeds)
			wantRun(t, rr, nil, nil, 0, 1)
			if !errors.Is(rr.err, ErrCircuitOpen) || !asError(t, rr.err).NotSent {
				t.Errorf("error = %+v, want an unsent refusal", rr.err)
			}
		})
	})
	t.Run("secondary open after a sent primary: not marked unsent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Three failures open a breaker, so the primary keeps its three attempts.
			b := NewBreakers(3, time.Hour, nil, nil)
			for range 3 {
				_, _ = New(Policy{MaxAttempts: 1}, b).Run(t.Context(), secondaryKey,
					fails(status(http.StatusInternalServerError)), nil)
			}
			r := pinned(testPolicy(), b, noJitter)
			rr := runRoute(deadline(t, time.Minute), t, r, routeKeys,
				fails(status(http.StatusServiceUnavailable)), succeeds)
			wantRun(t, rr, []int{0, 0, 0}, []int{0, 0, 1}, 0, 1)
			if !errors.Is(rr.err, ErrCircuitOpen) || asError(t, rr.err).NotSent {
				t.Errorf("error = %+v, want a refusal without NotSent", rr.err)
			}
		})
	})
	// The breaker opens during the primary's retries: the request moves on.
	t.Run("retry refused: fallback", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := pinned(testPolicy(), NewBreakers(2, time.Hour, nil, nil), noJitter)
			rr := runRoute(deadline(t, time.Minute), t, r, routeKeys,
				fails(status(http.StatusServiceUnavailable)), succeeds)
			if got := rr.attempts(t); !slices.Equal(got, []int{0, 0, 1}) || rr.err != nil || rr.res.Candidate != 1 {
				t.Errorf("candidates %v, result %+v, error %v; want 0, 0, 1", got, rr.res, rr.err)
			}
		})
	})
	t.Run("failures count per model", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := NewBreakers(3, time.Hour, nil, nil)
			r := pinned(testPolicy(), b, noJitter)
			runRoute(deadline(t, time.Minute), t, r, routeKeys,
				fails(status(http.StatusServiceUnavailable)), succeeds)
			rr := runRoute(deadline(t, time.Minute), t, r, routeKeys, succeeds, succeeds)
			wantRun(t, rr, []int{1}, nil, 1, 1) // the primary is open, the secondary is not
		})
	})
}

// The primary's breaker opens on its second attempt and refuses the planned third one. That
// attempt was reported before the backoff wait as a retry (rule 3), and a refusal reports
// nothing (rule 4), so every failed attempt is reported exactly once.
func TestRunRouteRefusedRetryReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), NewBreakers(2, time.Hour, nil, nil), noJitter)
		rr := runRoute(deadline(t, time.Minute), t, r, routeKeys,
			fails(status(http.StatusServiceUnavailable)), succeeds)
		wantRun(t, rr, []int{0, 0, 1}, []int{0, 0}, 3, 1)
		if rr.err != nil {
			t.Errorf("error = %v", rr.err)
		}
	})
}

// A cancel during the backoff wait ends the request: no retry and no fallback.
func TestRunRouteCancelDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(100*time.Millisecond, cancel)
		r := pinned(testPolicy(), nil, maxJitter)
		rr := runRoute(ctx, t, r, routeKeys, fails(status(http.StatusServiceUnavailable)), succeeds)
		wantRun(t, rr, []int{0}, []int{0}, 0, 0)
		if pe := asError(t, rr.err); pe.Class != provider.ClassCancelled {
			t.Errorf("class = %s, want cancelled", pe.Class)
		}
	})
}

// Recording the failed attempt takes time: a fallback that can no longer start is not made.
func TestRunRouteRequestEndsDuringReport(t *testing.T) {
	limited := provider.FromStatus("ollama", http.StatusTooManyRequests, "60", "slow down")
	cases := map[string]struct {
		report     func(cancel context.CancelFunc)
		wantClass  provider.Class
		wantUnsent bool
	}{
		// The only attempt was a 429, a refusal before any work: the error stays unsent.
		"too little time left": {
			report: func(context.CancelFunc) { <-time.After(27 * time.Second) }, wantClass: provider.ClassRateLimited,
			wantUnsent: true,
		},
		"cancelled": {report: func(cancel context.CancelFunc) { cancel() }, wantClass: provider.ClassCancelled},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				var called []int
				res, err := pinned(testPolicy(), nil, noJitter).RunRoute(ctx, routeKeys, func(a Attempt) error {
					called = append(called, a.Candidate)
					return limited
				}, func(FailedAttempt) { tc.report(cancel) })
				if !slices.Equal(called, []int{0}) || res.Attempt != 0 {
					t.Errorf("called %v, result %+v; want the primary only and nothing left to record", called, res)
				}
				if pe := asError(t, err); pe.Class != tc.wantClass || pe.NotSent != tc.wantUnsent {
					t.Errorf("error = %+v, want class %s, not sent %v", pe, tc.wantClass, tc.wantUnsent)
				}
			})
		})
	}
}

// An attempt timeout does not override MinAttemptTime: with 3s left the next model is not tried.
func TestRunRouteAttemptTimeoutNoTimeForFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		rr := runRoute(deadline(t, 28*time.Second), t, r, routeKeys, hangs, succeeds)
		wantRun(t, rr, []int{0}, nil, 1, 0)
		if pe := asError(t, rr.err); pe.Class != provider.ClassTimeout {
			t.Errorf("class = %s, want timeout", pe.Class)
		}
	})
}

func TestRunRouteNoCandidates(t *testing.T) {
	for name, r := range map[string]*Runner{"runner": New(testPolicy(), nil), "nil runner": nil} {
		t.Run(name, func(t *testing.T) {
			res, err := r.RunRoute(t.Context(), nil, func(Attempt) error {
				t.Error("fn called")
				return nil
			}, nil)
			if err == nil || res != (Result{}) {
				t.Errorf("RunRoute = %+v, %v; want an error and a zero result", res, err)
			}
		})
	}
}

// Single and a nil runner make one attempt per candidate, with no report required.
func TestRunRouteSingle(t *testing.T) {
	var called []int
	res, err := Single().RunRoute(t.Context(), routeKeys, func(a Attempt) error {
		called = append(called, a.Candidate)
		if a.Candidate == 0 {
			return status(http.StatusServiceUnavailable)
		}
		return nil
	}, nil)
	if err != nil || res.Candidate != 1 || !slices.Equal(called, []int{0, 1}) {
		t.Errorf("result %+v, error %v, calls %v", res, err, called)
	}
}
