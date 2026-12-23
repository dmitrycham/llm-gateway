package ratelimit

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// retryInterval is how long the local limiter decides after a failed call of Redis, before one
// request tries Redis again.
const retryInterval = 5 * time.Second

// shared is the limiter that can fail; *Redis in production.
type shared interface {
	Allow(ctx context.Context, checks ...Check) (Decision, error)
}

// Fallback asks the shared limiter, and the local one while the shared one does not answer (spec
// §9.3). One call of Allow never waits longer than redisTimeout for Redis, and a login makes two.
type Fallback struct {
	shared   shared
	local    Limiter
	logger   *slog.Logger
	onChange func(degraded bool)

	mu       sync.Mutex
	degraded bool
	// retryAt is when the next request may try the shared limiter. Only used while degraded.
	retryAt time.Time
}

// NewFallback returns the limiter of the handlers. onChange is called when the local limiter takes
// over (true) and when the shared one is back (false), not for every request.
func NewFallback(shared shared, local Limiter, logger *slog.Logger, onChange func(degraded bool)) *Fallback {
	return &Fallback{shared: shared, local: local, logger: logger, onChange: onChange}
}

// Allow implements Limiter.
func (f *Fallback) Allow(ctx context.Context, checks ...Check) Decision {
	try, probe := f.start()
	if !try {
		return f.local.Allow(ctx, checks...)
	}
	// Not canceled when the client leaves: a closed tab must not look like a broken Redis.
	sharedCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisTimeout)
	defer cancel()
	decision, err := f.shared.Allow(sharedCtx, checks...)
	if err != nil {
		f.failed(ctx, probe, err)
		return f.local.Allow(ctx, checks...)
	}
	if probe {
		f.recovered(ctx)
	}
	return decision
}

// start reports whether this request asks the shared limiter. probe is true for the one request that
// tries it again while degraded.
func (f *Fallback) start() (try, probe bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.degraded {
		return true, false
	}
	now := time.Now()
	if now.Before(f.retryAt) {
		return false, false
	}
	// The others stay local during the probe, which ends long before this time.
	f.retryAt = now.Add(retryInterval)
	return true, true
}

// failed switches to the local limiter. Several requests can fail together: only the first one
// changes the state.
func (f *Fallback) failed(ctx context.Context, probe bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.degraded && !probe {
		return
	}
	f.retryAt = time.Now().Add(retryInterval)
	if f.degraded {
		return
	}
	f.degraded = true
	f.logger.WarnContext(ctx, "rate_limiter_degraded", "error", err)
	f.onChange(true)
}

// recovered switches back to the shared limiter. Only the probe calls it: a call that started before
// the failure and ends after it proves nothing.
func (f *Fallback) recovered(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.degraded = false
	f.logger.InfoContext(ctx, "rate_limiter_recovered")
	f.onChange(false)
}
