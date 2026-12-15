package retry

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// spyObserver records the state changes and counts the refusals.
type spyObserver struct {
	mu      sync.Mutex
	states  []State
	rejects int
}

func (o *spyObserver) SetBreakerState(_, _ string, s State) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.states = append(o.states, s)
}

func (o *spyObserver) CountBreakerRejection(string, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rejects++
}

// finish admits one call to k and reports outcome o.
func finish(t *testing.T, b *Breakers, k Key, o Outcome) {
	t.Helper()
	ticket, perr := b.Allow(k)
	if perr != nil {
		t.Fatalf("Allow refused: %v", perr)
	}
	ticket.Done(o)
}

func wantRefused(t *testing.T, b *Breakers, k Key, retryAfter time.Duration) {
	t.Helper()
	ticket, perr := b.Allow(k)
	if ticket != nil || perr == nil {
		t.Fatalf("Allow admitted the call, want a refusal")
	}
	if !errors.Is(perr, ErrCircuitOpen) || perr.Class != provider.ClassProviderUnavailable || !perr.Retryable ||
		!perr.NotSent || perr.RetryAfter != retryAfter || perr.Provider != k.Provider {
		t.Errorf("refusal = %+v, want a retryable, unsent provider_unavailable with RetryAfter %v", perr, retryAfter)
	}
}

func TestBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	obs := &spyObserver{}
	b := NewBreakers(5, 30*time.Second, obs, nil)
	for range 4 {
		finish(t, b, testKey, Failure)
	}
	finish(t, b, testKey, Success) // resets the count
	for range 4 {
		finish(t, b, testKey, Failure)
	}
	finish(t, b, testKey, Neutral) // does not count
	finish(t, b, testKey, Failure) // the fifth in a row
	if _, perr := b.Allow(testKey); perr == nil {
		t.Fatal("breaker still closed after 5 consecutive failures")
	}
	if !slices.Equal(obs.states, []State{Closed, Open}) || obs.rejects != 1 {
		t.Errorf("states %v, rejections %d; want [closed open] and 1", obs.states, obs.rejects)
	}
}

func TestBreakerRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, 30*time.Second, nil, nil)
		finish(t, b, testKey, Failure)
		wantRefused(t, b, testKey, 30*time.Second)
		<-time.After(10*time.Second + 500*time.Millisecond)
		wantRefused(t, b, testKey, 20*time.Second) // 19.5s rounded up
		<-time.After(19*time.Second + 400*time.Millisecond)
		wantRefused(t, b, testKey, time.Second) // 0.1s, at least 1s
	})
}

func TestBreakerHalfOpen(t *testing.T) {
	cases := map[string]struct {
		probe  Outcome
		states []State
		check  func(t *testing.T, b *Breakers)
	}{
		"success closes": {Success, []State{Closed, Open, HalfOpen, Closed}, func(t *testing.T, b *Breakers) {
			t.Helper()
			for range 3 {
				finish(t, b, testKey, Neutral)
			}
		}},
		"failure reopens for a new period": {Failure, []State{Closed, Open, HalfOpen, Open}, func(t *testing.T, b *Breakers) {
			t.Helper()
			wantRefused(t, b, testKey, 30*time.Second)
			<-time.After(30 * time.Second)
			finish(t, b, testKey, Success)
		}},
		"neutral lets the next caller probe": {Neutral, []State{Closed, Open, HalfOpen}, func(t *testing.T, b *Breakers) {
			t.Helper()
			ticket, perr := b.Allow(testKey)
			if perr != nil {
				t.Fatalf("no new probe after a neutral one: %v", perr)
			}
			wantRefused(t, b, testKey, time.Second) // it is the only probe
			ticket.Done(Success)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				obs := &spyObserver{}
				b := NewBreakers(1, 30*time.Second, obs, nil)
				finish(t, b, testKey, Failure)
				<-time.After(30 * time.Second)

				// Exactly one of many concurrent callers is admitted.
				var (
					mu      sync.Mutex
					tickets []*Ticket
					wg      sync.WaitGroup
				)
				for range 20 {
					wg.Go(func() {
						if ticket, perr := b.Allow(testKey); perr == nil {
							mu.Lock()
							defer mu.Unlock()
							tickets = append(tickets, ticket)
						}
					})
				}
				wg.Wait()
				if len(tickets) != 1 {
					t.Fatalf("probes admitted = %d, want 1", len(tickets))
				}
				tickets[0].Done(tc.probe)
				// The whole sequence, before tc.check triggers more changes: an extra
				// notification (a second Closed, say) must not slip through.
				if !slices.Equal(obs.states, tc.states) {
					t.Errorf("states = %v, want %v", obs.states, tc.states)
				}
				tc.check(t, b)
			})
		})
	}
}

// A call admitted before the breaker opened does not close it when it ends late, and a
// ticket counts once.
func TestBreakerTickets(t *testing.T) {
	t.Run("stale success ignored", func(t *testing.T) {
		b := NewBreakers(1, time.Hour, nil, nil)
		old, perr := b.Allow(testKey)
		if perr != nil {
			t.Fatal(perr)
		}
		finish(t, b, testKey, Failure)
		old.Done(Success)
		if _, perr := b.Allow(testKey); perr == nil {
			t.Error("a stale success closed the breaker")
		}
	})
	t.Run("Done counts once", func(t *testing.T) {
		b := NewBreakers(2, time.Hour, nil, nil)
		ticket, perr := b.Allow(testKey)
		if perr != nil {
			t.Fatal(perr)
		}
		ticket.Done(Failure)
		ticket.Done(Failure)
		finish(t, b, testKey, Neutral) // still closed
	})
}

// Inside a synctest bubble the clock stands still, so the remaining cooldown is exact however
// long the test is paused.
func TestBreakerKeysIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, time.Hour, nil, nil)
		finish(t, b, testKey, Failure)
		others := []Key{{"anthropic", "m2"}, {"mock", "m1"}, {"mock", "m2"}}
		for _, k := range others {
			// Closed: admitted again and again, and one failure opens only that key.
			finish(t, b, k, Success)
			finish(t, b, k, Success)
		}
		wantRefused(t, b, testKey, time.Hour)

		finish(t, b, others[0], Failure)
		wantRefused(t, b, others[0], time.Hour)
		for _, k := range others[1:] {
			finish(t, b, k, Success) // still closed
		}
	})
}

// Two reports of one ticket count once, also when they race: with a threshold of two, one
// failed call must not open the breaker.
func TestBreakerConcurrentDoneCountsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(2, time.Hour, nil, nil)
		ticket, perr := b.Allow(testKey)
		if perr != nil {
			t.Fatal(perr)
		}
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { ticket.Done(Failure) })
		}
		wg.Wait()
		// One failure so far: the breaker is closed, and the second distinct failure opens it.
		finish(t, b, testKey, Failure)
		wantRefused(t, b, testKey, time.Hour)
	})
}

// A ticket reported twice with different outcomes counts the first one only.
func TestBreakerFirstReportWins(t *testing.T) {
	b := NewBreakers(1, time.Hour, nil, nil)
	ticket, perr := b.Allow(testKey)
	if perr != nil {
		t.Fatal(perr)
	}
	ticket.Done(Success)
	ticket.Done(Failure) // ignored: a threshold of 1 would open the breaker
	finish(t, b, testKey, Neutral)
}

func TestHealth(t *testing.T) {
	done, cancel := context.WithCancel(context.Background())
	cancel()
	cases := map[string]struct {
		ctx  context.Context //nolint:containedctx // test input
		err  error
		want Outcome
	}{
		"nil":              {context.Background(), nil, Success},
		"400":              {context.Background(), status(http.StatusBadRequest), Success},
		"404":              {context.Background(), status(http.StatusNotFound), Success},
		"429":              {context.Background(), status(http.StatusTooManyRequests), Success},
		"500":              {context.Background(), status(http.StatusInternalServerError), Failure},
		"529":              {context.Background(), status(529), Failure},
		"no status":        {context.Background(), &provider.Error{Class: provider.ClassProviderUnavailable}, Failure},
		"attempt timeout":  {context.Background(), attemptTimeoutError("p", time.Second, nil), Failure},
		"timeout with 4xx": {context.Background(), attemptTimeoutError("p", time.Second, status(http.StatusNotFound)), Failure},
		"plain error":      {context.Background(), errors.New("x"), Failure},
		"cancelled class":  {context.Background(), &provider.Error{Class: provider.ClassCancelled}, Neutral},
		"request done":     {done, status(http.StatusInternalServerError), Neutral},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := Health(tc.err, tc.ctx); got != tc.want {
				t.Errorf("Health(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

func TestRunWithBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(2, 30*time.Second, nil, nil)
		p := testPolicy()
		p.MaxAttempts = 5
		r := pinned(p, b, noJitter)
		calls, reports := 0, 0
		run := func() (Result, error) {
			return r.Run(t.Context(), testKey, func(Attempt) error {
				calls++
				return status(http.StatusInternalServerError)
			}, func(int, time.Duration, error) { reports++ })
		}

		// It opens during the retries of one request: the next attempt is refused.
		res, err := run()
		if calls != 2 || reports != 2 || res.Attempt != 0 || !errors.Is(err, ErrCircuitOpen) {
			t.Errorf("calls %d, reports %d, result %+v, error %v; want 2, 2, attempt 0, open", calls, reports, res, err)
		}
		// The first attempt of the next request is refused.
		res, err = run()
		if calls != 2 || res.Attempt != 0 || !errors.Is(err, ErrCircuitOpen) {
			t.Errorf("calls %d, result %+v, error %v; want no call", calls, res, err)
		}
	})
}

// A request that has ended while it waits for the breaker gets its own timeout or cancelled
// error, and no refusal is counted for it; a live request in the same state is refused and
// counted.
func TestBreakerAllowEndedRequest(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithTimeout(context.Background(), time.Nanosecond)
	defer stop()
	<-expired.Done()

	// prepare brings a fresh breaker into the state under test.
	states := map[string]func(t *testing.T, b *Breakers){
		"open": func(t *testing.T, b *Breakers) { finish(t, b, testKey, Failure) },
		"half-open, probe out": func(t *testing.T, b *Breakers) {
			finish(t, b, testKey, Failure)
			<-time.After(30 * time.Second)
			if _, perr := b.Allow(testKey); perr != nil { // the probe, never finished
				t.Fatalf("probe refused: %v", perr)
			}
		},
	}
	for sname, prepare := range states {
		t.Run(sname, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				obs := &spyObserver{}
				b := NewBreakers(1, 30*time.Second, obs, nil)
				prepare(t, b)
				for cname, tc := range map[string]struct {
					ctx   context.Context //nolint:containedctx // test input
					class provider.Class
				}{
					"client gone":      {cancelled, provider.ClassCancelled},
					"deadline reached": {expired, provider.ClassTimeout},
				} {
					ticket, perr := b.allow(tc.ctx, testKey)
					if ticket != nil || perr == nil || perr.Class != tc.class || errors.Is(perr, ErrCircuitOpen) {
						t.Errorf("%s: allow = %v, %+v; want the request's own %s error", cname, ticket, perr, tc.class)
					}
				}
				if obs.rejects != 0 {
					t.Errorf("rejections = %d, want 0 for requests that had ended", obs.rejects)
				}
				// A live request is refused and counted.
				if ticket, perr := b.allow(t.Context(), testKey); ticket != nil || !errors.Is(perr, ErrCircuitOpen) {
					t.Errorf("live request: allow = %v, %v; want the circuit-open refusal", ticket, perr)
				}
				if obs.rejects != 1 {
					t.Errorf("rejections = %d, want 1 for the live request", obs.rejects)
				}
			})
		})
	}
}

// An admitted call is returned even when the request has ended: Run checks the context after
// admission and releases the ticket, so a probe slot is never lost here.
func TestBreakerAllowAdmitsEndedRequest(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	t.Run("closed", func(t *testing.T) {
		b := NewBreakers(1, time.Hour, nil, nil)
		ticket, perr := b.allow(cancelled, testKey)
		if ticket == nil || perr != nil {
			t.Fatalf("allow = %v, %v; want an admitted call", ticket, perr)
		}
		ticket.Done(Neutral)
	})
	t.Run("cooldown over", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := NewBreakers(1, 30*time.Second, nil, nil)
			finish(t, b, testKey, Failure)
			<-time.After(30 * time.Second)
			ticket, perr := b.allow(cancelled, testKey)
			if ticket == nil || perr != nil {
				t.Fatalf("allow = %v, %v; want the probe admitted", ticket, perr)
			}
			ticket.Done(Neutral) // as Run does for an ended request
			finish(t, b, testKey, Success)
		})
	})
}

func TestBreakerDisabled(t *testing.T) {
	b := NewBreakers(0, time.Second, nil, nil)
	if b != nil {
		t.Fatal("NewBreakers(0) is not nil")
	}
	if ticket, perr := b.Allow(testKey); ticket != nil || perr != nil {
		t.Errorf("nil Allow = %v, %v", ticket, perr)
	}
	r := New(Policy{MaxAttempts: 1}, b)
	for range 20 {
		if _, err := r.Run(t.Context(), testKey, func(Attempt) error {
			return status(http.StatusInternalServerError)
		}, nil); errors.Is(err, ErrCircuitOpen) {
			t.Fatal("disabled breaker refused a call")
		}
	}
}

// runCatching runs r.Run and returns what it panicked with, or nil when it returned.
func runCatching(ctx context.Context, r *Runner, fn func(Attempt) error, report Report) (recovered any) {
	defer func() { recovered = recover() }()
	_, _ = r.Run(ctx, testKey, fn, report)
	return nil
}

// A half-open probe whose fn panics must not keep its slot: the panic goes on to the caller
// unchanged, the attempt context ends, and the next caller is admitted as the new probe.
func TestRunProbePanicReleasesSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, 30*time.Second, nil, nil)
		finish(t, b, testKey, Failure)
		<-time.After(30 * time.Second) // the next Allow is the probe

		boom := &struct{ msg string }{"boom"} // a pointer: it must come back as the same value
		var attemptCtx context.Context
		calls, reports := 0, 0
		got := runCatching(t.Context(), pinned(testPolicy(), b, noJitter), func(a Attempt) error {
			calls++
			attemptCtx = a.Ctx
			panic(boom)
		}, func(int, time.Duration, error) { reports++ })
		if got != boom {
			t.Fatalf("recovered %v, want the original panic value", got)
		}
		if calls != 1 || reports != 0 {
			t.Errorf("calls %d, reports %d; want one attempt and no retry after a panic", calls, reports)
		}
		if attemptCtx.Err() == nil {
			t.Error("attempt context is still alive after the panic")
		}
		if t.Context().Err() != nil {
			t.Error("the request context ended; only the attempt context should")
		}
		// The panic is no failure: the breaker did not reopen, and the probe slot is free.
		ticket, perr := b.Allow(testKey)
		if perr != nil {
			t.Fatalf("next caller refused after a panicking probe: %v", perr)
		}
		wantRefused(t, b, testKey, time.Second) // the new probe is the only one out
		ticket.Done(Success)
		finish(t, b, testKey, Success) // closed again
	})
}

// A panic is neither a failure nor a success for a closed breaker: the count of consecutive
// failures stays as it was.
func TestRunPanicIsNeutralForClosedBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(3, 30*time.Second, nil, nil)
		finish(t, b, testKey, Failure)
		finish(t, b, testKey, Failure)

		got := runCatching(t.Context(), pinned(testPolicy(), b, noJitter), func(Attempt) error {
			panic("boom")
		}, nil)
		if got != "boom" {
			t.Fatalf("recovered %v, want the original panic value", got)
		}
		// Still closed: a panic opened nothing.
		ticket, perr := b.Allow(testKey)
		if perr != nil {
			t.Fatalf("breaker refused after a panic: %v", perr)
		}
		// And the panic did not reset the count either: one more failure makes the third.
		ticket.Done(Failure)
		wantRefused(t, b, testKey, 30*time.Second)
	})
}

// A panic with an attempt timeout set stops the timer: nothing fires later and the next
// request on the same runner works.
func TestRunPanicWithAttemptTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBreakers(1, 30*time.Second, nil, nil)
		r := pinned(testPolicy(), b, noJitter) // AttemptTimeout 25s
		if got := runCatching(t.Context(), r, func(Attempt) error { panic("boom") }, nil); got != "boom" {
			t.Fatalf("recovered %v, want the original panic value", got)
		}
		<-time.After(time.Minute) // past the attempt timeout and the breaker's open period
		res, err := r.Run(t.Context(), testKey, func(Attempt) error { return nil }, nil)
		if err != nil || res.Attempt != 1 {
			t.Errorf("run after a panic = %+v, %v; want success on attempt 1", res, err)
		}
	})
}
