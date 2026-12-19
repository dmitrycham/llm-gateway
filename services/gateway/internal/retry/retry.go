// Package retry runs the provider attempts of one request: a per-attempt timeout, bounded
// retries with full-jitter backoff, a circuit breaker per provider and model, and the
// fallback to the next candidate model before the first chunk (spec §4.3, §6.1, §6.2,
// ADR-003). Only the gateway retries; its callers never do.
//
// An attempt is retried only when its error is a *provider.Error with Retryable set, the
// request still has time and the attempt limit is not reached. The handler records every
// attempt that called the provider; a call the breaker refuses makes no attempt.
//
// Breaker state lives in process memory, so every replica keeps its own breakers; the spec
// accepts this (§6.2).
package retry

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// Policy bounds the attempts of one request (spec §4.3, §6.2, §10).
type Policy struct {
	// MaxAttempts is at least 1; 1 means no retries.
	MaxAttempts int
	// BaseDelay is the backoff cap before the second attempt; it doubles for each later one.
	BaseDelay time.Duration
	// MaxDelay caps the backoff.
	MaxDelay time.Duration
	// AttemptTimeout bounds one attempt; 0 lets an attempt use all the remaining time.
	AttemptTimeout time.Duration
	// MinAttemptTime is the least request time a retry needs: no attempt after the first
	// starts with less left. The first attempt always starts, however short the deadline.
	MinAttemptTime time.Duration
}

// Key names a breaker: the provider and the provider's own model name.
type Key struct{ Provider, Model string }

// Attempt is one provider call.
//
// The attempt timeout ends Ctx until the attempt settles. A call that returns a complete
// result (Generate, Embed) settles when fn returns. A stream fn must call Settle at its
// commit point, after the first Recv returned text or io.EOF and before it hands the stream
// on: from then on only the request deadline ends Ctx.
type Attempt struct {
	// N is the 1-based attempt number.
	N int
	// Candidate is the index into RunRoute's keys of the model this attempt calls; 0 in Run.
	Candidate int
	// Ctx carries N (provider.WithAttempt), the attempt timeout and the request deadline.
	Ctx context.Context //nolint:containedctx // handed to one attempt only

	// at is the runner's state of this attempt; nil in an Attempt built outside Run.
	at *attempt
}

// Settle stops the attempt timer, so the attempt timeout no longer ends Ctx. It returns
// false when the timer had already fired: Ctx is cancelled, and fn must drop what it got
// (close the stream) and return an error, which Run turns into a retryable attempt
// timeout. It returns true when the attempt has no timer or the timer had not fired.
func (a Attempt) Settle() bool {
	if a.at == nil {
		return true
	}
	return a.at.settle()
}

// Result tells the handler which attempt the returned error or success belongs to.
type Result struct {
	// Attempt is the number of the last attempt that called the provider and that the
	// handler must record, or 0 when there is none to record: ctx had ended before the
	// first attempt, the breaker or the gate (RunRouteGated) refused the call, ctx ended
	// before the attempt started, or too little time was left for it. Any earlier attempt was
	// already recorded through Report.
	Attempt int
	// Candidate is the index into RunRoute's keys of the candidate of Attempt; when Attempt
	// is 0, the candidate whose error is returned. Always 0 in Run.
	Candidate int
	// Start is when that attempt started.
	Start time.Time
	// Latency is its duration, until fn returned.
	Latency time.Duration
	// Err is that attempt's own error, nil for a success. The returned error speaks for the
	// whole request and loses NotSent once an earlier attempt may have been sent (sentAware);
	// Err keeps it, so the handler does not charge an attempt that never reached the provider.
	Err error
}

// FailedAttempt is a failed attempt after which RunRoute plans another one.
type FailedAttempt struct {
	// Candidate is the index into RunRoute's keys of the model the attempt called.
	Candidate int
	// N is the request-wide 1-based attempt number.
	N       int
	Latency time.Duration
	Err     error
	// Next is the candidate of the planned attempt: Candidate for a retry, a later index for
	// a fallback.
	Next int
}

// RouteReport is RunRoute's Report: called for every failed attempt that is not the one
// Result names, before the next attempt. The handler records the attempt there. The
// planned attempt may never start (as for Report), and Report is then its only record.
type RouteReport func(FailedAttempt)

// errNoCandidates is RunRoute's error for an empty list of keys: a programming error.
var errNoCandidates = errors.New("retry: no candidates")

// Report is called for every failed attempt after which Run plans a retry, before the
// backoff wait ends. The handler records the attempt there.
//
// The planned retry may never start: ctx can end during Report or the wait, the time left
// can fall below MinAttemptTime, or the breaker can refuse it. Run then returns
// Result.Attempt == 0, and the attempt Report got is the last one that called the provider;
// Report is its only record.
type Report func(n int, latency time.Duration, err error)

// errAttemptTimeout is the cancel cause of an attempt that hit its own timeout.
var errAttemptTimeout = errors.New("attempt timeout")

// errAttemptPanicked is the cancel cause of an attempt whose fn panicked.
var errAttemptPanicked = errors.New("attempt panicked")

// Runner runs the attempts of one request. It is safe for concurrent use.
type Runner struct {
	policy   Policy
	breakers *Breakers
	// jitter returns a random duration in [0, ceiling); nil means uniform (rand.N). Tests
	// replace it to pin the backoff.
	jitter func(ceiling time.Duration) time.Duration
}

// single is the runner of Single.
var single = &Runner{policy: Policy{MaxAttempts: 1}}

// New returns a runner with policy p and the breakers b (nil: no breaker). A MaxAttempts
// below 1 is taken as 1.
func New(p Policy, b *Breakers) *Runner {
	p.MaxAttempts = max(p.MaxAttempts, 1)
	return &Runner{policy: p, breakers: b}
}

// Single is the behaviour before retries existed: one attempt, no attempt timeout, no
// breaker.
func Single() *Runner { return single }

// Run calls fn for attempt 1, 2, … until one succeeds or no retry is allowed, and returns
// the last attempt's error. A nil runner behaves as Single. report may be nil.
//
// fn must use Attempt.Ctx for the provider call. On success that context stays alive (a
// stream keeps reading from it) until ctx ends, so the caller must end ctx, as the handlers
// do with their own deferred cancel.
//
// A nil error from fn is always a success, even when the attempt timer fired after fn got
// its result: a complete result is already paid and must not be retried. A stream fn must
// therefore call Attempt.Settle at its commit point and fail when Settle returns false. An
// error that the attempt timer caused (a cancel with no answer from the provider) becomes a
// retryable timeout and a breaker failure when the timer ended the attempt before ctx did;
// it is retried only while ctx has time. A provider answer with a status, or any other
// error, keeps its own class even when the timer fired at the same time.
//
// A ctx that has already ended makes no attempt: Run returns Result.Attempt == 0 and the
// timeout or cancelled error of ctx.
//
// When an earlier attempt may have reached the provider, the returned error never has
// NotSent set, even when the last attempt or the breaker refusal had it, so the handlers
// do not mark the reply safe to repeat.
func (r *Runner) Run(ctx context.Context, key Key, fn func(Attempt) error, report Report) (Result, error) {
	// With one candidate, RunRoute never falls back, and its rules are those above.
	var rr RouteReport
	if report != nil {
		rr = func(f FailedAttempt) { report(f.N, f.Latency, f.Err) }
	}
	return r.RunRoute(ctx, []Key{key}, fn, rr)
}

// RunRoute runs the candidates (keys) of one request in order: the primary first, then each
// fallback (ADR-003, spec §6.1, §6.2). It returns the error of the last attempt, or of the
// last breaker or gate refusal, when none succeeds. A nil runner behaves as Single. report
// may be nil. fn calls the model of Attempt.Candidate; what Run says about fn, Attempt.Ctx,
// Settle, attempt timeouts and an ended ctx holds here too.
//
//  1. Attempt numbers run on across candidates (1, 2, 3, then 4 on the next candidate), and
//     provider.WithAttempt gets that request-wide number. MaxAttempts, the backoff exponent
//     and the backoff count per candidate: each candidate gets up to MaxAttempts attempts.
//  2. The request's first provider attempt always starts, however short the deadline, also
//     when the primary's breaker refused and the secondary makes it. Every later attempt, a
//     candidate's first included, needs ctx alive and at least MinAttemptTime left.
//  3. Within a candidate, retries work exactly as in Run (breaker per key, Health, attempt
//     timer, backoff with Retry-After, report before the wait), with one change: when an
//     attempt ended by its own attempt timeout and a next candidate exists, the candidate
//     gets no more attempts.
//  4. Candidate i hands over to candidate i+1, with no backoff wait, when it ends without
//     success and either its breaker or the gate (RunRouteGated) refused the call (nothing
//     was attempted, nothing is reported), or its last attempt failed with a retryable
//     *provider.Error and no further attempt of candidate i will run (attempts used up, the
//     retry wait does not fit the time left, or rule 3); and in both cases ctx has not ended
//     and rule 2 allows the next attempt. In every other case (a non-retryable error, a cancel, ctx ended, too little
//     time, no next candidate) RunRoute returns as Run would.
//  5. Before the first attempt of the next candidate, the last failed attempt of the
//     previous one is reported, with FailedAttempt.Next set to the next index. A breaker or
//     gate refusal of the next candidate, or of any later one, moves on again when a further
//     candidate exists; when the last candidate refuses, RunRoute returns Result.Attempt
//     == 0 with Result.Candidate the last index and the refusal error.
//  6. Once any attempt of any candidate may have reached a provider, the returned error
//     never has NotSent set (sentAware).
//  7. A success (fn returned nil; for a stream, after Attempt.Settle) ends RunRoute at once:
//     there is never a fallback after the first chunk.
//  8. An empty keys is a programming error: RunRoute returns an error and never calls fn.
func (r *Runner) RunRoute(ctx context.Context, keys []Key, fn func(Attempt) error, report RouteReport,
) (Result, error) {
	return r.RunRouteGated(ctx, keys, nil, fn, report)
}

// Gate is called before each attempt, after the breaker admitted it and the time checks
// passed: n is the attempt number it would get and candidate the index into keys. A non-nil
// error refuses the attempt as an open breaker does (RunRoute rule 4): nothing is
// attempted, counted or reported, and the request moves on to the next candidate, or ends
// with that error. The error is returned as is, never through sentAware: it is not a
// provider error. The handlers reserve the attempt's budget here (LGW-59).
//
// The gate may take time, so the runner checks the time again after it. When an admitted
// attempt can no longer start, the runner calls release, which undoes what the gate did,
// and ends the request. release may be nil (nothing to undo), is called at most once, and
// is never called after a refusal or for an attempt that started.
type Gate func(ctx context.Context, n, candidate int) (release func(), err error)

// RunRouteGated is RunRoute with a gate; RunRoute is RunRouteGated with a nil gate, which
// admits every attempt. The rules of RunRoute hold, with a gate refusal in place of a
// breaker refusal.
func (r *Runner) RunRouteGated(ctx context.Context, keys []Key, gate Gate, fn func(Attempt) error,
	report RouteReport,
) (Result, error) {
	if r == nil {
		r = single
	}
	if len(keys) == 0 {
		return Result{}, errNoCandidates
	}
	s := &routeRun{r: r, ctx: ctx, keys: keys, gate: gate, fn: fn, report: report}
	for c := 0; ; c++ {
		res, next, err := s.candidate(c)
		if !next {
			return res, err
		}
	}
}

// routeRun is the state of one RunRoute call.
type routeRun struct {
	r      *Runner
	ctx    context.Context //nolint:containedctx // lives for one RunRoute call
	keys   []Key
	gate   Gate
	fn     func(Attempt) error
	report RouteReport

	// n is the number of attempts made so far, across candidates.
	n int
	// sent reports that an earlier attempt of this request may have reached a provider.
	sent bool
	// last is the last failed attempt that was reported; its Err is returned when the
	// planned attempt cannot start.
	last FailedAttempt
}

// candidate runs the attempts of candidate c. It returns next == true when the request
// moves on to candidate c+1; otherwise RunRoute returns res and err.
func (s *routeRun) candidate(c int) (res Result, next bool, err error) {
	ctx, key := s.ctx, s.keys[c]
	hasNext := c+1 < len(s.keys)
	for k := 1; ; k++ {
		// A request that has already ended makes no call and does not touch the breaker, so
		// it neither counts as a refusal nor takes a half-open probe slot. After the first
		// attempt the previous one was already reported, so nothing is left to record.
		if ctx.Err() != nil {
			return Result{Candidate: c}, false, provider.FromContext(ctx, key.Provider)
		}
		// A nil *Breakers admits every call with a nil ticket, whose Done does nothing. A
		// request that ends while Allow waits for the breaker gets its own error, not a
		// counted refusal.
		ticket, perr := s.r.breakers.allow(ctx, key)
		if perr != nil {
			if hasNext && errors.Is(perr, ErrCircuitOpen) && s.mayStartAttempt() {
				// Nothing was attempted, so nothing is reported.
				return Result{}, true, nil
			}
			return Result{Candidate: c}, false, sentAware(perr, s.sent)
		}
		// Rechecked after Allow, which may take time: a request that ended or ran short of
		// time meanwhile makes no call, and frees a half-open probe slot for the next live
		// request (Neutral).
		if ctx.Err() != nil {
			ticket.Done(Neutral)
			return Result{Candidate: c}, false, provider.FromContext(ctx, key.Provider)
		}
		if s.n > 0 && !s.r.timeLeft(ctx) {
			// The attempt before this one is the last; it was reported, and the handler gets
			// its error with nothing more to record.
			ticket.Done(Neutral)
			return Result{Candidate: s.last.Candidate}, false, sentAware(s.last.Err, s.sent)
		}
		if s.gate != nil {
			release, gerr := s.gate(ctx, s.n+1, c)
			if gerr != nil {
				// Refused like an open breaker: nothing was attempted, so nothing is reported,
				// and the admitted ticket frees its half-open probe slot (Neutral).
				ticket.Done(Neutral)
				if hasNext && s.mayStartAttempt() {
					return Result{}, true, nil
				}
				return Result{Candidate: c}, false, gerr
			}
			if !s.mayStartAttempt() {
				// The time ran out during the gate: the request ends as in the checks above.
				ticket.Done(Neutral)
				if release != nil {
					release()
				}
				if ctx.Err() != nil {
					return Result{Candidate: c}, false, provider.FromContext(ctx, key.Provider)
				}
				return Result{Candidate: s.last.Candidate}, false, sentAware(s.last.Err, s.sent)
			}
		}

		s.n++
		res, timedOut, err := s.attempt(c, ticket)
		if err == nil {
			return res, false, nil
		}
		failed := FailedAttempt{Candidate: c, N: res.Attempt, Latency: res.Latency, Err: err, Next: c}
		wait, ok := s.r.retryWait(ctx, k, err)
		if timedOut && hasNext {
			// Rule 3: no more time on a model that is too slow; the next one starts at once.
			ok = false
		}
		if !ok {
			if !hasNext || !retryable(err) || !s.mayStartAttempt() {
				return res, false, sentAware(err, s.sent)
			}
			failed.Next = c + 1
			s.reportFailed(failed)
			// report may have taken time: a fallback that cannot start does not touch the
			// next breaker. An ended ctx is checked at the top of the next candidate.
			if ctx.Err() == nil && !s.r.timeLeft(ctx) {
				return Result{Candidate: c}, false, sentAware(err, s.sent)
			}
			return Result{}, true, nil
		}
		// The timer runs while report records the attempt: that time counts toward the wait.
		timer := time.NewTimer(wait)
		s.reportFailed(failed)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		// Checked after the select, not only in its ctx case: when ctx ended while report
		// was running and the timer has fired too, select picks either case at random, and
		// a cancelled request must never start another attempt.
		if ctx.Err() != nil {
			timer.Stop()
			return Result{Candidate: c}, false, provider.FromContext(ctx, key.Provider)
		}
		// retryWait counted only the backoff; report may have taken longer. Checked before
		// Allow too, so a retry that cannot start does not touch the breaker; the next
		// iteration checks once more after Allow, right before the attempt.
		if !s.r.timeLeft(ctx) {
			return Result{Candidate: c}, false, sentAware(err, s.sent)
		}
	}
}

// attempt makes attempt s.n on candidate c with the admitted ticket, and reports whether
// its own attempt timeout ended it.
func (s *routeRun) attempt(c int, ticket *Ticket) (res Result, timedOut bool, err error) {
	ctx, key, n := s.ctx, s.keys[c], s.n
	start := time.Now()
	at := s.r.newAttempt(ctx, n, start)
	err = at.call(s.fn, Attempt{N: n, Candidate: c, Ctx: at.ctx, at: at}, ticket)
	end := time.Now()
	// The request state when the attempt completed: a cancel that comes after the
	// provider's answer must not change what the attempt says about the provider.
	reqCtx := ctx
	if ctx.Err() == nil {
		reqCtx = context.WithoutCancel(ctx)
	}
	latency := end.Sub(start)
	// finish always runs: it stops the timer of a successful attempt too.
	timedOut = at.finish(err)
	if timedOut {
		// The attempt's own timeout ended it before the request did; the adapter saw a
		// cancelled context and called it cancelled. A success stays a success: a stream
		// fn settled before the timer fired (Attempt.Settle), and any other result is
		// complete. The request may have ended since; then the timeout still counts for
		// the breaker, and retryWait refuses the retry.
		err = attemptTimeoutError(key.Provider, s.r.policy.AttemptTimeout, err)
	}
	if err != nil {
		at.cancel(err)
		s.sent = s.sent || mayHaveSent(err)
	}
	health := Health(err, reqCtx)
	if timedOut {
		// Health would call it Neutral when the request ended after the timer fired; the
		// timer came first, so the provider was too slow.
		health = Failure
	}
	ticket.Done(health)
	return Result{Attempt: n, Candidate: c, Start: start, Latency: latency, Err: err}, timedOut, err
}

// mayStartAttempt reports whether another attempt of the request may start (rule 2):
// ctx is alive, and the request's first attempt always may; any later one needs
// MinAttemptTime left.
func (s *routeRun) mayStartAttempt() bool {
	return s.ctx.Err() == nil && (s.n == 0 || s.r.timeLeft(s.ctx))
}

// reportFailed remembers f as the last failed attempt and reports it.
func (s *routeRun) reportFailed(f FailedAttempt) {
	s.last = f
	if s.report != nil {
		s.report(f)
	}
}

// retryable reports whether err is a *provider.Error with Retryable set.
func retryable(err error) bool {
	pe, ok := errors.AsType[*provider.Error](err)
	return ok && pe.Retryable
}

// mayHaveSent reports whether a failed attempt may have reached the provider: only a
// *provider.Error with NotSent proves that it did not.
func mayHaveSent(err error) bool {
	pe, ok := errors.AsType[*provider.Error](err)
	return !ok || !pe.NotSent
}

// sentAware returns err as the error of the whole request. When an earlier attempt may have
// reached the provider, a *provider.Error with NotSent comes back as a copy without it: the
// reply then does not tell the caller that repeating the request is free, because the
// earlier attempt may have been billed (gateway.yaml ServiceUnavailable and RateLimited:
// retryable only when no provider attempt was sent). The copy keeps Err, so errors.Is(err,
// ErrCircuitOpen) still holds.
func sentAware(err error, sent bool) error {
	pe, ok := errors.AsType[*provider.Error](err)
	if !sent || !ok || !pe.NotSent {
		return err
	}
	cp := *pe
	cp.NotSent = false
	return &cp
}

// timeLeft reports whether ctx has at least MinAttemptTime left for a new attempt; a ctx
// without a deadline always has.
func (r *Runner) timeLeft(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) >= r.policy.MinAttemptTime
}

// retryWait returns the backoff before attempt n+1 and whether that attempt may start.
func (r *Runner) retryWait(ctx context.Context, n int, err error) (time.Duration, bool) {
	pe, ok := errors.AsType[*provider.Error](err)
	if !ok || !pe.Retryable || ctx.Err() != nil || n >= r.policy.MaxAttempts {
		return 0, false
	}
	wait := max(r.backoff(n), pe.RetryAfter)
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline)-wait < r.policy.MinAttemptTime {
		return 0, false
	}
	return wait, true
}

// backoff is the full-jitter wait after failed attempt n: uniform in [0, ceiling(n)).
func (r *Runner) backoff(n int) time.Duration {
	ceiling := backoffCeiling(r.policy.BaseDelay, r.policy.MaxDelay, n)
	if ceiling <= 0 {
		return 0
	}
	if r.jitter != nil {
		return r.jitter(ceiling)
	}
	return rand.N(ceiling) //nolint:gosec // backoff jitter needs no cryptographic randomness
}

// backoffCeiling is min(maxDelay, base·2^(n-1)), computed without overflow.
func backoffCeiling(base, maxDelay time.Duration, n int) time.Duration {
	if base <= 0 || maxDelay <= 0 {
		return 0
	}
	c := base
	for i := 1; i < n && c < maxDelay; i++ {
		if c > maxDelay/2 {
			return maxDelay
		}
		c *= 2
	}
	return min(c, maxDelay)
}

// attemptTimeoutError is the retryable timeout of an attempt that hit its own timeout. It
// keeps the status, the Retry-After and NotSent of the original error, if it had them, so a
// provider's requested wait still bounds the backoff and an attempt that certainly never
// reached the provider is not taken for a possibly billed one. An error that Run reclassifies
// is timer-caused (timerCaused), so it normally has no status.
func attemptTimeoutError(providerName string, d time.Duration, original error) *provider.Error {
	e := &provider.Error{Class: provider.ClassTimeout, Retryable: true, Provider: providerName}
	if pe, ok := errors.AsType[*provider.Error](original); ok {
		e.Status = pe.Status
		e.RetryAfter = pe.RetryAfter
		e.NotSent = pe.NotSent
	}
	if original != nil {
		e.Err = fmt.Errorf("attempt timeout after %s: %w", d, original)
	} else {
		e.Err = fmt.Errorf("attempt timeout after %s", d)
	}
	return e
}

// attempt is the context of one attempt and its timer.
type attempt struct {
	ctx    context.Context //nolint:containedctx // lives for one attempt
	cancel context.CancelCauseFunc

	mu       sync.Mutex
	timer    *time.Timer
	finished bool
	// timedOut reports that the timer fired and cancelled the context with errAttemptTimeout;
	// finish then decides from the error whether the timer ended the attempt.
	timedOut bool
}

// newAttempt returns the context of attempt n. Not context.WithDeadline: a stream's context
// must outlive the attempt timeout once the first delta came, and a deadline cannot be
// removed. So a timer cancels the context instead; a stream fn stops it with
// Attempt.Settle at its commit point, and finish stops it when fn returns. settle, finish
// and the timer share one mutex, so the timer either fires before the attempt settles
// (settle returns false) or never ends the context.
//
// The cancel func is called when the attempt fails. On success it is not: the context must
// stay alive for the stream, and it ends with ctx, which the caller cancels.
func (r *Runner) newAttempt(ctx context.Context, n int, start time.Time) *attempt {
	actx, cancel := context.WithCancelCause(ctx)
	a := &attempt{ctx: provider.WithAttempt(actx, n), cancel: cancel}
	d := r.policy.AttemptTimeout
	if d <= 0 {
		return a
	}
	if deadline, ok := ctx.Deadline(); ok && !start.Add(d).Before(deadline) {
		// The request deadline comes first and ends the attempt by itself.
		return a
	}
	a.timer = time.AfterFunc(time.Until(start.Add(d)), func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if !a.finished {
			a.timedOut = true
			cancel(errAttemptTimeout)
		}
	})
	return a
}

// call runs fn for this attempt. When fn panics, call stops the timer, cancels the attempt
// context and releases the breaker ticket with Neutral, then panics again with the same
// value: otherwise a panicking half-open probe would keep its slot and the breaker would
// refuse the provider model until the process restarts.
func (a *attempt) call(fn func(Attempt) error, at Attempt, ticket *Ticket) error {
	defer func() {
		if p := recover(); p != nil {
			a.finish(nil)
			a.cancel(errAttemptPanicked)
			ticket.Done(Neutral)
			panic(p)
		}
	}()
	return fn(at)
}

// settle stops the attempt timer and reports whether the attempt is still alive: false when
// the timer had already ended it.
func (a *attempt) settle() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.timedOut {
		return false
	}
	a.finished = true
	if a.timer != nil {
		a.timer.Stop()
	}
	return true
}

// finish stops the attempt timer and reports whether the attempt timeout ended the attempt
// that fn finished with err. Both conditions must hold:
//
//   - The timer's cancel won: the attempt context's cause is errAttemptTimeout. Go keeps the
//     first cause, so a request cancel or deadline that came first stays the request's own
//     end, which says nothing about the provider; a request that ends only after the timer
//     does not hide the timeout.
//   - err is timer-caused (timerCaused): a cancel with no answer from the provider. Once the
//     cause is errAttemptTimeout, only the timer cancelled the attempt context (Run calls
//     the attempt's cancel only after finish), so such an err is the timer's. A reply that
//     arrives as the timer fires (a 400, a 429, a validation error) stays the reply.
func (a *attempt) finish(err error) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.finished = true
	if a.timer != nil {
		a.timer.Stop()
	}
	return a.timedOut && errors.Is(context.Cause(a.ctx), errAttemptTimeout) && timerCaused(err)
}

// timerCaused reports whether err is what an adapter returns when its attempt context was
// cancelled: it carries the timer's own cause, or it is a cancel with no answer from the
// provider. A *provider.Error with a status is the provider's answer, never the timer's.
func timerCaused(err error) bool {
	if err == nil {
		return false
	}
	if pe, ok := errors.AsType[*provider.Error](err); ok {
		if pe.Status != 0 {
			return false
		}
		if pe.Class == provider.ClassCancelled {
			return true
		}
	}
	return errors.Is(err, errAttemptTimeout) || errors.Is(err, context.Canceled)
}
