package internalapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// keyedRequest is a valid generate request with both hash headers.
func keyedRequest(ctx context.Context, body string) *http.Request {
	req := newChatRequest(ctx, body)
	req.Header.Set(keyHashHeader, testKeyHash)
	req.Header.Set(requestHashHeader, testRequestHash)
	return req
}

// reply is a decoded 200 response of generate or the lookup.
type reply struct {
	Content      string `json:"content"`
	FinishReason string `json:"finish_reason"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Usage        struct {
		InputTokens      int `json:"input_tokens"`
		OutputTokens     int `json:"output_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
		CacheReadTokens  int `json:"cache_read_tokens"`
	} `json:"usage"`
	UsageSource    string          `json:"usage_source"`
	LatencyMs      int64           `json:"latency_ms"`
	Replayed       bool            `json:"replayed"`
	ClientMetadata json.RawMessage `json:"client_metadata"`
	RequestID      string          `json:"request_id"`
}

func decodeReply(t *testing.T, rr *httptest.ResponseRecorder) reply {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
	}
	var r reply
	if err := json.Unmarshal(rr.Body.Bytes(), &r); err != nil {
		t.Fatalf("decode %q: %v", rr.Body, err)
	}
	return r
}

// answering is a stub that answers with a new content, "answer 1", "answer 2" and so on, and
// counts its calls: a replay shows as the first answer again.
func answering() *stubChat {
	var n atomic.Int32
	return &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{
			Content: "answer " + strconv.Itoa(int(n.Add(1))), Provider: catalog.ProviderOllama, Model: req.Model,
			Usage:       provider.Usage{InputTokens: 7, OutputTokens: 3, CacheWriteTokens: 1, CacheReadTokens: 2},
			UsageSource: provider.UsageFromProvider, FinishReason: provider.FinishLength,
		}, nil
	}}
}

func failingWith(err error) *stubChat {
	return &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, err
	}}
}

// logRecords returns the log lines with the message msg.
func logRecords(t *testing.T, logs *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for line := range strings.Lines(logs.String()) {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if r["msg"] == msg {
			found = append(found, r)
		}
	}
	return found
}

// A retry with the same key replays the first answer: the stored result and metadata, the
// current request ID, and no provider call, usage row or audit event of its own.
func TestGenerateReplaysCompleted(t *testing.T) {
	e := newChatEnv(localEntry(), answering())
	first := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", `"client_metadata":{"b":1,"a":[true]}`)))
	want := decodeReply(t, first)
	if want.Replayed || want.Content != "answer 1" {
		t.Fatalf("first = %+v, want a new answer", want)
	}

	// Other messages and other metadata: the gateway trusts the hash, and returns the first.
	req := keyedRequest(t.Context(),
		`{"operation":"generate","max_output_tokens":9,"messages":[{"role":"user","content":"other"}],"client_metadata":{"x":2}}`)
	req.Header.Set(requestid.Header, testULID)
	rr := serve(e.h, req)

	got := decodeReply(t, rr)
	if !got.Replayed || got.RequestID != testULID || got.LatencyMs < 0 {
		t.Errorf("replay = %+v, want replayed with request_id %s", got, testULID)
	}
	if got.Content != "answer 1" || got.FinishReason != provider.FinishLength || got.Provider != catalog.ProviderOllama ||
		got.Model != "local-model:7b" || got.UsageSource != provider.UsageFromProvider || got.Usage != want.Usage {
		t.Errorf("replay = %+v, want the first answer %+v", got, want)
	}
	if got.Usage.InputTokens != 7 || got.Usage.OutputTokens != 3 || got.Usage.CacheWriteTokens != 1 || got.Usage.CacheReadTokens != 2 {
		t.Errorf("usage = %+v, want the stored counts", got.Usage)
	}
	if string(got.ClientMetadata) != `{"a":[true],"b":1}` {
		t.Errorf("client_metadata = %s, want the first request's, canonical", got.ClientMetadata)
	}
	if rr.Header().Get(requestid.Header) != testULID {
		t.Errorf("X-Request-ID = %q, want %q", rr.Header().Get(requestid.Header), testULID)
	}
	if n := len(e.stub.calls()); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}
	if n := len(e.gens.finishCalls()); n != 1 {
		t.Errorf("finish calls = %d, want 1: a replay writes nothing", n)
	}
	if n := len(e.rec.all()); n != 0 {
		t.Errorf("RecordAttempt calls = %d, want 0 (the last attempt goes through the finish)", n)
	}
	if n := len(e.obs.all()); n != 1 {
		t.Errorf("ObserveAttempt calls = %d, want 1: a replay observes nothing", n)
	}
	if n := len(logRecords(t, e.logs, "generation replayed")); n != 1 {
		t.Errorf("replay log lines = %d, want 1", n)
	}
}

// A replay carries no client_metadata field when the first request sent none.
func TestGenerateReplayWithoutMetadata(t *testing.T) {
	e := newChatEnv(localEntry(), answering())
	serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
	rr := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", `"client_metadata":{"late":1}`)))
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["client_metadata"]; ok || string(fields["replayed"]) != "true" {
		t.Errorf("replay = %s, want replayed true without client_metadata", rr.Body)
	}
}

// A key in the same state with another request hash is a 422 in every state, before the
// state is looked at, and nothing is called or written.
func TestGenerateKeyReuse(t *testing.T) {
	states := map[string]fakeRecord{
		"completed":         {state: store.GenerationCompleted, result: json.RawMessage(`{}`)},
		"processing, live":  {state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: time.Now().Add(time.Hour)},
		"processing, ended": {state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: time.Now().Add(-time.Hour)},
		"final failure":     {state: store.GenerationFailed, errorCode: apierror.CodeProviderError},
		"retryable failure": {state: store.GenerationFailed, errorCode: apierror.CodeTimeout, retryable: true},
	}
	for name, rec := range states {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			e.gens.seed(rec)
			req := keyedRequest(t.Context(), internalChatBody("generate", ""))
			req.Header.Set(requestHashHeader, strings.Repeat("ef56", 16))
			rr := serve(e.h, req)

			env := assertAPIError(t, rr, http.StatusUnprocessableEntity, apierror.TypeInvalidRequest,
				apierror.CodeIdempotencyKeyReuse, false, requestHashHeader)
			if env.Error.Message != "This idempotency key was already used with a different request" {
				t.Errorf("message = %q", env.Error.Message)
			}
			e.assertNoAttempt(t)
			if n := len(e.gens.finishCalls()); n != 0 {
				t.Errorf("finish calls = %d, want 0", n)
			}
			if got, _ := e.gens.get(); got.state != rec.state || got.retryable != rec.retryable {
				t.Errorf("record = %+v, want it unchanged", got)
			}
		})
	}
}

// A record still being processed is a 409 with the lease time left as Retry-After, rounded
// up and kept between 1 and 5 seconds.
func TestGenerateInProgress(t *testing.T) {
	cases := map[string]struct {
		left time.Duration
		want string
	}{
		"less than a second": {400 * time.Millisecond, "1"},
		"one second":         {time.Second, "1"},
		"rounded up":         {1001 * time.Millisecond, "2"},
		"2.5 seconds":        {2500 * time.Millisecond, "3"},
		"five seconds":       {5 * time.Second, "5"},
		"just above five":    {5001 * time.Millisecond, "5"},
		"a full lease":       {35 * time.Second, "5"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newChatEnv(localEntry(), &stubChat{})
				e.gens.seed(fakeRecord{
					state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: time.Now().Add(tc.left),
				})
				rr := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))

				env := assertAPIError(t, rr, http.StatusConflict, apierror.TypeInvalidRequest,
					apierror.CodeRequestInProgress, true, "")
				if env.Error.Message != "A request with this idempotency key is still being processed" {
					t.Errorf("message = %q", env.Error.Message)
				}
				if got := rr.Header().Get("Retry-After"); got != tc.want {
					t.Errorf("Retry-After = %q, want %q", got, tc.want)
				}
				e.assertNoAttempt(t)
				if n := len(e.gens.finishCalls()); n != 0 {
					t.Errorf("finish calls = %d, want 0: another request holds the lease", n)
				}
			})
		})
	}
}

// A takeover: a lease that has ended, or a retryable failure, runs the model again.
func TestGenerateTakeover(t *testing.T) {
	cases := map[string]fakeRecord{
		"lease ended": {state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: time.Now().Add(-time.Second)},
		"retryable failure": {
			state: store.GenerationFailed, errorCode: apierror.CodeProviderUnavailable, retryable: true,
		},
	}
	for name, rec := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), answering())
			e.gens.seed(rec)
			got := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))
			if got.Replayed || got.Content != "answer 1" {
				t.Errorf("reply = %+v, want a new answer", got)
			}
			if r, _ := e.gens.get(); r.state != store.GenerationCompleted || r.attempts != 2 {
				t.Errorf("record = %+v, want completed on attempt 2", r)
			}
		})
	}
}

// A final failure (502 provider_error) is stored and replayed without a call; every other
// failure is stored as retryable, and the next call runs again.
func TestGenerateStoredFailures(t *testing.T) {
	cases := map[string]struct {
		err       error
		status    int
		code      string
		retryable bool // of the stored record
	}{
		"provider 400, final": {
			provider.FromStatus("ollama", 400, "", "rejected"), http.StatusBadGateway, apierror.CodeProviderError, false,
		},
		"provider 429": {
			provider.FromStatus("ollama", 429, "1", "slow down"), http.StatusTooManyRequests, apierror.CodeRateLimited, true,
		},
		"provider 500": {
			serverError("boom"), http.StatusServiceUnavailable, apierror.CodeProviderUnavailable, true,
		},
		"provider timeout": {
			&provider.Error{Class: provider.ClassTimeout, Provider: "ollama"}, http.StatusGatewayTimeout, apierror.CodeTimeout, true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), failingWith(tc.err))
			first := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
			if first.Code != tc.status {
				t.Fatalf("first status = %d, want %d; body %s", first.Code, tc.status, first.Body)
			}
			rec, ok := e.gens.get()
			if !ok || rec.state != store.GenerationFailed || rec.retryable != tc.retryable || rec.errorCode != tc.code || rec.result != nil {
				t.Errorf("record = %+v, want a failed one with retryable %v and code %s", rec, tc.retryable, tc.code)
			}
			fin := e.gens.finishCalls()
			if len(fin) != 1 || fin[0].attempt == nil {
				t.Fatalf("finish calls = %+v, want one with the failed attempt", fin)
			}
			if len(e.rec.all()) != 0 {
				t.Errorf("RecordAttempt calls = %d, want 0: the attempt goes through the finish", len(e.rec.all()))
			}

			second := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
			wantCalls := 2
			if !tc.retryable {
				wantCalls = 1
				env := assertAPIError(t, second, http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, false, "")
				if env.Error.Message == "" || strings.Contains(second.Body.String(), "rejected") {
					t.Errorf("replayed 502 = %s, want the plain provider_error body", second.Body)
				}
				if got := second.Header().Get(requestid.Header); got != testRequestID {
					t.Errorf("X-Request-ID = %q", got)
				}
			} else if second.Code != tc.status {
				t.Errorf("second status = %d, want %d: it ran again", second.Code, tc.status)
			}
			if n := len(e.stub.calls()); n != wantCalls {
				t.Errorf("provider calls = %d, want %d", n, wantCalls)
			}
		})
	}
}

// The 502 of a stored final failure is the body mapError builds for a live one.
func TestGenerateStoredFailureMatchesLive(t *testing.T) {
	e := newChatEnv(localEntry(), failingWith(provider.FromStatus("ollama", 400, "", "rejected")))
	live := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
	replayed := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
	if live.Code != replayed.Code || live.Body.String() != replayed.Body.String() ||
		live.Header().Get(apierror.ShouldRetryHeader) != replayed.Header().Get(apierror.ShouldRetryHeader) {
		t.Errorf("replayed failure = %d %s,\nwant the live one: %d %s", replayed.Code, replayed.Body, live.Code, live.Body)
	}
}

// A budget refusal (402) makes no attempt: it is stored without a usage row, as a retryable
// failure, and the next call reserves again.
func TestGenerateBudgetRefusalIsRetryable(t *testing.T) {
	spy := &budgetSpy{refuse: exhaustedBudget}
	e := newChatEnvWith(cloudEntry(), &stubChat{}, func(h *internalapi.ChatHandler) {
		h.WithBudget(spy, internalBudgetDefaults, internalBudgetTTL)
	})
	for i := range 2 {
		rr := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
		assertAPIError(t, rr, http.StatusPaymentRequired, apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, false, "")
		if n := len(spy.requests()); n != i+1 {
			t.Errorf("request %d: reservations = %d, want %d (a 402 is never replayed)", i, n, i+1)
		}
	}
	rec, _ := e.gens.get()
	if rec.state != store.GenerationFailed || !rec.retryable || rec.errorCode != apierror.CodeBudgetExceeded {
		t.Errorf("record = %+v, want a retryable budget_exceeded failure", rec)
	}
	for i, f := range e.gens.finishCalls() {
		if f.attempt != nil {
			t.Errorf("finish %d carries an attempt, want none: nothing was sent", i)
		}
	}
	e.assertNoAttempt(t)
}

// An expired deadline during the call is a retryable 504 and the next call runs again.
func TestGenerateDeadlineIsRetryable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newChatEnv(localEntry(), &stubChat{fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
			<-ctx.Done()
			return provider.ChatResult{}, provider.FromContext(ctx, "ollama")
		}})
		for range 2 {
			assertAPIError(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))),
				http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, false, "")
		}
		if n := len(e.stub.calls()); n != 2 {
			t.Errorf("provider calls = %d, want 2", n)
		}
		if rec, _ := e.gens.get(); rec.state != store.GenerationFailed || !rec.retryable || rec.errorCode != apierror.CodeTimeout {
			t.Errorf("record = %+v, want a retryable timeout", rec)
		}
	})
}

// The lease is the time left until the request deadline plus 30 s.
func TestGenerateLeaseLength(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newChatEnv(localEntry(), &stubChat{})
		serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
		if got := e.gens.claimLeases(); len(got) != 1 || got[0] != 35*time.Second {
			t.Errorf("claim leases = %v, want [35s]: the 5 s deadline plus 30 s", got)
		}
	})
}

// Two concurrent calls with one key make one provider call; the other gets a 409.
func TestGenerateConcurrentSameKey(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e := newChatEnv(localEntry(), &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		once.Do(func() { close(entered) })
		<-release
		return provider.ChatResult{Content: "slow answer", FinishReason: provider.FinishStop}, nil
	}})

	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))) }()
	<-entered

	rr := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
	assertAPIError(t, rr, http.StatusConflict, apierror.TypeInvalidRequest, apierror.CodeRequestInProgress, true, "")
	if got := rr.Header().Get("Retry-After"); got != "5" {
		t.Errorf("Retry-After = %q, want 5: the lease is long", got)
	}
	close(release)
	if first := decodeReply(t, <-done); first.Replayed || first.Content != "slow answer" {
		t.Errorf("first = %+v, want the new answer", first)
	}
	if n := len(e.stub.calls()); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}

	// Stored before the reply, so a retry right after it is a replay, never a 409.
	if got := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))); !got.Replayed {
		t.Errorf("retry = %+v, want a replay", got)
	}
}

// A replay reserves no budget and calls no provider: it works with a budgeter that refuses
// everything and with an open circuit breaker.
func TestGenerateReplayIgnoresBudgetAndBreaker(t *testing.T) {
	var failNow atomic.Bool
	stub := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		if failNow.Load() {
			return provider.ChatResult{}, serverError("down")
		}
		return provider.ChatResult{Content: "paid answer", Model: req.Model, FinishReason: provider.FinishStop}, nil
	}}
	spy := &budgetSpy{}
	breakers := retry.NewBreakers(1, time.Hour, nil, nil)
	e := newChatEnvWith(cloudEntry(), stub, func(h *internalapi.ChatHandler) {
		h.WithBudget(spy, internalBudgetDefaults, internalBudgetTTL).WithRetry(retry.New(retry.Policy{MaxAttempts: 1}, breakers))
	})

	if first := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))); first.Content != "paid answer" {
		t.Fatalf("first = %+v", first)
	}
	// An unkeyed call that fails opens the breaker (threshold 1), and the next one is refused.
	failNow.Store(true)
	serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
	assertAPIError(t, serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", ""))),
		http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, "")
	reqsBefore := len(spy.requests())
	spy.mu.Lock()
	spy.refuse = exhaustedBudget
	spy.mu.Unlock()

	got := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))
	if !got.Replayed || got.Content != "paid answer" {
		t.Errorf("replay = %+v, want the stored answer", got)
	}
	if n := len(spy.requests()); n != reqsBefore {
		t.Errorf("reservations = %d, want %d: a replay reserves nothing", n, reqsBefore)
	}
	if n := len(stub.calls()); n != 2 {
		t.Errorf("provider calls = %d, want 2 (the first request and the one that opened the breaker)", n)
	}
}

// The claim comes before the budget gate: a stored answer is replayed with the budget refusing.
func TestGenerateClaimBeforeBudgetGate(t *testing.T) {
	spy := &budgetSpy{refuse: exhaustedBudget}
	e := newChatEnvWith(cloudEntry(), &stubChat{}, func(h *internalapi.ChatHandler) {
		h.WithBudget(spy, internalBudgetDefaults, internalBudgetTTL)
	})
	e.gens.seed(fakeRecord{
		state: store.GenerationCompleted,
		result: json.RawMessage(`{"content":"stored","finish_reason":"stop","provider":"ollama","model":"m",` +
			`"usage":{"input_tokens":1,"output_tokens":2,"cache_write_tokens":0,"cache_read_tokens":0},"usage_source":"provider"}`),
	})
	got := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))
	if !got.Replayed || got.Content != "stored" || got.Usage.OutputTokens != 2 {
		t.Errorf("reply = %+v, want the stored result", got)
	}
	if n := len(spy.requests()); n != 0 {
		t.Errorf("reservations = %d, want 0", n)
	}
}

// For a keyed request the finish happens before the first byte of the reply; for an unkeyed
// one the reply comes first.
func TestGenerateStoredBeforeReply(t *testing.T) {
	t.Run("keyed", func(t *testing.T) {
		rr := httptest.NewRecorder()
		var seen struct {
			calls   int
			bodyLen int
			flushed bool
		}
		e := newChatEnv(localEntry(), &stubChat{})
		e.gens.beforeFinish = func() {
			seen.calls++
			seen.bodyLen, seen.flushed = rr.Body.Len(), rr.Flushed
		}
		e.h.ServeHTTP(rr, keyedRequest(t.Context(), internalChatBody("generate", "")))
		if seen.calls != 1 || seen.bodyLen != 0 || seen.flushed || rr.Code != http.StatusOK || rr.Body.Len() == 0 {
			t.Errorf("at the finish: %+v; reply status %d, %d bytes; want the finish first and a reply after it",
				seen, rr.Code, rr.Body.Len())
		}
	})
	t.Run("failure, keyed", func(t *testing.T) {
		rr := httptest.NewRecorder()
		bodyLen := -1
		e := newChatEnv(localEntry(), failingWith(serverError("boom")))
		e.gens.beforeFinish = func() { bodyLen = rr.Body.Len() }
		e.h.ServeHTTP(rr, keyedRequest(t.Context(), internalChatBody("generate", "")))
		if bodyLen != 0 || rr.Code != http.StatusServiceUnavailable {
			t.Errorf("body at the finish = %d bytes, status %d; want 0 and 503 after it", bodyLen, rr.Code)
		}
	})
	t.Run("unkeyed", func(t *testing.T) {
		rr := httptest.NewRecorder()
		rec := &replyRecorder{rr: rr}
		route := provider.Route{Entry: localEntry(), Adapter: &stubChat{}}
		h := chatChain(internalapi.NewChat(fixedChatConfig(route, route, 10*time.Second), rec, &fakeObserver{},
			slog.New(slog.DiscardHandler)).WithGenerations(&fakeGenerations{}))
		h.ServeHTTP(rr, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if rec.calls != 1 || rec.bodyLen == 0 || !rec.flushed {
			t.Errorf("at the record: %+v; want the reply complete and flushed first", rec)
		}
	})
}

// A keyed call outlives a client that leaves, until its deadline, and its result is stored
// for the retry. An unkeyed call is cancelled.
func TestGenerateClientDisconnect(t *testing.T) {
	for _, keyed := range []bool{true, false} {
		name := "unkeyed"
		if keyed {
			name = "keyed"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// The error of the call's context right after the client left.
			var callErr atomic.Pointer[error]
			e := newChatEnv(localEntry(), &stubChat{fn: func(callCtx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
				cancel()
				ctxErr := callCtx.Err()
				callErr.Store(&ctxErr)
				if ctxErr != nil {
					return provider.ChatResult{}, provider.FromContext(callCtx, "ollama")
				}
				return provider.ChatResult{Content: "kept", Model: req.Model, FinishReason: provider.FinishStop}, nil
			}})

			var req *http.Request
			if keyed {
				req = keyedRequest(ctx, internalChatBody("generate", ""))
			} else {
				req = newChatRequest(ctx, internalChatBody("generate", ""))
			}
			rr := serve(e.h, req)
			if rr.Body.Len() != 0 {
				t.Errorf("body = %q, want nothing written for a client that left", rr.Body)
			}
			got := *callErr.Load()
			if keyed {
				if got != nil {
					t.Errorf("the call's context after the disconnect = %v, want it alive", got)
				}
				rec, _ := e.gens.get()
				if rec.state != store.GenerationCompleted {
					t.Fatalf("record = %+v, want completed", rec)
				}
				if fin := e.gens.finishCalls(); len(fin) != 1 || fin[0].ctxErr != nil || fin[0].attempt == nil {
					t.Errorf("finish = %+v, want one with a live context and the attempt", fin)
				}
				again := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))
				if !again.Replayed || again.Content != "kept" {
					t.Errorf("retry = %+v, want the replay of the call that outlived its client", again)
				}
				if n := len(e.stub.calls()); n != 1 {
					t.Errorf("provider calls = %d, want 1", n)
				}
				return
			}
			if !errors.Is(got, context.Canceled) {
				t.Errorf("the call's context after the disconnect = %v, want Canceled", got)
			}
			if n := len(e.gens.finishCalls()) + e.gens.claimCount(); n != 0 {
				t.Errorf("generation store calls = %d, want 0 without the hash headers", n)
			}
		})
	}
}

// A client that leaves between the claim and the call: nothing is paid, the claim is
// released as a retryable failure and the next request runs.
func TestGenerateClientGoneAfterClaim(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newChatEnv(localEntry(), answering())
	e.gens.afterClaim = cancel

	rr := serve(e.h, keyedRequest(ctx, internalChatBody("generate", "")))
	if rr.Body.Len() != 0 {
		t.Errorf("body = %q, want nothing", rr.Body)
	}
	e.assertNoAttempt(t)
	rec, _ := e.gens.get()
	if rec.state != store.GenerationFailed || !rec.retryable || rec.errorCode != apierror.CodeProviderUnavailable {
		t.Errorf("record = %+v, want a retryable provider_unavailable failure", rec)
	}
	if fin := e.gens.finishCalls(); len(fin) != 1 || fin[0].attempt != nil {
		t.Errorf("finish calls = %+v, want one release without an attempt", fin)
	}
	e.gens.afterClaim = nil
	if got := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))); got.Replayed {
		t.Errorf("retry = %+v, want a new call", got)
	}
}

// A client that left before the request began gets no claim at all.
func TestGenerateClientGoneBeforeClaim(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e := newChatEnv(localEntry(), &stubChat{})
	if rr := serve(e.h, keyedRequest(ctx, internalChatBody("generate", ""))); rr.Body.Len() != 0 {
		t.Errorf("body = %q, want nothing", rr.Body)
	}
	if n := e.gens.claimCount(); n != 0 {
		t.Errorf("claims = %d, want 0", n)
	}
	e.assertNoAttempt(t)
}

// Of two attempts, the first goes through RecordAttempt and the last only through the finish;
// each is logged and counted once.
func TestGenerateRetriedAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubChat{}
		stub.fn = func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
			if provider.AttemptFromContext(ctx) == 1 {
				return provider.ChatResult{}, serverError("boom")
			}
			return provider.ChatResult{Content: "second", Model: req.Model, FinishReason: provider.FinishStop}, nil
		}
		e := newChatEnvWith(localEntry(), stub, func(h *internalapi.ChatHandler) { h.WithRetry(retrier(nil)) })
		got := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))
		if got.Content != "second" {
			t.Fatalf("reply = %+v", got)
		}
		wantRows(t, e.rec, store.OutcomeError)
		fin := e.gens.finishCalls()
		if len(fin) != 1 || fin[0].attempt == nil || fin[0].attempt.Usage.Attempt != 2 ||
			fin[0].attempt.Usage.Outcome != store.OutcomeSuccess || fin[0].attempt.Audit.Attempt != 2 ||
			fin[0].attempt.Audit.Outcome != store.OutcomeSuccess {
			t.Errorf("finish = %+v, want one with attempt 2, a success", fin)
		}
		if n := len(logRecords(t, e.logs, "internal chat attempt")); n != 2 {
			t.Errorf("attempt log lines = %d, want 2", n)
		}
		if obs := e.obs.all(); len(obs) != 2 || obs[0].result == "success" || obs[1].result != "success" {
			t.Errorf("observations = %+v, want an error and a success", obs)
		}
	})
}

// The record of the last attempt carries what the usage row needs, on a keyed success.
func TestGenerateFinishAttempt(t *testing.T) {
	e := newChatEnv(localEntry(), answering())
	serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
	fin := e.gens.finishCalls()
	if len(fin) != 1 || fin[0].attempt == nil || !fin[0].committed {
		t.Fatalf("finish = %+v, want one committed with an attempt", fin)
	}
	a := fin[0].attempt
	if a.Usage.RequestID != testRequestID || a.Usage.Operation != "generate" || a.Usage.Outcome != store.OutcomeSuccess ||
		a.Usage.InputTokens != 7 || a.Usage.OutputTokens != 3 || a.Usage.CacheWriteTokens != 1 || a.Usage.CacheReadTokens != 2 ||
		a.Audit.RequestID != testRequestID || a.Audit.Outcome != store.OutcomeSuccess ||
		!bytes.Equal(a.Audit.PromptSHA256, provider.PromptHash(internalChatBodyMessages)) {
		t.Errorf("attempt = %+v, want the usage, the audit event and the prompt hash of the call", a)
	}
	if fin[0].outcome.Retryable || fin[0].outcome.ErrorCode != "" {
		t.Errorf("outcome = %+v, want a result", fin[0].outcome)
	}
}

// A lease lost during the call: the own result is never returned; the record of the new
// holder is answered, and the attempt is still handed to the store.
func TestGenerateLeaseLost(t *testing.T) {
	winner := json.RawMessage(`{"content":"winner","finish_reason":"stop","provider":"ollama","model":"m",` +
		`"usage":{"input_tokens":1,"output_tokens":1,"cache_write_tokens":0,"cache_read_tokens":0},"usage_source":"provider"}`)
	cases := map[string]struct {
		other func(e *chatEnv)
		check func(t *testing.T, rr *httptest.ResponseRecorder)
	}{
		"another holder completed": {
			other: func(e *chatEnv) {
				e.gens.update(func(r *fakeRecord) {
					r.token, r.state, r.leaseUntil, r.result, r.metadata = [16]byte{9}, store.GenerationCompleted, time.Time{}, winner, json.RawMessage(`{"w":1}`)
				})
			},
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				got := decodeReply(t, rr)
				if !got.Replayed || got.Content != "winner" || string(got.ClientMetadata) != `{"w":1}` {
					t.Errorf("reply = %+v, want the winner's, replayed", got)
				}
			},
		},
		"another holder still running": {
			other: func(e *chatEnv) {
				e.gens.update(func(r *fakeRecord) { r.token, r.leaseUntil = [16]byte{9}, time.Now().Add(time.Minute) })
			},
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				assertAPIError(t, rr, http.StatusConflict, apierror.TypeInvalidRequest, apierror.CodeRequestInProgress, true, "")
			},
		},
		"the record is gone": {
			other: func(e *chatEnv) { e.gens.remove() },
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				assertAPIError(t, rr, http.StatusConflict, apierror.TypeInvalidRequest, apierror.CodeRequestInProgress, true, "")
				if got := rr.Header().Get("Retry-After"); got != "1" {
					t.Errorf("Retry-After = %q, want 1", got)
				}
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
				return provider.ChatResult{Content: "own result", FinishReason: provider.FinishStop}, nil
			}})
			e.gens.beforeFinish = func() { tc.other(e) }
			rr := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
			tc.check(t, rr)
			if strings.Contains(rr.Body.String(), "own result") {
				t.Errorf("the dropped result was returned: %s", rr.Body)
			}
			fin := e.gens.finishCalls()
			if len(fin) != 1 || fin[0].committed || fin[0].attempt == nil {
				t.Errorf("finish = %+v, want one that did not commit, with its attempt", fin)
			}
			if n := len(logRecords(t, e.logs, "generation lease lost, outcome dropped")); n != 1 {
				t.Errorf("lease lost warnings = %d, want 1", n)
			}
		})
	}
}

// A failing finish after a paid success still returns the answer; the record stays
// processing, and the failure is logged without the content.
func TestGenerateFinishFails(t *testing.T) {
	const secret = "PAID-CONTENT-MARKER"
	e := newChatEnv(localEntry(), &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{Content: secret, FinishReason: provider.FinishStop}, nil
	}})
	e.gens.finishErr = errors.New("commit failed")
	got := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))
	if got.Replayed || got.Content != secret {
		t.Errorf("reply = %+v, want the paid answer, replayed false", got)
	}
	if rec, _ := e.gens.get(); rec.state != store.GenerationProcessing {
		t.Errorf("record state = %q, want processing until the lease ends", rec.state)
	}
	if n := len(e.gens.finishCalls()); n != 1 {
		t.Errorf("finish calls = %d, want 1: no second write is tried", n)
	}
	errs := logRecords(t, e.logs, "generation outcome and attempt not stored")
	if len(errs) != 1 || errs[0]["level"] != "ERROR" || !strings.Contains(e.logs.String(), "commit failed") {
		t.Errorf("error logs = %v\n%s", errs, e.logs)
	}
	if strings.Contains(e.logs.String(), secret) {
		t.Errorf("logs hold the content:\n%s", e.logs)
	}
}

// A failing finish after a provider failure still returns the mapped error.
func TestGenerateFinishFailsAfterFailure(t *testing.T) {
	e := newChatEnv(localEntry(), failingWith(serverError("boom")))
	e.gens.finishErr = errors.New("commit failed")
	assertAPIError(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))),
		http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, false, "")
}

// A claim that fails is a retryable 503 and calls no provider.
func TestGenerateClaimFails(t *testing.T) {
	e := newChatEnv(localEntry(), &stubChat{})
	e.gens.claimErr = errors.New("connection refused")
	rr := serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
	env := assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true, "")
	if env.Error.Details["dependency"] != "postgres" {
		t.Errorf("details = %v, want dependency postgres", env.Error.Details)
	}
	e.assertNoAttempt(t)
	if n := len(e.gens.finishCalls()); n != 0 {
		t.Errorf("finish calls = %d, want 0", n)
	}
	if strings.Contains(rr.Body.String(), "connection refused") {
		t.Errorf("the store's error reached the body: %s", rr.Body)
	}
	if n := len(logRecords(t, e.logs, "generation claim failed")); n != 1 {
		t.Errorf("claim error logs = %d, want 1", n)
	}
}

// A claim that is still running when the request deadline passes is a retryable 504, not a
// 503, and no provider is called.
func TestGenerateClaimDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newChatEnv(localEntry(), &stubChat{})
		e.gens.onClaim = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		req := keyedRequest(t.Context(), internalChatBody("generate", ""))
		req.Header.Set(internalapi.DeadlineHeader, "1000")
		assertAPIError(t, serve(e.h, req), http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, true, "")
		e.assertNoAttempt(t)
	})
}

// A panic in the adapter must not leave the claim processing.
func TestGeneratePanicReleasesClaim(t *testing.T) {
	e := newChatEnv(localEntry(), &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		panic("adapter bug")
	}})
	func() {
		defer func() { _ = recover() }()
		serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", "")))
	}()
	rec, ok := e.gens.get()
	if !ok || rec.state == store.GenerationProcessing || (rec.state == store.GenerationFailed && !rec.retryable) {
		t.Errorf("record = %+v, want it released as a retryable failure", rec)
	}
}

// A request with the hash headers and no store wired is a wiring bug: a 503, never a
// silent unkeyed call.
func TestGenerateWithoutStore(t *testing.T) {
	stub := &stubChat{}
	logs := &bytes.Buffer{}
	route := provider.Route{Entry: localEntry(), Adapter: stub}
	h := chatChain(internalapi.NewChat(fixedChatConfig(route, route, 10*time.Second), &fakeRecorder{}, &fakeObserver{},
		slog.New(slog.NewJSONHandler(logs, nil))))
	assertAPIError(t, serve(h, keyedRequest(t.Context(), internalChatBody("generate", ""))),
		http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true, "")
	if n := len(stub.calls()); n != 0 {
		t.Errorf("provider calls = %d, want 0", n)
	}
	if !strings.Contains(logs.String(), `"level":"ERROR"`) {
		t.Errorf("no ERROR log line:\n%s", logs)
	}
}

// Without the hash headers the generation store is never touched, and condense never claims.
func TestUnkeyedRequestsSkipTheStore(t *testing.T) {
	for _, op := range []string{"generate", "condense"} {
		t.Run(op, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			decodeReply(t, serve(e.h, newChatRequest(t.Context(), internalChatBody(op, ""))))
			if e.gens.claimCount()+len(e.gens.finishCalls())+e.gens.lookupCount() != 0 {
				t.Error("the generation store was used without the hash headers")
			}
			if n := len(e.rec.all()); n != 1 {
				t.Errorf("RecordAttempt calls = %d, want 1", n)
			}
		})
	}
}

// A keyed request on condense is refused before any claim.
func TestCondenseWithHashesDoesNotClaim(t *testing.T) {
	e := newChatEnv(localEntry(), &stubChat{})
	req := keyedRequest(t.Context(), internalChatBody("condense", ""))
	assertAPIError(t, serve(e.h, req), http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeInvalidRequest,
		false, keyHashHeader)
	if n := e.gens.claimCount(); n != 0 {
		t.Errorf("claims = %d, want 0", n)
	}
}

// client_metadata is measured, returned and stored as the same canonical bytes, so a
// duplicate key cannot carry more than the limit past the check.
func TestGenerateClientMetadataCanonical(t *testing.T) {
	big := strings.Repeat("a", 18<<10)
	cases := map[string]struct {
		metadata string
		want     string
	}{
		"duplicate key with 18 KiB first": {`{"k":"` + big + `","k":""}`, `{"k":""}`},
		"last duplicate wins":             {`{"k":"a","k":"b"}`, `{"k":"b"}`},
		"keys sorted, no whitespace":      {"{ \"b\" : 1,\n \"a\" : [ 1 , 2 ] }", `{"a":[1,2],"b":1}`},
		"escapes decoded":                 {`{"k":"\u0061<>&"}`, `{"k":"a<>&"}`},
		"number kept":                     {`{"n":1e400,"m":123456789012345678901234567890}`, `{"m":123456789012345678901234567890,"n":1e400}`},
		"empty object":                    {`{}`, `{}`},
	}
	for name, tc := range cases {
		for _, keyed := range []bool{true, false} {
			t.Run(name+map[bool]string{true: ", keyed", false: ", unkeyed"}[keyed], func(t *testing.T) {
				e := newChatEnv(localEntry(), &stubChat{})
				body := internalChatBody("generate", `"client_metadata":`+tc.metadata)
				req := newChatRequest(t.Context(), body)
				if keyed {
					req = keyedRequest(t.Context(), body)
				}
				got := decodeReply(t, serve(e.h, req))
				// The reply writer escapes <, > and & in a raw value, so compare the values; the
				// stored bytes below are compared exactly.
				if !reflect.DeepEqual(decodeExact(t, got.ClientMetadata), decodeExact(t, []byte(tc.want))) {
					t.Errorf("response client_metadata = %.80s, want %s", got.ClientMetadata, tc.want)
				}
				if !keyed {
					return
				}
				rec, _ := e.gens.get()
				if string(rec.metadata) != tc.want {
					t.Errorf("stored client_metadata = %.80s, want %s", rec.metadata, tc.want)
				}
				replay := decodeReply(t, serve(e.h, keyedRequest(t.Context(), internalChatBody("generate", ""))))
				if !reflect.DeepEqual(decodeExact(t, replay.ClientMetadata), decodeExact(t, []byte(tc.want))) {
					t.Errorf("replayed client_metadata = %.80s, want %s", replay.ClientMetadata, tc.want)
				}
			})
		}
	}
}

// No hash, message text or metadata reaches a log line on any keyed path.
func TestGenerationLogsHoldNoContent(t *testing.T) {
	const (
		msgMarker  = "MSGMARKER-5d21"
		metaMarker = "METAMARKER-77ce"
		resMarker  = "RESULTMARKER-0b9f"
	)
	markers := []string{msgMarker, metaMarker, resMarker, testKeyHash, testRequestHash}
	body := `{"operation":"generate","max_output_tokens":64,"messages":[{"role":"user","content":"` + msgMarker +
		`"}],"client_metadata":{"m":"` + metaMarker + `"}}`
	storedResult := json.RawMessage(`{"content":"` + resMarker + `","finish_reason":"stop","provider":"ollama","model":"m",` +
		`"usage":{"input_tokens":1,"output_tokens":1,"cache_write_tokens":0,"cache_read_tokens":0},"usage_source":"provider"}`)
	ok := func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{Content: resMarker, FinishReason: provider.FinishStop}, nil
	}
	cases := map[string]struct {
		setup func(e *chatEnv)
		fn    func(context.Context, provider.ChatRequest) (provider.ChatResult, error)
	}{
		"first call": {fn: ok},
		"replay": {setup: func(e *chatEnv) {
			e.gens.seed(fakeRecord{state: store.GenerationCompleted, result: storedResult, metadata: json.RawMessage(`{"m":"` + metaMarker + `"}`)})
		}},
		"in progress": {setup: func(e *chatEnv) {
			e.gens.seed(fakeRecord{state: store.GenerationProcessing, token: [16]byte{1}, leaseUntil: time.Now().Add(time.Hour)})
		}},
		"key reuse": {setup: func(e *chatEnv) {
			e.gens.seed(fakeRecord{state: store.GenerationProcessing, requestHash: strings.Repeat("0f", 32), token: [16]byte{1}, leaseUntil: time.Now().Add(time.Hour)})
		}},
		"claim fails":  {setup: func(e *chatEnv) { e.gens.claimErr = errors.New("db down") }},
		"finish fails": {fn: ok, setup: func(e *chatEnv) { e.gens.finishErr = errors.New("db down") }},
		"lease lost": {fn: ok, setup: func(e *chatEnv) {
			e.gens.beforeFinish = func() {
				e.gens.update(func(r *fakeRecord) {
					r.token, r.state, r.result, r.leaseUntil = [16]byte{9}, store.GenerationCompleted, storedResult, time.Time{}
				})
			}
		}},
		"provider failure": {fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, provider.FromStatus("ollama", 400, "", "invalid prompt: "+msgMarker)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{fn: tc.fn})
			if tc.setup != nil {
				tc.setup(e)
			}
			serve(e.h, keyedRequest(t.Context(), body))
			for _, m := range markers {
				if strings.Contains(e.logs.String(), m) {
					t.Errorf("logs contain %q:\n%s", m, e.logs)
				}
			}
		})
	}
}
