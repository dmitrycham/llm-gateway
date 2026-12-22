package ratelimit_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
)

func hashedKey(name, key string) string {
	sum := sha256.Sum256([]byte(key))
	return "go-api:limit:" + name + ":" + hex.EncodeToString(sum[:])[:32]
}

func newFakeLimiter(t *testing.T, f *fakeRedis) *ratelimit.Redis {
	t.Helper()
	l := ratelimit.NewRedis("redis:6379", f.dial)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// The keys and arguments of the script: hashed keys, and for each the refill time of one token and
// of the whole bucket in µs. The capacity is not halved.
func TestRedisScriptArguments(t *testing.T) {
	f := newFakeRedis(t)
	l := newFakeLimiter(t, f)
	decision, err := l.Allow(t.Context(),
		check(limit("short", 5), "192.0.2.1 site"),
		check(ratelimit.Limit{Name: "day", Capacity: 30, Per: 24 * time.Hour}, "person@example.org"))
	if err != nil || decision != allowed {
		t.Fatalf("Allow() = %+v, %v", decision, err)
	}
	commands := f.commands()
	if len(commands) != 1 {
		t.Fatalf("%d script calls, want 1 for both limits", len(commands))
	}
	want := []string{
		"2", hashedKey("short", "192.0.2.1 site"), hashedKey("day", "person@example.org"),
		"12000000", "60000000", "2880000000", "86400000000",
	}
	if got := commands[0][2:]; !slices.Equal(got, want) {
		t.Errorf("arguments = %v, want %v", got, want)
	}
}

func TestRedisReplies(t *testing.T) {
	checks := []ratelimit.Check{check(limit("first", 5), "k"), check(limit("second", 5), "k")}
	cases := []struct {
		name, reply string
		want        ratelimit.Decision
		fails       bool
	}{
		{name: "allowed", reply: "*2\r\n:0\r\n:0\r\n", want: allowed},
		{name: "first refuses", reply: "*2\r\n:1500000\r\n:1\r\n", want: refusedBy("first", 1500*time.Millisecond)},
		{name: "second refuses", reply: "*2\r\n:7\r\n:2\r\n", want: refusedBy("second", 7*time.Microsecond)},
		{name: "one number", reply: "*1\r\n:0\r\n", fails: true},
		{name: "position 0", reply: "*2\r\n:5\r\n:0\r\n", fails: true},
		{name: "position out of range", reply: "*2\r\n:5\r\n:3\r\n", fails: true},
		{name: "not numbers", reply: "+OK\r\n", fails: true},
		{name: "error", reply: "-ERR broken\r\n", fails: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRedis(t)
			f.reply = tc.reply
			got, err := newFakeLimiter(t, f).Allow(t.Context(), checks...)
			if (err != nil) != tc.fails || got != tc.want {
				t.Errorf("Allow() = %+v, %v; want %+v, error %t", got, err, tc.want, tc.fails)
			}
			// A repeated call could take a second token.
			if n := len(f.commands()); n != 1 {
				t.Errorf("%d script calls, want 1", n)
			}
		})
	}
}

func TestRedisSendsTheScriptAgainAfterAFlush(t *testing.T) {
	f := newFakeRedis(t)
	f.noScript = true
	decision, err := newFakeLimiter(t, f).Allow(t.Context(), check(limit("m", 5), "k"))
	if err != nil || decision != allowed {
		t.Fatalf("Allow() = %+v, %v", decision, err)
	}
	commands := f.commands()
	if len(commands) != 2 || !strings.EqualFold(commands[0][0], "evalsha") || !strings.EqualFold(commands[1][0], "eval") {
		t.Errorf("%d script calls, want EVALSHA and then EVAL", len(commands))
	}
}

// An error text can hold the address of Redis, but no key.
func TestRedisErrorsHoldNoKey(t *testing.T) {
	const secret = "192.0.2.77 person@example.org"
	cases := []struct {
		name string
		mode int
	}{{"refused", redisRefuses}, {"error", redisErrors}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRedis(t)
			f.set(tc.mode)
			_, err := newFakeLimiter(t, f).Allow(t.Context(), check(limit("m", 5), secret))
			if err == nil {
				t.Fatal("Allow() error = nil")
			}
			hashed := hashedKey("m", secret)
			for _, leak := range []string{"192.0.2.77", "person@", hashed[strings.LastIndex(hashed, ":")+1:]} {
				if strings.Contains(err.Error(), leak) {
					t.Errorf("error %q holds %q", err, leak)
				}
			}
		})
	}
}

// The tests below need a Redis (scripts/test-db.sh) and skip without GO_API_TEST_REDIS_ADDR.

func testRedisAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("GO_API_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("GO_API_TEST_REDIS_ADDR is not set")
	}
	return addr
}

func realLimiter(t *testing.T, addr string) *ratelimit.Redis {
	t.Helper()
	l := ratelimit.NewRedis(addr, nil)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func rawClient(t *testing.T, addr string) *redis.Client {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func take(t *testing.T, l *ratelimit.Redis, checks ...ratelimit.Check) ratelimit.Decision {
	t.Helper()
	decision, err := l.Allow(t.Context(), checks...)
	if err != nil {
		t.Fatal(err)
	}
	return decision
}

// wantRefused allows for the time that has passed since the bucket was emptied.
func wantRefused(t *testing.T, got ratelimit.Decision, name string, atMost time.Duration) {
	t.Helper()
	if got.OK || got.Limit != name || got.RetryAfter > atMost || got.RetryAfter < atMost-10*time.Second {
		t.Errorf("got %+v, want refused by %s with a wait of about %s", got, name, atMost)
	}
}

func TestRealRedisSeveralLimitsAreAllOrNothing(t *testing.T) {
	l := realLimiter(t, testRedisAddr(t))
	id := uuid.NewString()
	short := check(limit("test_short", 1), id)
	long := check(ratelimit.Limit{Name: "test_long", Capacity: 3, Per: time.Hour}, id)

	if got := take(t, l, short, long); got != allowed {
		t.Fatalf("first call: %+v", got)
	}
	wantRefused(t, take(t, l, short, long), "test_short", time.Minute)
	wantRefused(t, take(t, l, short, long), "test_short", time.Minute)
	for range 2 { // long has lost nothing to the refused calls
		if got := take(t, l, long); got != allowed {
			t.Fatalf("long: %+v", got)
		}
	}
	wantRefused(t, take(t, l, short, long), "test_long", 20*time.Minute)
	wantRefused(t, take(t, l, long, short), "test_long", 20*time.Minute)
}

func TestRealRedisKeysAndTTL(t *testing.T) {
	addr := testRedisAddr(t)
	l, raw := realLimiter(t, addr), rawClient(t, addr)
	secret := "192.0.2.1 " + uuid.NewString() + " person@example.org"
	window := ratelimit.Limit{Name: "test_ttl", Capacity: 3, Per: time.Hour}
	for range 3 {
		take(t, l, check(window, secret))
	}
	key := hashedKey("test_ttl", secret)
	value, err := raw.Get(t.Context(), key).Result()
	if err != nil {
		t.Fatalf("no key %s: %v", key, err)
	}
	// µs since 1970 with all its digits, not 1.7e+15.
	if len(value) != 16 || strings.Trim(value, "0123456789") != "" {
		t.Errorf("value = %q, want 16 digits", value)
	}
	ttl, err := raw.PTTL(t.Context(), key).Result()
	if err != nil || ttl <= 59*time.Minute || ttl > time.Hour {
		t.Errorf("PTTL = %s, %v; want about the window of 1h", ttl, err)
	}
	keys, err := raw.Keys(t.Context(), "go-api:limit:*").Result()
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		if strings.Contains(k, "192.0.2.1") || strings.Contains(k, "person@") {
			t.Errorf("a key holds an input: %s", k)
		}
	}
}

func TestRealRedisRefill(t *testing.T) {
	l := realLimiter(t, testRedisAddr(t))
	c := check(ratelimit.Limit{Name: "test_refill", Capacity: 1, Per: 300 * time.Millisecond}, uuid.NewString())
	start := time.Now()
	take(t, l, c)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(5 * time.Second)
	for !take(t, l, c).OK {
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatal("the bucket was never refilled")
		}
	}
	if took := time.Since(start); took < 250*time.Millisecond {
		t.Errorf("refilled after %s, want about 300ms", took)
	}
}

func TestRealRedisIsSharedByTwoClients(t *testing.T) {
	addr := testRedisAddr(t)
	limiters := []*ratelimit.Redis{realLimiter(t, addr), realLimiter(t, addr)}
	c := check(ratelimit.Limit{Name: "test_parallel", Capacity: 10, Per: time.Hour}, uuid.NewString())
	var passed atomic.Int32
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			decision, err := limiters[i%2].Allow(context.Background(), c)
			if err != nil {
				t.Error(err)
			} else if decision.OK {
				passed.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := passed.Load(); n != 10 {
		t.Errorf("%d calls allowed, want 10", n)
	}
}

func TestRealRedisWorksAfterScriptFlush(t *testing.T) {
	addr := testRedisAddr(t)
	l, raw := realLimiter(t, addr), rawClient(t, addr)
	c := check(limit("test_flush", 2), uuid.NewString())
	take(t, l, c)
	if err := raw.ScriptFlush(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
	if got := take(t, l, c); got != allowed {
		t.Errorf("after SCRIPT FLUSH: %+v", got)
	}
	wantRefused(t, take(t, l, c), "test_flush", 30*time.Second)
}
