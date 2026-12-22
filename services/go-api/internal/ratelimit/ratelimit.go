// Package ratelimit limits attempts per key in memory: per replica, and lost on a restart. The
// Redis limiter of spec §9.3 will replace it.
package ratelimit

import (
	"sync"
	"time"
)

// Limiter is a set of token buckets, one per key. It starts no goroutine.
type Limiter struct {
	// interval is the refill time of one token, window that of a whole bucket.
	interval time.Duration
	window   time.Duration
	maxKeys  int
	now      func() time.Time

	mu sync.Mutex
	// fullAt is when the bucket of a key is full again. A key without an entry has a full bucket.
	fullAt map[string]time.Time
	// nextFull is set after a cleanup that found no full bucket: none is full before it.
	nextFull time.Time
}

// New returns a limiter that allows capacity attempts at once for a key, and refills them evenly
// over per. It keeps at most maxKeys keys. now is the clock (time.Now in production).
func New(capacity int, per time.Duration, maxKeys int, now func() time.Time) *Limiter {
	interval := per / time.Duration(capacity)
	return &Limiter{
		interval: interval,
		window:   interval * time.Duration(capacity),
		maxKeys:  maxKeys,
		now:      now,
		fullAt:   make(map[string]time.Time),
	}
}

// Allow takes one token of the key. Without one, retryAfter is the time until the next token.
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	fullAt, known := l.fullAt[key]
	if !known && !l.makeRoom(now) {
		// Fail closed: forgetting a key that is still limited would lift its limit.
		return false, l.interval
	}
	if fullAt.Before(now) {
		fullAt = now
	}
	// One token less means that the bucket is full one interval later.
	fullAt = fullAt.Add(l.interval)
	if wait := fullAt.Sub(now) - l.window; wait > 0 {
		return false, wait
	}
	l.fullAt[key] = fullAt
	return true, 0
}

// makeRoom reports whether a new key fits, and removes the full buckets when there is no room.
func (l *Limiter) makeRoom(now time.Time) bool {
	if len(l.fullAt) < l.maxKeys {
		return true
	}
	if now.Before(l.nextFull) {
		// Known without another walk over every key, which a flood of new keys would repeat.
		return false
	}
	var next time.Time
	for key, fullAt := range l.fullAt {
		if !fullAt.After(now) {
			delete(l.fullAt, key)
		} else if next.IsZero() || fullAt.Before(next) {
			next = fullAt
		}
	}
	if len(l.fullAt) < l.maxKeys {
		return true
	}
	l.nextFull = next
	return false
}
