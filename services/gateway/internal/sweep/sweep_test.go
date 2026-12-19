package sweep_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/sweep"
)

// step is the answer of one Do call.
type step struct {
	n   int
	err error
}

// script answers Do calls from steps, then with 0 rows, and records the limits and the times.
type script struct {
	mu     sync.Mutex
	steps  []step
	limits []int
	times  []time.Duration
	start  time.Time
}

func (s *script) do(_ context.Context, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limits = append(s.limits, limit)
	s.times = append(s.times, time.Since(s.start))
	if len(s.steps) == 0 {
		return 0, nil
	}
	st := s.steps[0]
	s.steps = s.steps[1:]
	return st.n, st.err
}

func (s *script) calls() ([]int, []time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.limits...), append([]time.Duration(nil), s.times...)
}

type logLine struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Count *int   `json:"count"`
	Error string `json:"error"`
}

func parseLogs(t *testing.T, buf *bytes.Buffer) []logLine {
	t.Helper()
	var out []logLine
	for line := range strings.Lines(buf.String()) {
		var l logLine
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, l)
	}
	return out
}

// start runs the job in the background and returns a function that ends it and waits.
func start(t *testing.T, j sweep.Job) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sweep.Run(ctx, j)
	}()
	return func() {
		cancel()
		<-done
	}
}

func newJob(s *script, buf *bytes.Buffer) sweep.Job {
	return sweep.Job{
		Interval: time.Minute,
		Batch:    10,
		Do:       s.do,
		DoneMsg:  "rows done",
		ErrorMsg: "rows failed",
		Logger:   slog.New(slog.NewJSONHandler(buf, nil)),
	}
}

// The first pass runs at once, and then once per interval.
func TestRunPassesAtOnceAndEveryInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &script{start: time.Now()}
		var buf bytes.Buffer
		stop := start(t, newJob(s, &buf))
		synctest.Wait()
		if limits, _ := s.calls(); len(limits) != 1 {
			t.Fatalf("calls before the first interval = %d, want 1: the first pass runs at once", len(limits))
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()

		limits, times := s.calls()
		if len(limits) != 3 {
			t.Fatalf("calls = %d (%v), want 3", len(limits), times)
		}
		for i, want := range []time.Duration{0, time.Minute, 2 * time.Minute} {
			if times[i] != want || limits[i] != 10 {
				t.Errorf("call %d at %v with limit %d, want %v with limit 10", i, times[i], limits[i], want)
			}
		}
		if lines := parseLogs(t, &buf); len(lines) != 0 {
			t.Errorf("logs = %+v, want none: nothing was handled", lines)
		}
	})
}

// A pass repeats while a batch comes back full and stops at the first short one; every
// non-zero count is logged.
func TestRunRepeatsFullBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &script{start: time.Now(), steps: []step{{n: 10}, {n: 10}, {n: 3}, {n: 9}}}
		var buf bytes.Buffer
		stop := start(t, newJob(s, &buf))
		synctest.Wait()

		limits, times := s.calls()
		if len(limits) != 3 || times[2] != 0 {
			t.Fatalf("calls = %d at %v, want 3 at once (10, 10, then 3 ends the pass)", len(limits), times)
		}
		// The step left over is for the next interval.
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()
		if limits, _ := s.calls(); len(limits) != 4 {
			t.Errorf("calls = %d, want 4", len(limits))
		}

		var counts []int
		for _, l := range parseLogs(t, &buf) {
			if l.Level != "INFO" || l.Msg != "rows done" || l.Count == nil {
				t.Errorf("log line = %+v, want an INFO 'rows done' with a count", l)
				continue
			}
			counts = append(counts, *l.Count)
		}
		if want := []int{10, 10, 3, 9}; !equalInts(counts, want) {
			t.Errorf("logged counts = %v, want %v", counts, want)
		}
	})
}

// An error is logged once and ends the pass, even after a full batch; the next interval
// tries again.
func TestRunErrorEndsPassAndGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &script{start: time.Now(), steps: []step{
			{n: 10}, {err: errors.New("db down")}, // first pass
			{n: 2}, // second pass, after the interval
		}}
		var buf bytes.Buffer
		stop := start(t, newJob(s, &buf))
		synctest.Wait()
		if limits, _ := s.calls(); len(limits) != 2 {
			t.Fatalf("calls in the first pass = %d, want 2: the error ends the pass", len(limits))
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		stop()

		limits, times := s.calls()
		if len(limits) != 3 || times[2] != time.Minute {
			t.Errorf("calls = %d at %v, want a third at 1m", len(limits), times)
		}
		var errs []logLine
		for _, l := range parseLogs(t, &buf) {
			if l.Level == "ERROR" {
				errs = append(errs, l)
			}
		}
		if len(errs) != 1 || errs[0].Msg != "rows failed" || errs[0].Error != "db down" {
			t.Errorf("error logs = %+v, want one 'rows failed' with the error", errs)
		}
	})
}

// A batch that fails because the context ended is not an error worth logging.
func TestRunStopsOnContextEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var buf bytes.Buffer
		j := newJob(&script{start: time.Now()}, &buf)
		j.Do = func(ctx context.Context, _ int) (int, error) {
			cancel()
			return 0, ctx.Err()
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			sweep.Run(ctx, j)
		}()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("Run did not return after its context ended")
		}
		if lines := parseLogs(t, &buf); len(lines) != 0 {
			t.Errorf("logs = %+v, want none for an error caused by the shutdown", lines)
		}
	})
}

// Run ends while it waits for the next interval, and makes no pass after that.
func TestRunStopsWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &script{start: time.Now()}
		var buf bytes.Buffer
		stop := start(t, newJob(s, &buf))
		synctest.Wait()
		stop()
		time.Sleep(10 * time.Minute)
		if limits, _ := s.calls(); len(limits) != 1 {
			t.Errorf("calls = %d, want 1: none after the context ended", len(limits))
		}
	})
}

// A context that ended before Run starts makes no call that would outlive it.
func TestRunWithEndedContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s := &script{start: time.Now()}
		var buf bytes.Buffer
		sweep.Run(ctx, newJob(s, &buf))
		if limits, _ := s.calls(); len(limits) != 0 {
			t.Errorf("calls = %d, want 0", len(limits))
		}
	})
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
