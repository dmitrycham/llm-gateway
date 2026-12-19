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

var errGate = errors.New("gate refused")

// gateCall is one call of the gate as it saw it.
type gateCall struct{ n, candidate int }

// runGated is runRoute with a gate; refuse decides per call. The gate returns no release.
func runGated(ctx context.Context, t *testing.T, r *Runner, keys []Key, refuse func(gateCall) error,
	fns ...func(a Attempt) error,
) (routeResult, []gateCall) {
	t.Helper()
	return runGatedRelease(ctx, t, r, keys, func(g gateCall) (func(), error) { return nil, refuse(g) }, fns...)
}

// runGatedRelease is runGated with a gate that also decides the release function per call.
func runGatedRelease(ctx context.Context, t *testing.T, r *Runner, keys []Key,
	gate func(gateCall) (func(), error), fns ...func(a Attempt) error,
) (routeResult, []gateCall) {
	t.Helper()
	var (
		out   routeResult
		gates []gateCall
	)
	out.res, out.err = r.RunRouteGated(ctx, keys, func(_ context.Context, n, candidate int) (func(), error) {
		g := gateCall{n, candidate}
		gates = append(gates, g)
		return gate(g)
	}, func(a Attempt) error {
		out.calls = append(out.calls, call{candidate: a.Candidate, n: a.N})
		return fns[a.Candidate](a)
	}, func(f FailedAttempt) { out.reports = append(out.reports, f) })
	return out, gates
}

func refuseCandidate(c int) func(gateCall) error {
	return func(g gateCall) error {
		if g.candidate == c {
			return errGate
		}
		return nil
	}
}

func TestRunRouteGatedRefusalFallsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		rr, gates := runGated(deadline(t, time.Minute), t, r, routeKeys, refuseCandidate(0), succeeds, succeeds)
		// No report for the refusal; the fallback's attempt number starts at 1.
		wantRun(t, rr, []int{1}, nil, 1, 1)
		if rr.err != nil {
			t.Errorf("error = %v", rr.err)
		}
		if want := []gateCall{{1, 0}, {1, 1}}; !slices.Equal(gates, want) {
			t.Errorf("gate calls = %v, want %v", gates, want)
		}
	})
}

func TestRunRouteGatedRefusalFreesProbeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := openBreaker(t, primaryKey)
		time.Sleep(time.Hour) // synctest clock: the breaker may now let a probe through
		r := pinned(testPolicy(), b, noJitter)
		rr, _ := runGated(deadline(t, time.Minute), t, r, routeKeys, refuseCandidate(0), succeeds, succeeds)
		wantRun(t, rr, []int{1}, nil, 1, 1)

		// The refused probe was released as Neutral: the next call is admitted as a probe
		// instead of being refused with ErrCircuitOpen.
		ticket, refused := b.Allow(primaryKey)
		if refused != nil {
			t.Fatalf("Allow after a gate refusal = %v, want the probe slot to be free", refused)
		}
		ticket.Done(Neutral)
	})
}

func TestRunRouteGatedRefusalLastCandidate(t *testing.T) {
	cases := map[string]struct {
		keys          []Key
		refuse        func(gateCall) error
		fns           []func(Attempt) error
		wantCandidate int
		wantAttempts  []int
	}{
		"only candidate": {
			keys: routeKeys[:1], refuse: refuseCandidate(0), fns: []func(Attempt) error{succeeds},
			wantCandidate: 0,
		},
		"both refuse": {
			keys: routeKeys, refuse: func(gateCall) error { return errGate },
			fns: []func(Attempt) error{succeeds, succeeds}, wantCandidate: 1,
		},
		"last refuses after a failed primary": {
			keys: routeKeys, refuse: refuseCandidate(1),
			fns:           []func(Attempt) error{fails(status(http.StatusBadGateway)), succeeds},
			wantCandidate: 1, wantAttempts: []int{0, 0, 0},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := pinned(testPolicy(), nil, noJitter)
				rr, _ := runGated(deadline(t, time.Minute), t, r, tc.keys, tc.refuse, tc.fns...)
				if rr.err != errGate { //nolint:errorlint // the gate's error must come back as is
					t.Errorf("error = %#v, want the gate's error unchanged", rr.err)
				}
				if rr.res.Attempt != 0 || rr.res.Candidate != tc.wantCandidate {
					t.Errorf("result = %+v, want attempt 0 of candidate %d", rr.res, tc.wantCandidate)
				}
				if got := rr.attempts(t); !slices.Equal(got, tc.wantAttempts) {
					t.Errorf("candidates called = %v, want %v", got, tc.wantAttempts)
				}
			})
		})
	}
}

// The gate refuses the retry of a failed attempt: that attempt was reported once as a retry,
// and the request ends with the gate's error.
func TestRunRouteGatedRefusesRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		// No fallback: the primary's second attempt is refused.
		rr, gates := runGated(deadline(t, time.Minute), t, r, routeKeys[:1],
			func(g gateCall) error {
				if g.n == 2 {
					return errGate
				}
				return nil
			}, fails(status(http.StatusServiceUnavailable)))
		if rr.err != errGate { //nolint:errorlint // returned as is
			t.Errorf("error = %#v, want the gate's error", rr.err)
		}
		if got := rr.attempts(t); !slices.Equal(got, []int{0}) {
			t.Errorf("candidates called = %v, want one attempt", got)
		}
		if got := rr.next(t); !slices.Equal(got, []int{0}) {
			t.Errorf("reported Next = %v, want the failed attempt reported once", got)
		}
		if want := []gateCall{{1, 0}, {2, 0}}; !slices.Equal(gates, want) {
			t.Errorf("gate calls = %v, want %v", gates, want)
		}
	})
}

// A refusal of the fallback after a failed primary: the failed attempts are reported, and
// the request ends with the gate's error (rule 5).
func TestRunRouteGatedFallbackRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		rr, _ := runGated(deadline(t, time.Minute), t, r, routeKeys, refuseCandidate(1),
			fails(status(http.StatusServiceUnavailable)), succeeds)
		if rr.err != errGate { //nolint:errorlint // returned as is
			t.Errorf("error = %#v, want the gate's error", rr.err)
		}
		if rr.res.Attempt != 0 || rr.res.Candidate != 1 {
			t.Errorf("result = %+v, want attempt 0 of candidate 1", rr.res)
		}
		if got := rr.next(t); !slices.Equal(got, []int{0, 0, 1}) {
			t.Errorf("reported Next = %v, want [0 0 1]", got)
		}
	})
}

func TestRunRouteGatedArguments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		rr, gates := runGated(deadline(t, time.Minute), t, r, routeKeys, func(gateCall) error { return nil },
			inTurn(status(http.StatusServiceUnavailable), status(http.StatusServiceUnavailable),
				status(http.StatusServiceUnavailable)), succeeds)
		// Three failed attempts on the primary, then the fallback: n runs on across candidates.
		want := []gateCall{{1, 0}, {2, 0}, {3, 0}, {4, 1}}
		if !slices.Equal(gates, want) {
			t.Errorf("gate calls = %v, want %v", gates, want)
		}
		wantRun(t, rr, []int{0, 0, 0, 1}, []int{0, 0, 1}, 4, 1)
	})
}

// Result.Err keeps the attempt's own NotSent: after a sent attempt the request's error loses it,
// but the last attempt never reached the provider, so a handler charging by Result.Err does
// not charge it.
func TestRunRouteResultErrKeepsNotSent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPolicy()
		p.MaxAttempts = 2
		r := pinned(p, nil, noJitter)
		rr := runRoute(deadline(t, time.Minute), t, r, routeKeys[:1],
			inTurn(status(http.StatusInternalServerError), unsent(nil)))
		if rr.res.Attempt != 2 {
			t.Fatalf("result = %+v, want the second attempt", rr.res)
		}
		if own := asError(t, rr.res.Err); !own.NotSent {
			t.Errorf("Result.Err = %+v, want NotSent kept", own)
		}
		if got := asError(t, rr.err); got.NotSent {
			t.Errorf("request error = %+v, want NotSent dropped after a sent attempt", got)
		}
	})
}

// A successful attempt has a nil Err.
func TestRunRouteResultErrNilOnSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		rr := runRoute(deadline(t, time.Minute), t, r, routeKeys[:1], succeeds)
		if rr.err != nil || rr.res.Err != nil {
			t.Errorf("error %v, Result.Err %v; want nil, nil", rr.err, rr.res.Err)
		}
	})
}

func TestRunRouteNilGateIsRunRoute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := func(gated bool) routeResult {
			r := pinned(testPolicy(), nil, noJitter)
			var out routeResult
			fn := func(a Attempt) error {
				out.calls = append(out.calls, call{candidate: a.Candidate, n: a.N})
				if a.Candidate == 0 {
					return status(http.StatusServiceUnavailable)
				}
				return nil
			}
			rep := func(f FailedAttempt) { out.reports = append(out.reports, f) }
			if gated {
				out.res, out.err = r.RunRouteGated(deadline(t, time.Minute), routeKeys, nil, fn, rep)
			} else {
				out.res, out.err = r.RunRoute(deadline(t, time.Minute), routeKeys, fn, rep)
			}
			return out
		}
		a, b := run(false), run(true)
		if a.res.Attempt != b.res.Attempt || a.res.Candidate != b.res.Candidate || a.err != nil || b.err != nil ||
			!slices.Equal(a.calls, b.calls) || !slices.Equal(a.next(t), b.next(t)) {
			t.Errorf("nil gate differs from RunRoute: %+v vs %+v", a, b)
		}
	})
}

// releases counts the calls of the release functions a test gate hands out.
type releases struct{ calls []gateCall }

// gate returns a gate that admits every call after sleeping slow(g), and hands out a release
// that records g. refuse, when not nil, refuses a call after the sleep.
func (r *releases) gate(slow func(gateCall) time.Duration, refuse func(gateCall) error) func(gateCall) (func(), error) {
	return func(g gateCall) (func(), error) {
		if slow != nil {
			time.Sleep(slow(g)) // synctest clock
		}
		if refuse != nil {
			if err := refuse(g); err != nil {
				return func() { r.calls = append(r.calls, g) }, err
			}
		}
		return func() { r.calls = append(r.calls, g) }, nil
	}
}

// The gate may take time. A retry that passed the time check before the gate but has too little
// time left after it is not made: the gate's release runs once, the breaker slot is freed, and the
// request ends with the error of the attempt before (rule 2).
func TestRunRouteGatedSlowGateEndsRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rel releases
		r := pinned(testPolicy(), nil, noJitter)
		// 8s in all: 4s left at the second attempt after a 4s gate, less than MinAttemptTime (5s).
		rr, gates := runGatedRelease(deadline(t, 8*time.Second), t, r, routeKeys[:1],
			rel.gate(func(g gateCall) time.Duration {
				if g.n == 2 {
					return 4 * time.Second
				}
				return 0
			}, nil), fails(status(http.StatusServiceUnavailable)))
		if got := rr.attempts(t); !slices.Equal(got, []int{0}) {
			t.Errorf("candidates called = %v, want only the first attempt", got)
		}
		if want := []gateCall{{1, 0}, {2, 0}}; !slices.Equal(gates, want) {
			t.Errorf("gate calls = %v, want %v", gates, want)
		}
		if want := []gateCall{{2, 0}}; !slices.Equal(rel.calls, want) {
			t.Errorf("release calls = %v, want only the attempt that did not start %v", rel.calls, want)
		}
		if got := asError(t, rr.err); got.Status != http.StatusServiceUnavailable {
			t.Errorf("error = %v, want the first attempt's 503", rr.err)
		}
		if rr.res.Attempt != 0 || rr.res.Candidate != 0 {
			t.Errorf("result = %+v, want attempt 0 (nothing left to record)", rr.res)
		}
		if got := rr.next(t); !slices.Equal(got, []int{0}) {
			t.Errorf("reported Next = %v, want the first attempt reported once", got)
		}
	})
}

// The same for the fallback: the primary's attempts were reported, the fallback's gate is slow, and
// the request ends with the primary's error and the primary as the last candidate.
func TestRunRouteGatedSlowGateEndsFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rel releases
		r := pinned(testPolicy(), nil, noJitter)
		rr, _ := runGatedRelease(deadline(t, 8*time.Second), t, r, routeKeys,
			rel.gate(func(g gateCall) time.Duration {
				if g.candidate == 1 {
					return 4 * time.Second
				}
				return 0
			}, nil), fails(status(http.StatusServiceUnavailable)), succeeds)
		if got := rr.attempts(t); !slices.Equal(got, []int{0, 0, 0}) {
			t.Errorf("candidates called = %v, want the primary's three attempts", got)
		}
		if want := []gateCall{{4, 1}}; !slices.Equal(rel.calls, want) {
			t.Errorf("release calls = %v, want %v", rel.calls, want)
		}
		if got := asError(t, rr.err); got.Status != http.StatusServiceUnavailable {
			t.Errorf("error = %v, want the primary's 503", rr.err)
		}
		if rr.res.Attempt != 0 || rr.res.Candidate != 0 {
			t.Errorf("result = %+v, want attempt 0 with the primary as the last candidate", rr.res)
		}
		if got := rr.next(t); !slices.Equal(got, []int{0, 0, 1}) {
			t.Errorf("reported Next = %v, want [0 0 1]", got)
		}
	})
}

// A slow gate for the first attempt does not stop it: the first attempt always may start, whatever
// MinAttemptTime says, and its release is not called.
func TestRunRouteGatedSlowGateFirstAttemptStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rel releases
		r := pinned(testPolicy(), nil, noJitter)
		rr, _ := runGatedRelease(deadline(t, 8*time.Second), t, r, routeKeys[:1],
			rel.gate(func(gateCall) time.Duration { return 4 * time.Second }, nil), succeeds)
		wantRun(t, rr, []int{0}, nil, 1, 0)
		if rr.err != nil {
			t.Errorf("error = %v", rr.err)
		}
		if len(rel.calls) != 0 {
			t.Errorf("release calls = %v, want none for an attempt that started", rel.calls)
		}
	})
}

// A request that ends while the gate works makes no attempt, even the first, and the release runs.
func TestRunRouteGatedRequestEndsDuringGate(t *testing.T) {
	cases := map[string]struct {
		end       func(cancel context.CancelFunc) // runs inside the gate
		wantClass provider.Class
	}{
		"cancelled": {end: func(cancel context.CancelFunc) { cancel() }, wantClass: provider.ClassCancelled},
		"deadline": {
			end:       func(context.CancelFunc) { time.Sleep(10 * time.Second) },
			wantClass: provider.ClassTimeout,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var rel releases
				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				r := pinned(testPolicy(), nil, noJitter)
				rr, _ := runGatedRelease(ctx, t, r, routeKeys, func(g gateCall) (func(), error) {
					tc.end(cancel)
					return func() { rel.calls = append(rel.calls, g) }, nil
				}, succeeds, succeeds)
				if len(rr.calls) != 0 {
					t.Errorf("attempts = %v, want none", rr.calls)
				}
				if want := []gateCall{{1, 0}}; !slices.Equal(rel.calls, want) {
					t.Errorf("release calls = %v, want %v", rel.calls, want)
				}
				if got := asError(t, rr.err); got.Class != tc.wantClass {
					t.Errorf("error = %v, want class %s", rr.err, tc.wantClass)
				}
				if rr.res.Attempt != 0 || rr.res.Candidate != 0 {
					t.Errorf("result = %+v, want attempt 0 of candidate 0", rr.res)
				}
			})
		})
	}
}

// The slow gate that ends the request frees the half-open probe slot of the breaker, as a
// refusal does.
func TestRunRouteGatedSlowGateFreesProbeSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := openBreaker(t, primaryKey)
		time.Sleep(time.Hour) // the breaker may now let a probe through
		var rel releases
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := pinned(testPolicy(), b, noJitter)
		rr, _ := runGatedRelease(ctx, t, r, routeKeys[:1], func(g gateCall) (func(), error) {
			cancel()
			return func() { rel.calls = append(rel.calls, g) }, nil
		}, succeeds)
		if len(rr.calls) != 0 || len(rel.calls) != 1 {
			t.Fatalf("attempts %v, releases %v; want none and one", rr.calls, rel.calls)
		}
		ticket, refused := b.Allow(primaryKey)
		if refused != nil {
			t.Fatalf("Allow after the gate ended the request = %v, want the probe slot to be free", refused)
		}
		ticket.Done(Neutral)
	})
}

// A gate that admits without a release (nil) is fine even when the attempt cannot start.
func TestRunRouteGatedNilRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := pinned(testPolicy(), nil, noJitter)
		rr, _ := runGatedRelease(deadline(t, 8*time.Second), t, r, routeKeys[:1],
			func(g gateCall) (func(), error) {
				if g.n == 2 {
					time.Sleep(4 * time.Second)
				}
				return nil, nil
			}, fails(status(http.StatusServiceUnavailable)))
		if got := asError(t, rr.err); got.Status != http.StatusServiceUnavailable {
			t.Errorf("error = %v, want the first attempt's 503", rr.err)
		}
		if got := rr.attempts(t); !slices.Equal(got, []int{0}) {
			t.Errorf("candidates called = %v, want one attempt", got)
		}
	})
}

// A refusal never calls the release it returned, and an attempt that starts never does either,
// whatever its outcome.
func TestRunRouteGatedReleaseOnlyForUnstartedAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var rel releases
		r := pinned(testPolicy(), nil, noJitter)
		rr, gates := runGatedRelease(deadline(t, time.Minute), t, r, routeKeys,
			rel.gate(nil, refuseCandidate(1)),
			inTurn(status(http.StatusServiceUnavailable), status(http.StatusServiceUnavailable),
				status(http.StatusServiceUnavailable)), succeeds)
		if rr.err != errGate { //nolint:errorlint // returned as is
			t.Errorf("error = %#v, want the gate's error (the fallback was refused)", rr.err)
		}
		if len(gates) != 4 {
			t.Errorf("gate calls = %v, want three on the primary and one refused", gates)
		}
		if len(rel.calls) != 0 {
			t.Errorf("release calls = %v, want none: three attempts started and one gate refused", rel.calls)
		}
	})
}
