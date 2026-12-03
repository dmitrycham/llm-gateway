package chatapi_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// observed is one call to the attempt observer.
type observed struct {
	model, adapter, result string
	d                      time.Duration
}

// attemptObserver records every ObserveAttempt and ObserveTTFC call.
type attemptObserver struct {
	mu       sync.Mutex
	attempts []observed
	ttfcs    []observed
}

var _ chatapi.AttemptObserver = (*attemptObserver)(nil)

func (o *attemptObserver) ObserveAttempt(model, adapter, result string, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.attempts = append(o.attempts, observed{model: model, adapter: adapter, result: result, d: d})
}

func (o *attemptObserver) ObserveTTFC(model, adapter string, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.ttfcs = append(o.ttfcs, observed{model: model, adapter: adapter, d: d})
}

func (o *attemptObserver) attemptCalls() []observed {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]observed(nil), o.attempts...)
}

func (o *attemptObserver) ttfcCalls() []observed {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]observed(nil), o.ttfcs...)
}

// oneAttempt checks that exactly one attempt was observed and returns it.
func (o *attemptObserver) oneAttempt(t *testing.T) observed {
	t.Helper()
	got := o.attemptCalls()
	if len(got) != 1 {
		t.Fatalf("ObserveAttempt calls = %+v, want exactly one", got)
	}
	return got[0]
}

// returnAfter answers a plain call with fake's default answer after d.
func returnAfter(d time.Duration) func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
	return func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		<-time.After(d)
		return provider.ChatResult{
			Content: "fake answer", Provider: catalog.ProviderOllama, Model: req.Model,
			Usage: provider.Usage{InputTokens: 3, OutputTokens: 2}, FinishReason: provider.FinishStop,
		}, nil
	}
}

// A successful plain call is one "success" attempt, labelled with the alias (not the
// provider model) and the adapter, with the call's latency, and no time to first chunk.
func TestObserveAttemptSuccess(t *testing.T) {
	cases := map[string]struct {
		s       setup
		alias   string
		adapter string
		latency time.Duration // 0 means any positive value
	}{
		"fake adapter": {
			s: setup{fn: returnAfter(30 * time.Millisecond)}, alias: aliasFake, adapter: catalog.ProviderOllama,
			latency: 30 * time.Millisecond,
		},
		"mock adapter": {
			s: setup{chunkDelay: 10 * time.Millisecond}, alias: aliasEcho, adapter: catalog.ProviderMock,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, tc.s)
				wantCompletion(t, e.post(t, chatBody(tc.alias, ""), nil))

				got := e.obs.oneAttempt(t)
				if got.model != tc.alias || got.adapter != tc.adapter || got.result != metrics.ResultSuccess {
					t.Errorf("attempt = %+v, want %s / %s / success", got, tc.alias, tc.adapter)
				}
				switch {
				case tc.latency > 0 && got.d != tc.latency:
					t.Errorf("attempt duration = %v, want %v", got.d, tc.latency)
				case got.d <= 0:
					t.Errorf("attempt duration = %v, want > 0", got.d)
				}
				// The usage row and the metric describe the same attempt.
				if ms := e.oneEvent(t).LatencyMs; int64(ms) != got.d.Milliseconds() {
					t.Errorf("usage latency_ms = %d, metric duration %v", ms, got.d)
				}
				if ttfc := e.obs.ttfcCalls(); len(ttfc) != 0 {
					t.Errorf("ObserveTTFC calls = %+v, want none for a plain completion", ttfc)
				}
			})
		})
	}
}

// A failed attempt carries the usage row's error code as its result.
func TestObserveAttemptFailure(t *testing.T) {
	cases := map[string]struct {
		s      setup
		alias  string
		header map[string]string
		cancel bool // the client leaves during the call
		result string
	}{
		"timeout": {
			s: setup{fn: waitForContext}, alias: aliasFake,
			header: map[string]string{chatapi.DeadlineHeader: "50"}, result: string(provider.ClassTimeout),
		},
		"rate limited": {
			s: setup{fn: rateLimited}, alias: aliasFake, result: string(provider.ClassRateLimited),
		},
		"provider 503": {
			s: setup{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
				return provider.ChatResult{}, &provider.Error{
					Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake", Status: 503,
				}
			}},
			alias: aliasFake, result: string(provider.ClassProviderUnavailable),
		},
		"mock error model": {alias: aliasError},
		"client gone": {
			s: setup{fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
				<-ctx.Done()
				return provider.ChatResult{}, provider.FromContext(ctx, "fake")
			}},
			alias: aliasFake, cancel: true, result: "cancelled",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, tc.s)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(20*time.Millisecond, cancel)
				}
				rec := e.postCtx(ctx, t, chatBody(tc.alias, ""), tc.header)
				if !tc.cancel && rec.Code == http.StatusOK {
					t.Fatalf("status = 200, want an error; body %s", rec.Body)
				}

				ev := e.oneEvent(t)
				got := e.obs.oneAttempt(t)
				if ev.ErrorCode == "" || got.result != ev.ErrorCode {
					t.Errorf("attempt result = %q, want the usage error_code %q", got.result, ev.ErrorCode)
				}
				if tc.result != "" && got.result != tc.result {
					t.Errorf("attempt result = %q, want %q", got.result, tc.result)
				}
				if got.model != tc.alias {
					t.Errorf("attempt model = %q, want the alias %q", got.model, tc.alias)
				}
				if int64(ev.LatencyMs) != got.d.Milliseconds() {
					t.Errorf("usage latency_ms = %d, metric duration %v", ev.LatencyMs, got.d)
				}
				if ttfc := e.obs.ttfcCalls(); len(ttfc) != 0 {
					t.Errorf("ObserveTTFC calls = %+v, want none", ttfc)
				}
			})
		})
	}
}

// A request that never reaches the provider makes no attempt, so nothing is observed.
func TestNoAttemptObserved(t *testing.T) {
	cases := map[string]struct {
		body   string
		header map[string]string
		status int
	}{
		"unknown model":    {body: chatBody("gpt-nonexistent", ""), status: http.StatusNotFound},
		"invalid body":     {body: `{"model":`, status: http.StatusBadRequest},
		"invalid deadline": {body: chatBody(aliasEcho, ""), header: map[string]string{chatapi.DeadlineHeader: "0"}, status: http.StatusBadRequest},
		"unsupported parameter": {
			body: chatBody(aliasBare, `"temperature":0.5`), status: http.StatusBadRequest,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{})
			if rec := e.post(t, tc.body, tc.header); rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.status, rec.Body)
			}
			if got := e.obs.attemptCalls(); len(got) != 0 {
				t.Errorf("ObserveAttempt calls = %+v, want none", got)
			}
			if got := e.obs.ttfcCalls(); len(got) != 0 {
				t.Errorf("ObserveTTFC calls = %+v, want none", got)
			}
		})
	}
}

// A stream records its attempt once, when it ends, and the time to the first flushed
// chunk once when a chunk was flushed. The fake clock fixes the TTFC: 30ms key lookup
// (after chatapi.Arrival), 20ms to the mock's first delta, 7ms first flush.
func TestObserveStream(t *testing.T) {
	cases := map[string]struct {
		alias  string
		result string
		ttfc   bool
	}{
		"finished stream":     {alias: aliasEcho, result: metrics.ResultSuccess, ttfc: true},
		"broken after a byte": {alias: aliasBroken, result: string(provider.ClassProviderError), ttfc: true},
		"failed before byte":  {alias: aliasError, ttfc: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{arrival: true, lookupDelay: 30 * time.Millisecond, chunkDelay: 20 * time.Millisecond})
				rec := newSpyRecorder()
				rec.firstFlush = 7 * time.Millisecond
				e.h.ServeHTTP(rec, chatRequest(t.Context(), chatBody(tc.alias, `"stream":true`), nil))

				ev := e.oneEvent(t)
				got := e.obs.oneAttempt(t)
				want := tc.result
				if want == "" {
					want = ev.ErrorCode
				}
				if got.model != tc.alias || got.adapter != catalog.ProviderMock || got.result != want {
					t.Errorf("attempt = %+v, want %s / mock / %q", got, tc.alias, want)
				}
				if ev.Outcome == store.OutcomeSuccess && got.result != metrics.ResultSuccess ||
					ev.Outcome != store.OutcomeSuccess && got.result != ev.ErrorCode {
					t.Errorf("attempt result %q does not match usage %s / %q", got.result, ev.Outcome, ev.ErrorCode)
				}
				// The mock's error model fails at once, which the fake clock measures as 0.
				if tc.ttfc && got.d <= 0 {
					t.Errorf("attempt duration = %v, want > 0", got.d)
				}

				ttfc := e.obs.ttfcCalls()
				if !tc.ttfc {
					if len(ttfc) != 0 {
						t.Errorf("ObserveTTFC calls = %+v, want none", ttfc)
					}
					return
				}
				if len(ttfc) != 1 {
					t.Fatalf("ObserveTTFC calls = %+v, want one", ttfc)
				}
				if ttfc[0].model != tc.alias || ttfc[0].adapter != catalog.ProviderMock ||
					ttfc[0].d != 57*time.Millisecond {
					t.Errorf("ttfc = %+v, want %s / mock / 57ms", ttfc[0], tc.alias)
				}
			})
		})
	}
}

// A client that leaves mid-stream is a "cancelled" attempt; its first chunk was
// flushed, so the TTFC is still observed.
func TestObserveStreamClientGone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newEnv(t, setup{stream: &streamScript{res: stopped, recv: wordsThen(func(callCtx context.Context) error {
		cancel()
		<-callCtx.Done()
		return provider.Broken(callCtx, "fake", callCtx.Err())
	}, "a")}})
	rec := e.postCtx(ctx, t, chatBody(aliasFake, `"stream":true`), nil)
	wantFrames(t, recFrames(t, rec, aliasFake), []string{"role", "content:a"})

	wantOutcome(t, e.oneEvent(t), store.OutcomeCancelled, "cancelled")
	got := e.obs.oneAttempt(t)
	if got.model != aliasFake || got.adapter != catalog.ProviderOllama || got.result != "cancelled" {
		t.Errorf("attempt = %+v, want %s / ollama / cancelled", got, aliasFake)
	}
	if ttfc := e.obs.ttfcCalls(); len(ttfc) != 1 || ttfc[0].d <= 0 {
		t.Errorf("ObserveTTFC calls = %+v, want one with d > 0", ttfc)
	}
}
