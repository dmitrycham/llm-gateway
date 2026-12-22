package ratelimit_test

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func newClock() *clock { return &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func allow(t *testing.T, l *ratelimit.Limiter, key string, want bool, wantAfter time.Duration) {
	t.Helper()
	ok, after := l.Allow(key)
	if ok != want || after != wantAfter {
		t.Errorf("Allow(%q) = %v, %s; want %v, %s", key, ok, after, want, wantAfter)
	}
}

func TestCapacityAndRefill(t *testing.T) {
	c := newClock()
	// 5 per minute: one token every 12 s.
	l := ratelimit.New(5, time.Minute, 100, c.Now)
	for range 5 {
		allow(t, l, "a", true, 0)
	}
	allow(t, l, "a", false, 12*time.Second)
	// A refused attempt takes nothing.
	allow(t, l, "a", false, 12*time.Second)

	c.advance(5 * time.Second)
	allow(t, l, "a", false, 7*time.Second)
	c.advance(7 * time.Second)
	allow(t, l, "a", true, 0)
	allow(t, l, "a", false, 12*time.Second)

	// A long pause fills the bucket, never above its capacity.
	c.advance(time.Hour)
	for range 5 {
		allow(t, l, "a", true, 0)
	}
	allow(t, l, "a", false, 12*time.Second)
}

func TestKeysAreIndependent(t *testing.T) {
	c := newClock()
	l := ratelimit.New(1, time.Minute, 100, c.Now)
	allow(t, l, "a", true, 0)
	allow(t, l, "a", false, time.Minute)
	allow(t, l, "b", true, 0)
}

func TestMaxKeys(t *testing.T) {
	t.Run("full buckets are removed", func(t *testing.T) {
		c := newClock()
		l := ratelimit.New(2, time.Minute, 2, c.Now)
		allow(t, l, "a", true, 0)
		allow(t, l, "b", true, 0)
		c.advance(30 * time.Second) // both are full again
		allow(t, l, "c", true, 0)
		allow(t, l, "d", true, 0)
	})
	t.Run("a new key is refused when none can go", func(t *testing.T) {
		c := newClock()
		l := ratelimit.New(2, time.Minute, 2, c.Now)
		allow(t, l, "a", true, 0)
		allow(t, l, "a", true, 0) // full in 60 s
		allow(t, l, "b", true, 0) // full in 30 s
		allow(t, l, "c", false, 30*time.Second)
		// A known key is still served, and the limited one stays limited.
		allow(t, l, "b", true, 0)
		allow(t, l, "a", false, 30*time.Second)

		c.advance(59 * time.Second)
		allow(t, l, "c", false, 30*time.Second)
		c.advance(time.Second) // a and b are full
		allow(t, l, "c", true, 0)
		allow(t, l, "d", true, 0)
		allow(t, l, "e", false, 30*time.Second)
	})
	t.Run("only the full buckets go", func(t *testing.T) {
		c := newClock()
		l := ratelimit.New(2, time.Minute, 2, c.Now)
		allow(t, l, "limited", true, 0)
		allow(t, l, "limited", true, 0)
		allow(t, l, "idle", true, 0)
		c.advance(30 * time.Second)
		allow(t, l, "new", true, 0)
		// "limited" has refilled one token, not two: it was not forgotten.
		allow(t, l, "limited", true, 0)
		allow(t, l, "limited", false, 30*time.Second)
	})
}

func TestParallelCallsNeverExceedTheCapacity(t *testing.T) {
	c := newClock()
	l := ratelimit.New(20, time.Minute, 8, c.Now)
	var allowed [4]atomic.Int32
	var wg sync.WaitGroup
	for i := range 400 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := i % len(allowed)
			if ok, _ := l.Allow(fmt.Sprint(key)); ok {
				allowed[key].Add(1)
			}
		}()
	}
	wg.Wait()
	for key := range allowed {
		if n := allowed[key].Load(); n != 20 {
			t.Errorf("key %d: %d allowed, want 20", key, n)
		}
	}
}
