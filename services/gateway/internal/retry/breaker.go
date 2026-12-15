package retry

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// State is the state of one breaker; the values are those of the metric
// gateway_circuit_breaker_state.
type State int

// Breaker states.
const (
	Closed   State = 0
	HalfOpen State = 1
	Open     State = 2
)

// String is the state name used in logs.
func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case HalfOpen:
		return "half_open"
	case Open:
		return "open"
	default:
		return "unknown"
	}
}

// Outcome is what one attempt tells the breaker about the provider.
type Outcome int

// Outcomes.
const (
	// Success: the provider answered, even with a client error.
	Success Outcome = iota
	// Failure: the provider failed or did not answer in time.
	Failure
	// Neutral: the request's own budget or client ended the call; it says nothing about
	// the provider.
	Neutral
)

// ErrCircuitOpen is the cause of a call the breaker refused.
var ErrCircuitOpen = errors.New("circuit breaker open")

// Observer receives breaker state changes and refusals (*metrics.Metrics).
type Observer interface {
	SetBreakerState(provider, model string, s State)
	CountBreakerRejection(provider, model string)
}

// Breakers holds one breaker per Key, created on first use. It is safe for concurrent use.
type Breakers struct {
	failures int
	openFor  time.Duration
	obs      Observer
	logger   *slog.Logger

	mu sync.Mutex
	m  map[Key]*breaker
}

type breaker struct {
	mu       sync.Mutex
	state    State
	fails    int
	openedAt time.Time
	probeOut bool
	// gen changes with every state change, so a ticket from an earlier state is ignored.
	gen uint64
}

// NewBreakers returns the breakers: each opens after failures consecutive failures and
// lets a probe through after openFor. failures == 0 disables them and returns nil, which
// Runner accepts. obs and logger may be nil.
func NewBreakers(failures int, openFor time.Duration, obs Observer, logger *slog.Logger) *Breakers {
	if failures <= 0 {
		return nil
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Breakers{failures: failures, openFor: openFor, obs: obs, logger: logger, m: make(map[Key]*breaker)}
}

// Ticket is one admitted call; Done reports its outcome.
type Ticket struct {
	bs    *Breakers
	key   Key
	b     *breaker
	gen   uint64
	probe bool
	done  bool
}

func (bs *Breakers) get(k Key) *breaker {
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b, ok := bs.m[k]
	if !ok {
		b = &breaker{}
		bs.m[k] = b
		if bs.obs != nil {
			bs.obs.SetBreakerState(k.Provider, k.Model, Closed)
		}
	}
	return b
}

// Allow admits a call to k, or refuses it with a retryable provider_unavailable error
// that wraps ErrCircuitOpen and carries the time until a probe may run as RetryAfter.
// A nil *Breakers admits every call.
func (bs *Breakers) Allow(k Key) (*Ticket, *provider.Error) {
	return bs.allow(context.Background(), k)
}

// allow is Allow for a request with context ctx. A request that ended while it waited for
// the breaker's lock is not refused and not counted: it gets the timeout or cancelled error
// of ctx. An admitted call is returned even when ctx has ended; Run checks ctx after
// admission and releases the ticket.
func (bs *Breakers) allow(ctx context.Context, k Key) (*Ticket, *provider.Error) {
	if bs == nil {
		return nil, nil
	}
	b := bs.get(k)
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case Closed:
		return &Ticket{bs: bs, key: k, b: b, gen: b.gen}, nil
	case Open:
		if wait := time.Until(b.openedAt.Add(bs.openFor)); wait > 0 {
			if e := provider.FromContext(ctx, k.Provider); e != nil {
				return nil, e
			}
			return nil, bs.refuse(k, wait)
		}
		bs.setState(k, b, HalfOpen)
		b.probeOut = true
		return &Ticket{bs: bs, key: k, b: b, gen: b.gen, probe: true}, nil
	default: // HalfOpen
		if b.probeOut {
			if e := provider.FromContext(ctx, k.Provider); e != nil {
				return nil, e
			}
			return nil, bs.refuse(k, time.Second)
		}
		b.probeOut = true
		return &Ticket{bs: bs, key: k, b: b, gen: b.gen, probe: true}, nil
	}
}

// refuse counts a refusal and returns its error. RetryAfter is wait rounded up to whole
// seconds, at least 1 s.
func (bs *Breakers) refuse(k Key, wait time.Duration) *provider.Error {
	if bs.obs != nil {
		bs.obs.CountBreakerRejection(k.Provider, k.Model)
	}
	return &provider.Error{
		Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true,
		RetryAfter: ceilSeconds(wait), Provider: k.Provider, Err: ErrCircuitOpen,
	}
}

// maxWholeSecondCount is the largest number of whole seconds a time.Duration holds. It is
// a count of seconds stored in a time.Duration, not a duration: multiply it by time.Second
// to get one.
const maxWholeSecondCount = time.Duration(math.MaxInt64) / time.Second

// ceilSeconds rounds d up to whole seconds, at least 1 s, without overflow: when the
// rounded-up value does not fit in a time.Duration, it returns the largest whole number of
// seconds that does.
func ceilSeconds(d time.Duration) time.Duration {
	secondCount := d / time.Second
	if d%time.Second > 0 {
		secondCount++
	}
	return min(max(secondCount, 1), maxWholeSecondCount) * time.Second
}

// setState changes the state of b, which the caller holds locked, and reports it.
func (bs *Breakers) setState(k Key, b *breaker, to State) {
	from := b.state
	b.state = to
	b.gen++
	if bs.obs != nil {
		bs.obs.SetBreakerState(k.Provider, k.Model, to)
	}
	bs.logger.Warn("circuit breaker state", "provider", k.Provider, "model", k.Model,
		"from", from.String(), "to", to.String())
}

// Done reports the outcome of the admitted call. Only the first call counts; a nil ticket
// does nothing. An outcome from before the last state change is ignored, except that of the
// half-open probe, which decides the next state.
func (t *Ticket) Done(o Outcome) {
	if t == nil {
		return
	}
	b := t.b
	b.mu.Lock()
	defer b.mu.Unlock()
	// Checked and set under the lock, so two concurrent reports still count once.
	if t.done {
		return
	}
	t.done = true
	if t.gen != b.gen {
		return
	}
	if t.probe {
		// b.state is HalfOpen: the gen check proves no change since the probe was admitted.
		switch o {
		case Success:
			b.fails = 0
			b.probeOut = false
			t.bs.setState(t.key, b, Closed)
		case Failure:
			b.probeOut = false
			b.openedAt = time.Now()
			t.bs.setState(t.key, b, Open)
		case Neutral:
			// The next caller becomes the probe.
			b.probeOut = false
		}
		return
	}
	if b.state != Closed {
		return
	}
	switch o {
	case Success:
		b.fails = 0
	case Failure:
		b.fails++
		if b.fails >= t.bs.failures {
			b.fails = 0
			b.openedAt = time.Now()
			t.bs.setState(t.key, b, Open)
		}
	case Neutral:
	}
}

// Health is what an attempt's error says about the provider. ctx is the request context
// passed to Run, not the attempt context; Run passes it as it was when the attempt
// completed, so a cancel after the provider's answer does not hide a failure.
//
// A stream fault after the first text delta is not seen by Run, so it does not count: the
// half-open probe of a stream ends at its first delta.
//
//nolint:revive // err is the subject; ctx only tells whether the request's own budget ended the call
func Health(err error, ctx context.Context) Outcome {
	if err == nil {
		return Success
	}
	if ctx.Err() != nil {
		return Neutral
	}
	pe, ok := errors.AsType[*provider.Error](err)
	if !ok {
		return Failure
	}
	switch {
	case pe.Class == provider.ClassCancelled:
		return Neutral
	case pe.Class == provider.ClassTimeout:
		// Includes the attempt timeout, whatever status the original error had.
		return Failure
	case pe.Status >= http.StatusBadRequest && pe.Status < http.StatusInternalServerError:
		// The provider answered, if only to refuse the request (429 included).
		return Success
	default:
		return Failure
	}
}
