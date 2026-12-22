package ratelimit_test

import (
	"context"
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

// limit is a limit per minute. Memory gives half of the capacity.
func limit(name string, capacity int) ratelimit.Limit {
	return ratelimit.Limit{Name: name, Capacity: capacity, Per: time.Minute}
}

func check(l ratelimit.Limit, key string) ratelimit.Check { return ratelimit.Check{Limit: l, Key: key} }

var allowed = ratelimit.Decision{OK: true}

func refusedBy(name string, after time.Duration) ratelimit.Decision {
	return ratelimit.Decision{Limit: name, RetryAfter: after}
}

func want(t *testing.T, l ratelimit.Limiter, expected ratelimit.Decision, checks ...ratelimit.Check) {
	t.Helper()
	if got := l.Allow(context.Background(), checks...); got != expected {
		t.Errorf("Allow(%v) = %+v, want %+v", checks, got, expected)
	}
}

func TestCapacityAndRefill(t *testing.T) {
	c := newClock()
	// 10 per minute becomes 5: one token every 12 s.
	l := ratelimit.NewMemory(100, c.Now)
	a := check(limit("m", 10), "a")
	for range 5 {
		want(t, l, allowed, a)
	}
	want(t, l, refusedBy("m", 12*time.Second), a)
	// A refused attempt takes nothing.
	want(t, l, refusedBy("m", 12*time.Second), a)

	c.advance(5 * time.Second)
	want(t, l, refusedBy("m", 7*time.Second), a)
	c.advance(7 * time.Second)
	want(t, l, allowed, a)
	want(t, l, refusedBy("m", 12*time.Second), a)

	// A long pause fills the bucket, never above its capacity.
	c.advance(time.Hour)
	for range 5 {
		want(t, l, allowed, a)
	}
	want(t, l, refusedBy("m", 12*time.Second), a)
}

func TestMemoryHalvesTheCapacity(t *testing.T) {
	cases := []struct{ capacity, want int }{{1, 1}, {2, 1}, {3, 1}, {5, 2}, {10, 5}, {20, 10}}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.capacity), func(t *testing.T) {
			l := ratelimit.NewMemory(100, newClock().Now)
			a := check(limit("m", tc.capacity), "a")
			for range tc.want {
				want(t, l, allowed, a)
			}
			// The smaller bucket refills over the same time.
			want(t, l, refusedBy("m", time.Minute/time.Duration(tc.want)), a)
		})
	}
}

func TestKeysAndLimitNamesAreIndependent(t *testing.T) {
	l := ratelimit.NewMemory(100, newClock().Now)
	one, other := limit("one", 1), limit("other", 1)
	want(t, l, allowed, check(one, "a"))
	want(t, l, refusedBy("one", time.Minute), check(one, "a"))
	want(t, l, allowed, check(one, "b"))
	want(t, l, allowed, check(other, "a"))
}

func TestSeveralLimitsAreAllOrNothing(t *testing.T) {
	// In memory: 1 token per minute, and 3 per hour (one every 20 min).
	short := limit("short", 2)
	long := ratelimit.Limit{Name: "long", Capacity: 6, Per: time.Hour}
	c := newClock()
	l := ratelimit.NewMemory(100, c.Now)
	both := []ratelimit.Check{check(short, "k"), check(long, "k")}

	want(t, l, allowed, both...)
	// short refuses: long keeps its two tokens.
	want(t, l, refusedBy("short", time.Minute), both...)
	want(t, l, refusedBy("short", time.Minute), both...)
	want(t, l, allowed, check(long, "k"))
	want(t, l, allowed, check(long, "k"))
	// Both refuse now: the longer wait and its name, in either order of the checks.
	want(t, l, refusedBy("long", 20*time.Minute), both...)
	want(t, l, refusedBy("long", 20*time.Minute), check(long, "k"), check(short, "k"))

	// long refuses alone: short has lost nothing.
	c.advance(time.Minute)
	want(t, l, refusedBy("long", 19*time.Minute), both...)
	want(t, l, allowed, check(short, "k"))
}

func TestMaxKeys(t *testing.T) {
	m := limit("m", 4) // 2 tokens in memory, one every 30 s
	t.Run("full buckets are removed", func(t *testing.T) {
		c := newClock()
		l := ratelimit.NewMemory(2, c.Now)
		want(t, l, allowed, check(m, "a"))
		want(t, l, allowed, check(m, "b"))
		c.advance(30 * time.Second) // both are full again
		want(t, l, allowed, check(m, "c"))
		want(t, l, allowed, check(m, "d"))
	})
	t.Run("a new key is refused when none can go", func(t *testing.T) {
		c := newClock()
		l := ratelimit.NewMemory(2, c.Now)
		want(t, l, allowed, check(m, "a"))
		want(t, l, allowed, check(m, "a")) // full in 60 s
		want(t, l, allowed, check(m, "b")) // full in 30 s
		want(t, l, refusedBy("m", 30*time.Second), check(m, "c"))
		// A known key is still served, and the limited one stays limited.
		want(t, l, allowed, check(m, "b"))
		want(t, l, refusedBy("m", 30*time.Second), check(m, "a"))

		c.advance(59 * time.Second)
		want(t, l, refusedBy("m", 30*time.Second), check(m, "c"))
		c.advance(time.Second) // a and b are full
		want(t, l, allowed, check(m, "c"))
		want(t, l, allowed, check(m, "d"))
		want(t, l, refusedBy("m", 30*time.Second), check(m, "e"))
	})
	t.Run("only the full buckets go", func(t *testing.T) {
		c := newClock()
		l := ratelimit.NewMemory(2, c.Now)
		want(t, l, allowed, check(m, "limited"))
		want(t, l, allowed, check(m, "limited"))
		want(t, l, allowed, check(m, "idle"))
		c.advance(30 * time.Second)
		want(t, l, allowed, check(m, "new"))
		// "limited" has refilled one token, not two: it was not forgotten.
		want(t, l, allowed, check(m, "limited"))
		want(t, l, refusedBy("m", 30*time.Second), check(m, "limited"))
	})
	t.Run("a full map closes only its limit", func(t *testing.T) {
		l := ratelimit.NewMemory(1, newClock().Now)
		guests, login := limit("guests", 4), limit("login", 4)
		want(t, l, allowed, check(guests, "a"))
		want(t, l, refusedBy("guests", 30*time.Second), check(guests, "b"))
		want(t, l, allowed, check(login, "b"))
		// A refusal for a full map takes nothing from the other limit of the call.
		want(t, l, refusedBy("guests", 30*time.Second), check(login, "b"), check(guests, "b"))
		want(t, l, allowed, check(login, "b"))
	})
}

func TestParallelCallsNeverExceedTheCapacity(t *testing.T) {
	l := ratelimit.NewMemory(8, newClock().Now)
	m, total := limit("m", 40), limit("total", 1000) // 20 and 500 in memory
	var passed [4]atomic.Int32
	var wg sync.WaitGroup
	for i := range 400 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := i % len(passed)
			if l.Allow(context.Background(), check(m, fmt.Sprint(key)), check(total, "all")).OK {
				passed[key].Add(1)
			}
		}()
	}
	wg.Wait()
	for key := range passed {
		if n := passed[key].Load(); n != 20 {
			t.Errorf("key %d: %d allowed, want 20", key, n)
		}
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	cases := []struct {
		after time.Duration
		want  int
	}{
		{0, 1},
		{time.Microsecond, 1},
		{time.Second, 1},
		{time.Second + time.Microsecond, 2},
		{90 * time.Second, 90},
		{48 * time.Minute, 2880},
	}
	for _, tc := range cases {
		t.Run(tc.after.String(), func(t *testing.T) {
			if got := (ratelimit.Decision{RetryAfter: tc.after}).RetryAfterSeconds(); got != tc.want {
				t.Errorf("RetryAfterSeconds() = %d, want %d", got, tc.want)
			}
		})
	}
}
