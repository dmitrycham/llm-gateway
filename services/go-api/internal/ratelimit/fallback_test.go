package ratelimit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
)

// stubShared is the shared limiter: it refuses with its own name, so a test sees who decided.
type stubShared struct {
	mu    sync.Mutex
	err   error
	calls int
	// block, when set, holds a call until it is closed. The error is the one of before the wait.
	block chan struct{}
	// ctxErr is ctx.Err() of the last call.
	ctxErr error
}

var fromShared = refusedBy("from_shared", time.Second)

func (s *stubShared) Allow(ctx context.Context, _ ...ratelimit.Check) (ratelimit.Decision, error) {
	s.mu.Lock()
	s.calls++
	s.ctxErr = ctx.Err()
	err, block := s.err, s.block
	s.mu.Unlock()
	if block != nil {
		<-block
	}
	if err != nil {
		return ratelimit.Decision{}, err
	}
	return fromShared, nil
}

func (s *stubShared) set(err error, block chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err, s.block = err, block
}

func (s *stubShared) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type observer struct {
	mu    sync.Mutex
	logs  bytes.Buffer
	hooks []bool
}

func (o *observer) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.logs.Write(p) //nolint:wrapcheck // bytes.Buffer.Write never fails
}

func (o *observer) onChange(degraded bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.hooks = append(o.hooks, degraded)
}

// wantChanges checks the hook calls and the log lines: one of each per change.
func (o *observer) wantChanges(t *testing.T, hooks ...bool) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if !slices.Equal(o.hooks, hooks) {
		t.Errorf("hook calls = %v, want %v", o.hooks, hooks)
	}
	var lines, want []string
	for line := range bytes.Lines(o.logs.Bytes()) {
		var entry struct{ Level, Msg, Error string }
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if entry.Msg == "rate_limiter_degraded" && entry.Error == "" {
			t.Error("the degraded line has no error")
		}
		lines = append(lines, entry.Level+" "+entry.Msg)
	}
	for _, degraded := range hooks {
		if degraded {
			want = append(want, "WARN rate_limiter_degraded")
		} else {
			want = append(want, "INFO rate_limiter_recovered")
		}
	}
	if !slices.Equal(lines, want) {
		t.Errorf("log lines = %v, want %v", lines, want)
	}
}

func newFallback(s *stubShared, o *observer) *ratelimit.Fallback {
	return ratelimit.NewFallback(s, ratelimit.NewMemory(100, time.Now),
		slog.New(slog.NewJSONHandler(o, nil)), o.onChange)
}

// parallel makes n calls at once and waits until each has returned or is blocked.
func parallel(t *testing.T, f *ratelimit.Fallback, n int) {
	t.Helper()
	for range n {
		go f.Allow(t.Context(), check(limit("parallel", 1000), "k"))
	}
	synctest.Wait()
}

// pass moves the fake clock of synctest.
func pass(d time.Duration) { <-time.After(d) }

func TestFallbackUsesTheSharedLimiter(t *testing.T) {
	s, o := &stubShared{}, &observer{}
	f := newFallback(s, o)
	want(t, f, fromShared, check(limit("m", 5), "k"))
	want(t, f, fromShared, check(limit("m", 5), "k"))
	o.wantChanges(t)
}

func TestFallbackSwitchAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, o := &stubShared{err: errors.New("down")}, &observer{}
		f := newFallback(s, o)
		m := check(limit("m", 4), "k") // 2 in memory

		// The failed call is already decided locally, and the next ones do not ask Redis.
		want(t, f, allowed, m)
		want(t, f, allowed, m)
		want(t, f, refusedBy("m", 30*time.Second), m)
		pass(5*time.Second - time.Millisecond)
		want(t, f, refusedBy("m", 25*time.Second+time.Millisecond), m)
		if n := s.count(); n != 1 {
			t.Fatalf("%d shared calls in the 5 s, want 1", n)
		}
		o.wantChanges(t, true)

		// A probe that fails: one call of many, then 5 s of silence again.
		pass(time.Millisecond)
		block := make(chan struct{})
		s.set(errors.New("still down"), block)
		parallel(t, f, 20)
		if n := s.count(); n != 2 {
			t.Fatalf("%d shared calls, want one probe", n-1)
		}
		close(block)
		synctest.Wait()
		s.set(nil, nil)
		pass(5*time.Second - time.Millisecond)
		f.Allow(t.Context(), m)
		if n := s.count(); n != 2 {
			t.Fatalf("Redis was asked %d times within 5 s of a failed probe", n-2)
		}
		o.wantChanges(t, true)

		// A probe that works: the others stay local until it returns.
		pass(time.Millisecond)
		block = make(chan struct{})
		s.set(nil, block)
		parallel(t, f, 20)
		if n := s.count(); n != 3 {
			t.Fatalf("%d shared calls, want one probe", n-2)
		}
		close(block)
		synctest.Wait()
		s.set(nil, nil)
		want(t, f, fromShared, m)
		want(t, f, fromShared, m)
		o.wantChanges(t, true, false)

		// It switches again after a later failure.
		s.set(errors.New("down again"), nil)
		f.Allow(t.Context(), m)
		o.wantChanges(t, true, false, true)
	})
}

func TestFallbackParallelFailuresAreOneChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		s, o := &stubShared{err: errors.New("down"), block: block}, &observer{}
		f := newFallback(s, o)
		parallel(t, f, 10)
		close(block)
		synctest.Wait()
		if n := s.count(); n != 10 {
			t.Fatalf("%d shared calls, want 10", n)
		}
		o.wantChanges(t, true)
	})
}

// A call that started before the failure and ends after it does not switch back.
func TestFallbackLateSuccessDoesNotRecover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		s, o := &stubShared{block: block}, &observer{}
		f := newFallback(s, o)
		parallel(t, f, 1)
		s.set(errors.New("down"), nil)
		f.Allow(t.Context(), check(limit("m", 5), "k"))
		close(block)
		synctest.Wait()
		want(t, f, allowed, check(limit("m", 5), "other"))
		o.wantChanges(t, true)
	})
}

func TestFallbackClientThatLeavesIsNoFailure(t *testing.T) {
	s, o := &stubShared{}, &observer{}
	f := newFallback(s, o)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := f.Allow(ctx, check(limit("m", 5), "k")); got != fromShared || s.ctxErr != nil {
		t.Errorf("got %+v, context of the shared call: %v", got, s.ctxErr)
	}
	o.wantChanges(t)
}

// A Redis that refuses, hangs or answers with an error, with the real client.
func TestFallbackWithABrokenRedis(t *testing.T) {
	const key = "192.0.2.77 person@example.org"
	cases := []struct {
		name string
		mode int
	}{{"refuses", redisRefuses}, {"hangs", redisHangs}, {"errors", redisErrors}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := newFakeRedis(t)
				fake.set(tc.mode)
				client := ratelimit.NewRedis("redis:6379", fake.dial)
				defer func() {
					_ = client.Close()
					fake.close()
				}()
				o := &observer{}
				f := ratelimit.NewFallback(client, ratelimit.NewMemory(100, time.Now),
					slog.New(slog.NewJSONHandler(o, nil)), o.onChange)
				m := check(limit("m", 4), key)

				start := time.Now()
				want(t, f, allowed, m)
				if took := time.Since(start); took > 250*time.Millisecond {
					t.Errorf("waited %s, want at most 250ms", took)
				}
				start = time.Now()
				want(t, f, allowed, m)
				want(t, f, refusedBy("m", 30*time.Second), m)
				if took := time.Since(start); took != 0 {
					t.Errorf("waited %s while degraded", took)
				}
				o.wantChanges(t, true)
				hashed := hashedKey("m", key)
				for _, leak := range []string{"192.0.2.77", "person@", hashed[strings.LastIndex(hashed, ":")+1:]} {
					if strings.Contains(o.logs.String(), leak) {
						t.Errorf("the log holds %q: %s", leak, o.logs.String())
					}
				}
			})
		})
	}
}
