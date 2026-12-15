package chatapi_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// retrier retries up to three times with almost no backoff and no minimum time.
func retrier(b *retry.Breakers) *retry.Runner {
	return retry.New(retry.Policy{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}, b)
}

type breakerSpy struct {
	mu      sync.Mutex
	rejects int
}

func (*breakerSpy) SetBreakerState(string, string, retry.State) {}

func (s *breakerSpy) CountBreakerRejection(string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejects++
}

func (s *breakerSpy) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejects
}

func fakeStatus(code int, retryAfter string) error {
	return provider.FromStatus(catalog.ProviderOllama, code, retryAfter, "boom")
}

func fakeOK(req provider.ChatRequest) (provider.ChatResult, error) {
	return provider.ChatResult{
		Content: "fake answer", Provider: catalog.ProviderOllama, Model: req.Model,
		Usage: provider.Usage{InputTokens: 3, OutputTokens: 2}, FinishReason: provider.FinishStop,
	}, nil
}

// failFirst fails the first attempt with err and answers the later ones.
func failFirst(err error) func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
	return func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		if provider.AttemptFromContext(ctx) == 1 {
			return provider.ChatResult{}, err
		}
		return fakeOK(req)
	}
}

func alwaysFail(err error) func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
	return func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, err
	}
}

// wantRows checks that the request left one usage row (and audit event) per wanted
// "outcome/error_code", numbered from 1, all with the request ID.
func wantRows(t *testing.T, e *env, want ...[2]string) {
	t.Helper()
	events := e.events(t)
	if len(events) != len(want) {
		t.Fatalf("usage rows = %+v, want %d", events, len(want))
	}
	audits, _ := e.usage.recordedAudits()
	for i, ev := range events {
		if int(ev.Attempt) != i+1 || int(audits[i].Attempt) != i+1 || ev.RequestID != reqID {
			t.Errorf("row %d: attempt %d, audit attempt %d, request %q", i, ev.Attempt, audits[i].Attempt, ev.RequestID)
		}
		wantOutcome(t, ev, want[i][0], want[i][1])
	}
}

var succeeded = [2]string{store.OutcomeSuccess, ""}

func failed(code string) [2]string { return [2]string{store.OutcomeError, code} }

var cancelled = [2]string{store.OutcomeCancelled, "cancelled"}

func TestRetryThenSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		e := newEnv(t, setup{fn: failFirst(fakeStatus(500, "")), retry: retrier(nil), logs: &logs})
		rec := e.post(t, chatBody(aliasFake, ""), nil)
		wantCompletion(t, rec)
		wantRows(t, e, failed("provider_unavailable"), succeeded)
		if got := e.obs.attemptCalls(); len(got) != 2 || got[0].result != "provider_unavailable" || got[1].result != "success" {
			t.Errorf("observed = %+v, want both attempts", got)
		}
		retries := logsWith(t, &logs, "retrying provider attempt")
		if len(retries) != 1 {
			t.Fatalf("retry logs = %v, want one", retries)
		}
		r := retries[0]
		if r["level"] != "INFO" || r["request_id"] != reqID || r["attempt"] != float64(1) ||
			r["error_class"] != "provider_error" || r["provider_status"] != float64(500) || r["error"] != nil {
			t.Errorf("retry log = %v", r)
		}
	})
}

// The real mock adapter's fault directive drives a retry through the handler.
func TestRetryWithMockFaults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{retry: retrier(nil)})
		rec := e.post(t, `{"model":"default-chat","messages":[{"role":"user","content":"mock:fault 529,500,ok"}]}`, nil)
		wantCompletion(t, rec)
		wantRows(t, e, failed("provider_unavailable"), failed("provider_unavailable"), succeeded)
	})
}

func TestRetryExhausted(t *testing.T) {
	cases := map[string]struct {
		err        error
		status     int
		typ, code  string
		retryable  bool
		retryAfter string
		rows       [][2]string
	}{
		"429 every time": {
			fakeStatus(429, "2"), http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, true, "2",
			[][2]string{failed("rate_limited"), failed("rate_limited"), failed("rate_limited")},
		},
		"400 is not retried": {
			fakeStatus(400, ""), http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, false, "",
			[][2]string{failed("provider_error")},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{fn: alwaysFail(tc.err), retry: retrier(nil)})
				rec := e.post(t, chatBody(aliasFake, ""), nil)
				wantError(t, rec, tc.status, tc.typ, tc.code, "", tc.retryable)
				if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
					t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
				}
				wantRows(t, e, tc.rows...)
			})
		})
	}
}

func TestStreamRetriesBeforeFirstDelta(t *testing.T) {
	cases := map[string]struct {
		openFails, recvFails bool
		streams              int
	}{
		"Stream fails":     {openFails: true, streams: 1},
		"first Recv fails": {recvFails: true, streams: 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{retry: retrier(nil), stream: &streamScript{
					res: stopped,
					open: func(ctx context.Context) error {
						if tc.openFails && provider.AttemptFromContext(ctx) == 1 {
							return fakeStatus(529, "")
						}
						return nil
					},
					recv: func(ctx context.Context, i int) (string, error) {
						if tc.recvFails && provider.AttemptFromContext(ctx) == 1 {
							return "", fakeStatus(529, "")
						}
						return words("hi")(ctx, i)
					},
				}})
				rec := e.post(t, chatBody(aliasFake, `"stream":true`), nil)
				wantFrames(t, recFrames(t, rec, aliasFake), []string{"role", "content:hi", "finish:stop", "[DONE]"})
				wantRows(t, e, failed("provider_unavailable"), succeeded)
				if len(e.fake.streams) != tc.streams {
					t.Fatalf("streams = %d, want %d", len(e.fake.streams), tc.streams)
				}
				for i, s := range e.fake.streams {
					if _, closes := s.counts(); closes != 1 {
						t.Errorf("stream %d closed %d times, want 1", i, closes)
					}
				}
			})
		})
	}
}

func TestStreamNoRetryAfterFirstDelta(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{retry: retrier(nil), stream: &streamScript{
			recv: wordsThen(func(context.Context) error { return fakeStatus(500, "") }, "partial"),
		}})
		rec := e.post(t, chatBody(aliasFake, `"stream":true`), nil)
		wantFrames(t, recFrames(t, rec, aliasFake), []string{"role", "content:partial"})
		wantRows(t, e, failed("provider_unavailable"))
		if n := len(e.fake.calls()); n != 1 {
			t.Errorf("adapter calls = %d, want 1", n)
		}
	})
}

func TestBreakerOpenAnswer(t *testing.T) {
	for name, extra := range map[string]string{"plain": "", "stream": `"stream":true`} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				spy := &breakerSpy{}
				breakers := retry.NewBreakers(1, 30*time.Second, spy, nil)
				e := newEnv(t, setup{
					fn:     alwaysFail(fakeStatus(500, "")),
					stream: &streamScript{open: func(context.Context) error { return fakeStatus(500, "") }},
					retry:  retry.New(retry.Policy{MaxAttempts: 1}, breakers),
					logs:   &logs,
				})
				e.post(t, chatBody(aliasFake, extra), nil) // opens the breaker

				rec := e.post(t, chatBody(aliasFake, extra), nil)
				wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", true)
				if got := rec.Header().Get("Retry-After"); got != "30" {
					t.Errorf("Retry-After = %q, want 30", got)
				}
				if calls, rows := len(e.fake.calls()), len(e.events(t)); calls != 1 || rows != 1 {
					t.Errorf("adapter calls %d, usage rows %d; want only those of the first request", calls, rows)
				}
				if n := len(e.obs.attemptCalls()); n != 1 || spy.count() != 1 {
					t.Errorf("observed attempts %d, rejections %d; want 1 and 1", n, spy.count())
				}
				if got := logsWith(t, &logs, "circuit breaker open"); len(got) != 1 || got[0]["level"] != "WARN" ||
					got[0]["request_id"] != reqID {
					t.Errorf("breaker logs = %v, want one warning", got)
				}
			})
		})
	}
}

// The breaker refuses the second attempt after the first one reached the provider: the 503 is
// not marked retryable, because repeating the request could be billed again (gateway.yaml
// ServiceUnavailable: retryable only when no provider attempt was sent). Retry-After stays.
func TestBreakerOpensDuringRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{
			fn:    alwaysFail(fakeStatus(500, "")),
			retry: retrier(retry.NewBreakers(1, 30*time.Second, nil, nil)),
		})
		rec := e.post(t, chatBody(aliasFake, ""), nil)
		wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", false)
		if got := rec.Header().Get("Retry-After"); got != "30" {
			t.Errorf("Retry-After = %q, want 30", got)
		}
		wantRows(t, e, failed("provider_unavailable"))
		if n := len(e.fake.calls()); n != 1 {
			t.Errorf("adapter calls = %d, want 1", n)
		}
	})
}

// The breaker opens during the retries of one request, after two provider failures: both are
// recorded and observed, and the refused third attempt is not. Two provider calls were sent, so
// the 503 is not retryable.
func TestBreakerOpensAfterTwoFailedAttempts(t *testing.T) {
	for name, extra := range map[string]string{"plain": "", "stream": `"stream":true`} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				spy := &breakerSpy{}
				failure := fakeStatus(500, "")
				e := newEnv(t, setup{
					fn:     alwaysFail(failure),
					stream: &streamScript{open: func(context.Context) error { return failure }},
					retry:  retrier(retry.NewBreakers(2, 30*time.Second, spy, nil)),
				})
				rec := e.post(t, chatBody(aliasFake, extra), nil)
				wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", false)
				if got := rec.Header().Get("Retry-After"); got != "30" {
					t.Errorf("Retry-After = %q, want 30", got)
				}
				wantRows(t, e, failed("provider_unavailable"), failed("provider_unavailable"))
				if calls, observed := len(e.fake.calls()), len(e.obs.attemptCalls()); calls != 2 || observed != 2 {
					t.Errorf("adapter calls %d, observed attempts %d; want 2 and 2", calls, observed)
				}
				if n := spy.count(); n != 1 {
					t.Errorf("rejections = %d, want 1", n)
				}
			})
		})
	}
}

// Recording a failed attempt can take longer than the backoff wait. When that leaves less than
// MinAttemptTime, no new attempt starts, the client gets the last provider error, and the
// attempt just recorded is not recorded again.
func TestSlowRecordingEndsRetriesWithoutDuplicateRow(t *testing.T) {
	for name, extra := range map[string]string{"plain": "", "stream": `"stream":true`} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				failure := fakeStatus(500, "")
				// After a 1ms wait a 6s request still has the 5s minimum, but the 1.5s insert leaves
				// about 4.5s: no retry. The delay stays below the 2s insert timeout, so the two
				// timers never fire at the same fake instant.
				runner := retry.New(retry.Policy{
					MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond, MinAttemptTime: 5 * time.Second,
				}, nil)
				e := newEnv(t, setup{
					fn:          alwaysFail(failure),
					stream:      &streamScript{open: func(context.Context) error { return failure }},
					retry:       runner,
					recordDelay: 1500 * time.Millisecond,
				})
				rec := e.post(t, chatBody(aliasFake, extra), map[string]string{chatapi.DeadlineHeader: "6000"})
				wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", false)
				wantRows(t, e, failed("provider_unavailable"))
				if calls, observed := len(e.fake.calls()), len(e.obs.attemptCalls()); calls != 1 || observed != 1 {
					t.Errorf("adapter calls %d, observed attempts %d; want 1 and 1", calls, observed)
				}
			})
		})
	}
}

// By design (plan LGW-57, section 3) a stream fault after the first text delta is not seen by
// the runner, so it does not count as a breaker failure, and the half-open probe of a stream
// ends at its first delta. The breaker's own counter and the refusals show it here.
func TestStreamFaultAfterFirstDeltaDoesNotCountForBreaker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		spy := &breakerSpy{}
		opens := 0
		e := newEnv(t, setup{
			retry: retry.New(retry.Policy{MaxAttempts: 1}, retry.NewBreakers(1, 30*time.Second, spy, nil)),
			stream: &streamScript{
				// Only the very first stream fails to open, which opens the breaker.
				open: func(context.Context) error {
					opens++
					if opens == 1 {
						return fakeStatus(500, "")
					}
					return nil
				},
				recv: wordsThen(func(context.Context) error { return fakeStatus(500, "") }, "partial"),
			},
		})
		post := func() *httptest.ResponseRecorder { return e.post(t, chatBody(aliasFake, `"stream":true`), nil) }
		partial := func() {
			t.Helper()
			wantFrames(t, recFrames(t, post(), aliasFake), []string{"role", "content:partial"})
		}

		if rec := post(); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("first request status = %d, want 503", rec.Code)
		}
		wantError(t, post(), http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", true)
		if opens != 1 || spy.count() != 1 {
			t.Fatalf("stream opens %d, rejections %d; want 1 and 1: the open breaker must not call the provider", opens, spy.count())
		}

		<-time.After(30 * time.Second)
		partial() // the probe: its first delta closes the breaker, the fault after it does not reopen it
		partial() // so the next request is served, not refused
		if opens != 3 || spy.count() != 1 {
			t.Errorf("stream opens %d, rejections %d; want 3 and 1", opens, spy.count())
		}
		if n := len(e.events(t)); n != 3 {
			t.Errorf("usage rows = %d, want 3 (the refused request has none)", n)
		}
	})
}

func TestCancelDuringAttemptWithRetry(t *testing.T) {
	for name, extra := range map[string]string{"plain": "", "stream": `"stream":true`} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				block := func(callCtx context.Context) error {
					cancel()
					<-callCtx.Done()
					return provider.FromContext(callCtx, catalog.ProviderOllama)
				}
				e := newEnv(t, setup{
					retry: retrier(nil),
					fn: func(callCtx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
						return provider.ChatResult{}, block(callCtx)
					},
					stream: &streamScript{open: block},
				})
				rec := e.postCtx(ctx, t, chatBody(aliasFake, extra), nil)
				if rec.Body.Len() != 0 {
					t.Errorf("body = %q, want nothing", rec.Body)
				}
				wantRows(t, e, cancelled)
				if n := len(e.fake.calls()); n != 1 {
					t.Errorf("adapter calls = %d, want 1", n)
				}
			})
		})
	}
}

func TestCancelDuringBackoffWait(t *testing.T) {
	for name, extra := range map[string]string{"plain": "", "stream": `"stream":true`} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				time.AfterFunc(time.Second, cancel)
				failure := fakeStatus(500, "5") // a 5s wait
				e := newEnv(t, setup{
					retry: retrier(nil), fn: alwaysFail(failure),
					stream: &streamScript{open: func(context.Context) error { return failure }},
				})
				start := time.Now()
				rec := e.postCtx(ctx, t, chatBody(aliasFake, extra), nil)
				if time.Since(start) != time.Second || rec.Body.Len() != 0 {
					t.Errorf("returned after %v with body %q; want 1s and no reply", time.Since(start), rec.Body)
				}
				wantRows(t, e, failed("provider_unavailable"))
				if n := len(e.fake.calls()); n != 1 {
					t.Errorf("adapter calls = %d, want 1", n)
				}
			})
		})
	}
}

// specRetrier has the default policy (spec §10).
func specRetrier(attemptTimeout time.Duration) *retry.Runner {
	return retry.New(retry.Policy{
		MaxAttempts: 3, BaseDelay: 500 * time.Millisecond, MaxDelay: 8 * time.Second,
		AttemptTimeout: attemptTimeout, MinAttemptTime: 5 * time.Second,
	}, nil)
}

func TestNoRetryWhenTooLittleTimeLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{retry: specRetrier(25 * time.Second), fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			<-time.After(2 * time.Second)
			return provider.ChatResult{}, fakeStatus(500, "")
		}})
		rec := e.post(t, chatBody(aliasFake, ""), map[string]string{chatapi.DeadlineHeader: "6000"})
		wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", false)
		wantRows(t, e, failed("provider_unavailable"))
	})
}

func TestAttemptTimeoutIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{
			retry: specRetrier(time.Second), maxDeadline: 30 * time.Second,
			fn: func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
				if provider.AttemptFromContext(ctx) == 1 {
					<-ctx.Done()
					return provider.ChatResult{}, provider.FromContext(ctx, catalog.ProviderOllama)
				}
				return fakeOK(req)
			},
		})
		wantCompletion(t, e.post(t, chatBody(aliasFake, ""), nil))
		wantRows(t, e, failed("timeout"), succeeded)
	})
}

func TestAttemptTimeoutExhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{retry: specRetrier(time.Second), maxDeadline: 30 * time.Second, fn: waitForContext})
		rec := e.post(t, chatBody(aliasFake, ""), nil)
		wantError(t, rec, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, "", false)
		wantRows(t, e, failed("timeout"), failed("timeout"), failed("timeout"))
	})
}

func TestStreamAttemptTimeout(t *testing.T) {
	// later sends "a" after 0.5s, "b" after 1.5s and "c" after 2.5s, unless ctx ends.
	later := func(ctx context.Context, i int) (string, error) {
		if i >= 3 {
			return "", io.EOF
		}
		d := time.Second
		if i == 0 {
			d = 500 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return "", provider.Broken(ctx, catalog.ProviderOllama, ctx.Err())
		case <-time.After(d):
			return []string{"a", "b", "c"}[i], nil
		}
	}
	cases := map[string]struct {
		stuckFirst bool
		rows       [][2]string
	}{
		"first delta in time, stream runs past the timeout": {false, [][2]string{succeeded}},
		"no first delta in time is retried":                 {true, [][2]string{failed("timeout"), succeeded}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{retry: specRetrier(time.Second), maxDeadline: 30 * time.Second, stream: &streamScript{
					res: stopped,
					recv: func(ctx context.Context, i int) (string, error) {
						if tc.stuckFirst && provider.AttemptFromContext(ctx) == 1 {
							<-ctx.Done()
							return "", provider.Broken(ctx, catalog.ProviderOllama, ctx.Err())
						}
						return later(ctx, i)
					},
				}})
				rec := e.post(t, chatBody(aliasFake, `"stream":true`), nil)
				wantFrames(t, recFrames(t, rec, aliasFake),
					[]string{"role", "content:a", "content:b", "content:c", "finish:stop", "[DONE]"})
				wantRows(t, e, tc.rows...)
			})
		})
	}
}

// A stream whose first Recv returns io.EOF (an empty reply) after the attempt timer fired is
// not committed: the stream is closed, the attempt is a retryable timeout, and the retry's
// own empty stream is the reply. An io.EOF before the timer commits at once and is not retried.
func TestStreamFirstEOFAfterAttemptTimeout(t *testing.T) {
	cases := map[string]struct {
		eofAfter time.Duration
		streams  int
		rows     [][2]string
	}{
		"EOF in time":         {500 * time.Millisecond, 1, [][2]string{succeeded}},
		"EOF after the timer": {1500 * time.Millisecond, 2, [][2]string{failed("timeout"), succeeded}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{retry: specRetrier(time.Second), maxDeadline: 30 * time.Second, stream: &streamScript{
					res: stopped,
					recv: func(ctx context.Context, _ int) (string, error) {
						if provider.AttemptFromContext(ctx) == 1 {
							// Ignores ctx on purpose: the EOF arrives whatever the timer did.
							<-time.After(tc.eofAfter)
						}
						return "", io.EOF
					},
				}})
				rec := e.post(t, chatBody(aliasFake, `"stream":true`), nil)
				wantFrames(t, recFrames(t, rec, aliasFake), []string{"role", "finish:stop", "[DONE]"})

				e.fake.mu.Lock()
				streams := append([]*fakeStream(nil), e.fake.streams...)
				e.fake.mu.Unlock()
				if len(streams) != tc.streams {
					t.Fatalf("streams opened = %d, want %d", len(streams), tc.streams)
				}
				for i, s := range streams {
					if _, closes := s.counts(); closes != 1 {
						t.Errorf("stream %d closed %d times, want exactly 1", i+1, closes)
					}
				}
				wantRows(t, e, tc.rows...)
			})
		})
	}
}

// The first delta comes around the attempt timeout (1s). Whichever side wins the race, no
// provider stream may be left open, and the reply is one complete stream: attempt 1's when
// the delta won, else the retry's. Streams of attempt 2 answer at once.
func TestStreamFirstDeltaAtAttemptTimeout(t *testing.T) {
	cases := map[string]struct {
		firstDelta time.Duration
		// May the delta win (one stream), may the timer win (two streams)?
		deltaMayWin, timerMayWin bool
	}{
		"just before the timeout": {999 * time.Millisecond, true, false},
		"exactly at the timeout":  {time.Second, true, true},
		"just after the timeout":  {1001 * time.Millisecond, false, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{retry: specRetrier(time.Second), maxDeadline: 30 * time.Second, stream: &streamScript{
					res: stopped,
					recv: func(ctx context.Context, i int) (string, error) {
						if i == 0 && provider.AttemptFromContext(ctx) == 1 {
							// Ignores ctx on purpose: the delta arrives whatever the timer did.
							<-time.After(tc.firstDelta)
						}
						return words("a")(ctx, i)
					},
				}})
				rec := e.post(t, chatBody(aliasFake, `"stream":true`), nil)
				wantFrames(t, recFrames(t, rec, aliasFake), []string{"role", "content:a", "finish:stop", "[DONE]"})

				e.fake.mu.Lock()
				streams := append([]*fakeStream(nil), e.fake.streams...)
				e.fake.mu.Unlock()
				for i, s := range streams {
					if _, closes := s.counts(); closes != 1 {
						t.Errorf("stream %d closed %d times, want exactly 1", i+1, closes)
					}
				}
				switch {
				case len(streams) == 1 && tc.deltaMayWin:
					wantRows(t, e, succeeded)
				case len(streams) == 2 && tc.timerMayWin:
					wantRows(t, e, failed("timeout"), succeeded)
				default:
					t.Fatalf("streams opened = %d, not an allowed outcome for a first delta at %v", len(streams), tc.firstDelta)
				}
			})
		})
	}
}
