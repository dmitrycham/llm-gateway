// Package ratelimit limits requests per key with token buckets (spec §9.2, §9.3): in Redis, shared by
// the replicas, and in memory while Redis does not answer (Fallback).
//
// The keys are IPs, emails and session IDs. Nothing here logs one or puts one into an error, and
// Redis gets only their hashes.
package ratelimit

import (
	"context"
	"math"
	"sync"
	"time"
)

// Limit is a token bucket: Capacity requests at once for a key, refilled evenly over Per.
type Limit struct {
	// Name is a constant such as "session_minute". It is part of the Redis key and of log lines.
	Name string
	// Capacity is at least 1.
	Capacity int
	Per      time.Duration
}

// interval is the refill time of one token.
func (l Limit) interval() time.Duration {
	return l.Per / time.Duration(l.Capacity)
}

// Check is one limit of a step, with the key that it counts by.
type Check struct {
	Limit Limit
	Key   string
}

// Decision is the answer for the checks of one step.
type Decision struct {
	OK bool
	// Limit is the name of the limit that refuses, the one with the longest wait. Empty with OK.
	Limit string
	// RetryAfter is the wait of that limit.
	RetryAfter time.Duration
}

// RetryAfterSeconds is the Retry-After header: rounded up, at least 1.
func (d Decision) RetryAfterSeconds() int {
	return max(int(math.Ceil(d.RetryAfter.Seconds())), 1)
}

// Limiter is what the handlers use; *Fallback in production. Allow takes one token of every check, or
// none when one of them refuses. It has no error: a limiter without Redis still decides.
type Limiter interface {
	Allow(ctx context.Context, checks ...Check) Decision
}

// Memory is the local limiter of one replica: lost on a restart. It gives only half of each capacity,
// because every replica counts for itself (spec §9.3). It starts no goroutine.
type Memory struct {
	maxKeys int
	now     func() time.Time

	mu sync.Mutex
	// buckets has one entry per limit name, so a flood of keys for one limit does not close another.
	buckets map[string]*buckets
}

// buckets are the buckets of one limit.
type buckets struct {
	// fullAt is when the bucket of a key is full again. A key without an entry has a full bucket.
	fullAt map[string]time.Time
	// nextFull is set after a cleanup that found no full bucket: none is full before it.
	nextFull time.Time
}

// NewMemory returns a limiter that keeps at most maxKeys keys for each limit name. now is the clock
// (time.Now in production).
func NewMemory(maxKeys int, now func() time.Time) *Memory {
	return &Memory{maxKeys: maxKeys, now: now, buckets: make(map[string]*buckets)}
}

// halved is the limit with half of its capacity, rounded down, over the same time.
func halved(l Limit) Limit {
	l.Capacity = max(l.Capacity/2, 1)
	return l
}

// Allow implements Limiter. It never waits, so it needs no context.
func (m *Memory) Allow(_ context.Context, checks ...Check) Decision {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	refused := Decision{}
	fullAt := make([]time.Time, len(checks))
	for i, check := range checks {
		var wait time.Duration
		fullAt[i], wait = m.take(halved(check.Limit), check.Key, now)
		if wait > refused.RetryAfter {
			refused = Decision{Limit: check.Limit.Name, RetryAfter: wait}
		}
	}
	if refused.RetryAfter > 0 {
		return refused
	}
	for i, check := range checks {
		m.buckets[check.Limit.Name].fullAt[check.Key] = fullAt[i]
	}
	return Decision{OK: true}
}

// take returns when the bucket is full again after one more token, and stores nothing. Without a
// token, wait is the time until the next one.
func (m *Memory) take(limit Limit, key string, now time.Time) (fullAt time.Time, wait time.Duration) {
	b := m.buckets[limit.Name]
	if b == nil {
		b = &buckets{fullAt: make(map[string]time.Time)}
		m.buckets[limit.Name] = b
	}
	interval := limit.interval()
	fullAt, known := b.fullAt[key]
	if !known && !b.makeRoom(m.maxKeys, now) {
		// Fail closed: forgetting a key that is still limited would lift its limit.
		return time.Time{}, interval
	}
	if fullAt.Before(now) {
		fullAt = now
	}
	// One token less means that the bucket is full one interval later.
	fullAt = fullAt.Add(interval)
	return fullAt, fullAt.Sub(now) - interval*time.Duration(limit.Capacity)
}

// makeRoom reports whether a new key fits, and removes the full buckets when there is no room.
func (b *buckets) makeRoom(maxKeys int, now time.Time) bool {
	if len(b.fullAt) < maxKeys {
		return true
	}
	if now.Before(b.nextFull) {
		// Known without another walk over every key, which a flood of new keys would repeat.
		return false
	}
	var next time.Time
	for key, fullAt := range b.fullAt {
		if !fullAt.After(now) {
			delete(b.fullAt, key)
		} else if next.IsZero() || fullAt.Before(next) {
			next = fullAt
		}
	}
	if len(b.fullAt) < maxKeys {
		return true
	}
	b.nextFull = next
	return false
}
