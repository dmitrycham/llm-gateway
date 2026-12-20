package internalapi_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The budget defaults and the reservation TTL that the test handlers get from WithBudget.
var internalBudgetDefaults = store.Limits{USD: "3"}

const internalBudgetTTL = 4 * time.Minute

// budgetSpy is the Budgeter fake: it records every reservation request and answers with a
// fresh ID, or with refuse's error when it returns one (call is 1-based).
type budgetSpy struct {
	mu       sync.Mutex
	reqs     []store.ReserveRequest
	defaults []store.Limits
	ids      []uuid.UUID
	refuse   func(call int) error
	// afterReserve runs after a successful reservation, outside the lock: a test ends the
	// request there, as a slow reservation would.
	afterReserve func()
	released     []uuid.UUID
	// lostCommit returns an error for that call (1-based) together with a fresh ID: Reserve
	// could not tell whether its COMMIT took effect. The ID is in lost.
	lostCommit func(call int) error
	lost       []uuid.UUID
}

func (b *budgetSpy) Reserve(_ context.Context, r store.ReserveRequest, d store.Limits) (uuid.UUID, error) {
	b.mu.Lock()
	b.reqs = append(b.reqs, r)
	b.defaults = append(b.defaults, d)
	if b.refuse != nil {
		if err := b.refuse(len(b.reqs)); err != nil {
			b.mu.Unlock()
			return uuid.Nil, err
		}
	}
	if b.lostCommit != nil {
		if err := b.lostCommit(len(b.reqs)); err != nil {
			id := uuid.Must(uuid.NewV7())
			b.lost = append(b.lost, id)
			b.mu.Unlock()
			return id, err
		}
	}
	id := uuid.Must(uuid.NewV7())
	b.ids = append(b.ids, id)
	after := b.afterReserve
	b.mu.Unlock()
	if after != nil {
		after()
	}
	return id, nil
}

func (b *budgetSpy) ReleaseReservation(_ context.Context, id uuid.UUID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = append(b.released, id)
	return nil
}

func (b *budgetSpy) releases() []uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uuid.UUID(nil), b.released...)
}

func (b *budgetSpy) lostIDs() []uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uuid.UUID(nil), b.lost...)
}

func (b *budgetSpy) requests() []store.ReserveRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]store.ReserveRequest(nil), b.reqs...)
}

func (b *budgetSpy) issued() []uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uuid.UUID(nil), b.ids...)
}

func exhaustedBudget(int) error { return &store.BudgetExceededError{Scope: store.ScopeWorkspace} }

func storeDown(int) error { return errors.New("connection refused") }

// budgetEnv is the internal chat over the real router, as routedEnv, with a budgeter:
// "local" (ollama) falls back to "cloud" (anthropic), "cloud" has no fallback, "cloud-first"
// (cloud) falls back to "local", and the rule "auto" picks by length.
type budgetEnv struct {
	*chatEnv
	local, cloud *stubChat
	spy          *budgetSpy
}

func newBudgetEnv(t *testing.T, alias string, local, cloud *stubChat, spy *budgetSpy) *budgetEnv {
	t.Helper()
	maxOut := 512
	cat := catalog.Catalog{
		Models: []catalog.Entry{
			{
				Alias: "local", Provider: catalog.ProviderOllama, ProviderModel: "local-model",
				Capabilities: []string{}, Fallback: "cloud",
			},
			{
				Alias: "cloud", Provider: catalog.ProviderAnthropic, ProviderModel: "cloud-model",
				Capabilities: []string{}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
			},
			{
				Alias: "cloud-first", Provider: catalog.ProviderAnthropic, ProviderModel: "cloud-first-model",
				Capabilities: []string{}, Locality: catalog.LocalityCloud, DefaultMaxOutputTokens: &maxOut,
				Fallback: "solo-local",
			},
			{Alias: "solo-local", Provider: catalog.ProviderOllama, ProviderModel: "solo-model", Capabilities: []string{}},
		},
		Rules: []catalog.Rule{{Alias: "auto", Local: "local", Cloud: "cloud"}},
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderOllama: local, catalog.ProviderAnthropic: cloud,
	})
	if err != nil {
		t.Fatal(err)
	}
	e := &chatEnv{rec: &fakeRecorder{}, obs: &fakeObserver{}, logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := internalapi.NewChat(internalapi.ChatConfig{
		Router:        routing.New(cat, reg, internalThreshold),
		CondenseModel: alias, GenerateModel: alias, MaxDeadline: 10 * time.Second,
	}, e.rec, e.obs, logger).WithRetry(retrier(nil))
	if spy != nil {
		h = h.WithBudget(spy, internalBudgetDefaults, internalBudgetTTL)
	}
	e.h = chatChain(h)
	return &budgetEnv{chatEnv: e, local: local, cloud: cloud, spy: spy}
}

// cloudStub answers like a cloud model that reports its usage.
func cloudStub() *stubChat {
	return &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{
			Content: "c", Provider: catalog.ProviderAnthropic, Model: req.Model, FinishReason: provider.FinishStop,
			Usage: provider.Usage{InputTokens: 3, OutputTokens: 2}, UsageSource: provider.UsageFromProvider,
		}, nil
	}}
}

// forbiddenStub fails the test when it is called.
func forbiddenStub(t *testing.T) *stubChat {
	t.Helper()
	return &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		t.Errorf("model %q was called", req.Model)
		return provider.ChatResult{}, errors.New("must not be called")
	}}
}

func failing(err error) *stubChat {
	return &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, err
	}}
}

// AC2: an exhausted workspace budget answers 402 on both operations; no provider is called
// and no usage row is written (the internal route writes no blocked event either).
func TestInternalBudgetRefusalAnswers402(t *testing.T) {
	for _, op := range []string{"condense", "generate"} {
		t.Run(op, func(t *testing.T) {
			spy := &budgetSpy{refuse: exhaustedBudget}
			e := newBudgetEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(op, "")))
			env := assertAPIError(t, rr, http.StatusPaymentRequired, apierror.TypeInsufficientQuota,
				apierror.CodeBudgetExceeded, false, "")
			if env.Error.Details["scope"] != store.ScopeWorkspace {
				t.Errorf("details = %v, want scope workspace", env.Error.Details)
			}
			if rows := e.rec.all(); len(rows) != 0 {
				t.Errorf("RecordAttempt calls = %+v, want none", rows)
			}
			if got := len(spy.requests()); got != 1 {
				t.Errorf("reservation attempts = %d, want 1", got)
			}
		})
	}
}

// A refusal of a retry ends the request with 402; the failed first attempt keeps its row.
func TestInternalBudgetRefusalOfRetry(t *testing.T) {
	spy := &budgetSpy{refuse: func(call int) error {
		if call == 2 {
			return exhaustedBudget(call)
		}
		return nil
	}}
	e := newBudgetEnv(t, "cloud", forbiddenStub(t), failing(serverError("boom")), spy)
	rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
	assertAPIError(t, rr, http.StatusPaymentRequired, apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, false, "")
	wantRows(t, e.rec, store.OutcomeError)
	row := e.rec.all()[0].usage
	if ids := spy.issued(); len(ids) != 1 || row.ReservationID != (uuid.NullUUID{UUID: ids[0], Valid: true}) || row.ChargeReserved {
		t.Errorf("usage row = %+v, issued %v; want the first attempt's reservation at its real usage", row, ids)
	}
}

// AC3: the refusal of a cloud candidate falls back to the local model, which answers 200.
func TestInternalBudgetRefusalFallsBackToLocal(t *testing.T) {
	cases := map[string]string{
		"catalog fallback": "cloud-first",
		"auto rule, long":  "auto",
	}
	for name, alias := range cases {
		t.Run(name, func(t *testing.T) {
			spy := &budgetSpy{refuse: exhaustedBudget}
			e := newBudgetEnv(t, alias, &stubChat{}, forbiddenStub(t), spy)
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
			if alias == "auto" {
				rr = serve(e.h, newChatRequest(t.Context(),
					fmt.Sprintf(`{"operation":"generate","max_output_tokens":64,"messages":[{"role":"user","content":%q}]}`,
						strings.Repeat("a", internalThreshold+1))))
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d, body %s; want the local model's answer", rr.Code, rr.Body)
			}
			rows := e.rec.all()
			if len(rows) == 0 {
				t.Fatal("no usage row")
			}
			for _, r := range rows {
				if r.usage.Provider != catalog.ProviderOllama || r.usage.ReservationID.Valid || r.usage.ChargeReserved {
					t.Errorf("usage row = %+v, want an unreserved local attempt", r.usage)
				}
				if r.usage.Attempt != 1 {
					t.Errorf("attempt = %d, want the local attempt numbered 1 (the refusal is not an attempt)", r.usage.Attempt)
				}
			}
			if n := len(e.cloud.calls()); n != 0 {
				t.Errorf("cloud calls = %d", n)
			}
		})
	}
}

// A store failure of the reservation is 503 dependency_unavailable, repeatable only when
// no earlier attempt was made.
func TestInternalBudgetStoreFailure(t *testing.T) {
	t.Run("first attempt: safe to repeat", func(t *testing.T) {
		e := newBudgetEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), &budgetSpy{refuse: storeDown})
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		env := assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true, "")
		if env.Error.Details["dependency"] != "postgres" {
			t.Errorf("details = %v", env.Error.Details)
		}
		if rows := e.rec.all(); len(rows) != 0 {
			t.Errorf("RecordAttempt calls = %+v, want none", rows)
		}
	})
	t.Run("after an earlier attempt: not safe", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newBudgetEnv(t, "local", failing(serverError("boom")), forbiddenStub(t), &budgetSpy{refuse: storeDown})
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
			assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, false, "")
			wantRows(t, e.rec, store.OutcomeError, store.OutcomeError, store.OutcomeError)
		})
	})
	t.Run("a local fallback still answers", func(t *testing.T) {
		e := newBudgetEnv(t, "cloud-first", &stubChat{}, forbiddenStub(t), &budgetSpy{refuse: storeDown})
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rr.Code, rr.Body)
		}
	})
}

// LGW-68: a reservation whose COMMIT reply was lost is released by the gate, and the client
// gets the same reply as for a store failure without an ID.
func TestInternalBudgetLostCommit(t *testing.T) {
	lostCommit := func(int) error { return errors.New("store: reserve: conn closed") }
	t.Run("no other candidate: same 503 as without an ID, one release", func(t *testing.T) {
		withID := &budgetSpy{lostCommit: lostCommit}
		e := newBudgetEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), withID)
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		env := assertAPIError(t, rr, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true, "")
		if env.Error.Details["dependency"] != "postgres" {
			t.Errorf("details = %v", env.Error.Details)
		}
		if got, want := withID.releases(), withID.lostIDs(); len(want) != 1 || len(got) != 1 || got[0] != want[0] {
			t.Errorf("released = %v, want exactly the lost %v", got, want)
		}
		if rows := e.rec.all(); len(rows) != 0 {
			t.Errorf("RecordAttempt calls = %+v, want none", rows)
		}

		plain := &budgetSpy{refuse: storeDown}
		e2 := newBudgetEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), plain)
		rr2 := serve(e2.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if rr.Code != rr2.Code || rr.Body.String() != rr2.Body.String() {
			t.Errorf("reply with an ID: %d %s\nreply without: %d %s", rr.Code, rr.Body, rr2.Code, rr2.Body)
		}
		if n := len(plain.releases()); n != 0 {
			t.Errorf("releases without an ID = %d, want 0", n)
		}
	})
	t.Run("local fallback answers 200, one release, row without a reservation", func(t *testing.T) {
		spy := &budgetSpy{lostCommit: lostCommit}
		e := newBudgetEnv(t, "cloud-first", &stubChat{}, forbiddenStub(t), spy)
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rr.Code, rr.Body)
		}
		if got, want := spy.releases(), spy.lostIDs(); len(want) != 1 || len(got) != 1 || got[0] != want[0] {
			t.Errorf("released = %v, want exactly the lost %v", got, want)
		}
		rows := e.rec.all()
		if len(rows) == 0 {
			t.Fatal("no usage row")
		}
		for _, r := range rows {
			if r.usage.Provider != catalog.ProviderOllama || r.usage.ReservationID.Valid {
				t.Errorf("usage row = %+v, want an unreserved local attempt", r.usage)
			}
		}
	})
}

// The reservation is made for the X-Workspace-ID workspace, without an application, with
// the request's max_output_tokens as the output bound.
func TestInternalBudgetReserveRequest(t *testing.T) {
	for _, op := range []string{"condense", "generate"} {
		t.Run(op, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newBudgetEnv(t, "cloud", forbiddenStub(t), cloudStub(), spy)
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(op, "")))
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rr.Code, rr.Body)
			}
			reqs := spy.requests()
			if len(reqs) != 1 {
				t.Fatalf("reservations = %d, want 1", len(reqs))
			}
			r, ws := reqs[0], uuid.MustParse(testWorkspaceID)
			if r.Scope != store.ScopeWorkspace || r.ScopeID != ws || r.WorkspaceID != ws || r.ApplicationID.Valid ||
				r.RequestID != testRequestID || r.Operation != op ||
				r.Provider != catalog.ProviderAnthropic || r.Model != "cloud-model" || r.Attempt != 1 {
				t.Errorf("ReserveRequest = %+v", r)
			}
			// 16 per request, 8 per message and the 11 bytes of "hello there"; max_output_tokens is 64.
			if r.InputTokens != 16+8+11 || r.OutputTokens != 64 {
				t.Errorf("input %d, output %d; want %d, 64", r.InputTokens, r.OutputTokens, 16+8+11)
			}
			if r.TTL != internalBudgetTTL || spy.defaults[0] != internalBudgetDefaults {
				t.Errorf("TTL %s, defaults %+v; want %s, %+v", r.TTL, spy.defaults[0], internalBudgetTTL, internalBudgetDefaults)
			}
			row := e.rec.all()[0].usage
			if ids := spy.issued(); row.ReservationID != (uuid.NullUUID{UUID: ids[0], Valid: true}) || row.ChargeReserved {
				t.Errorf("usage row = %+v, issued %v; want the reservation, charged at reported usage", row, ids)
			}
		})
	}
}

// What an attempt is charged follows budget.ChargeReserved; a retried attempt reserves again.
func TestInternalBudgetRetriedAttempts(t *testing.T) {
	reset := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake"}
	cases := map[string]struct {
		firstErr   error
		wantCharge bool
	}{
		"500":              {serverError("boom"), false},
		"429, not sent":    {provider.FromStatus("anthropic", http.StatusTooManyRequests, "", "slow"), false},
		"connection reset": {reset, true},
		"timeout":          {&provider.Error{Class: provider.ClassTimeout, Retryable: true, Provider: "fake"}, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				spy := &budgetSpy{}
				ok := cloudStub().fn
				cloud := &stubChat{fn: func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
					if provider.AttemptFromContext(ctx) == 1 {
						return provider.ChatResult{}, tc.firstErr
					}
					return ok(ctx, req)
				}}
				e := newBudgetEnv(t, "cloud", forbiddenStub(t), cloud, spy)
				rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
				if rr.Code != http.StatusOK {
					t.Fatalf("status %d, body %s", rr.Code, rr.Body)
				}
				wantRows(t, e.rec, store.OutcomeError, store.OutcomeSuccess)
				rows, ids := e.rec.all(), spy.issued()
				if len(ids) != 2 || ids[0] == ids[1] {
					t.Fatalf("reservations = %v, want two different ones", ids)
				}
				for i, r := range rows {
					if r.usage.ReservationID != (uuid.NullUUID{UUID: ids[i], Valid: true}) {
						t.Errorf("row %d reservation = %+v, want %s", i, r.usage.ReservationID, ids[i])
					}
				}
				if rows[0].usage.ChargeReserved != tc.wantCharge || rows[1].usage.ChargeReserved {
					t.Errorf("ChargeReserved = %v, %v; want %v, false", rows[0].usage.ChargeReserved, rows[1].usage.ChargeReserved, tc.wantCharge)
				}
			})
		})
	}
}

// A success without reported usage is charged its reservation.
func TestInternalBudgetSuccessWithoutUsage(t *testing.T) {
	cloud := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{Content: "c", Provider: "anthropic", Model: req.Model, FinishReason: provider.FinishStop}, nil
	}}
	e := newBudgetEnv(t, "cloud", forbiddenStub(t), cloud, &budgetSpy{})
	rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rr.Code, rr.Body)
	}
	if u := e.rec.all()[0].usage; !u.ReservationID.Valid || !u.ChargeReserved {
		t.Errorf("usage row = %+v, want the reservation charged in full", u)
	}
}

// Local candidates never reserve; without WithBudget nothing reserves at all.
func TestInternalBudgetLocalNeverReserves(t *testing.T) {
	t.Run("local model", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newBudgetEnv(t, "solo-local", &stubChat{}, forbiddenStub(t), spy)
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rr.Code, rr.Body)
		}
		if reqs := spy.requests(); len(reqs) != 0 {
			t.Errorf("the budget was asked for a local model: %+v", reqs)
		}
		if u := e.rec.all()[0].usage; u.ReservationID.Valid || u.ChargeReserved {
			t.Errorf("usage row = %+v, want no reservation", u)
		}
	})
	t.Run("a failed local attempt is not charged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reset := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "ollama"}
			e := newBudgetEnv(t, "solo-local", failing(reset), forbiddenStub(t), &budgetSpy{})
			serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
			rows := e.rec.all()
			if len(rows) == 0 {
				t.Fatal("no rows")
			}
			for _, r := range rows {
				if r.usage.ReservationID.Valid || r.usage.ChargeReserved {
					t.Errorf("usage row = %+v, want no reservation and no charge", r.usage)
				}
			}
		})
	})
	t.Run("no budgeter", func(t *testing.T) {
		e := newBudgetEnv(t, "cloud", forbiddenStub(t), cloudStub(), nil)
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rr.Code, rr.Body)
		}
		if u := e.rec.all()[0].usage; u.ReservationID.Valid || u.ChargeReserved {
			t.Errorf("usage row = %+v, want no reservation", u)
		}
	})
}

// The last attempt is charged by its own error: a failed connection after a possibly sent
// attempt never reached the provider and costs nothing.
func TestInternalBudgetUnsentAfterSentAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reset := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake"}
		unsent := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true, Provider: "fake"}
		cloud := &stubChat{fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
			if provider.AttemptFromContext(ctx) == 1 {
				return provider.ChatResult{}, reset
			}
			return provider.ChatResult{}, unsent
		}}
		e := newBudgetEnv(t, "cloud", forbiddenStub(t), cloud, &budgetSpy{})
		rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if rr.Code == http.StatusOK {
			t.Fatalf("status %d, want a failure", rr.Code)
		}
		rows := e.rec.all()
		if len(rows) < 2 {
			t.Fatalf("rows = %d, want at least 2", len(rows))
		}
		if !rows[0].usage.ChargeReserved {
			t.Error("the connection reset (may have been billed) is not charged its reservation")
		}
		for i, r := range rows[1:] {
			if r.usage.ChargeReserved {
				t.Errorf("attempt %d never reached the provider but is charged its reservation", i+2)
			}
		}
	})
}

// Embeddings never reserve (the embedder is local): their rows carry no reservation, so
// the store prices them by lookup, and nothing is charged at the reserved amount.
func TestEmbeddingsRecordNoReservation(t *testing.T) {
	cases := map[string]error{
		"success":          nil,
		"connection reset": &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "mock"},
		"server error":     serverError("boom"),
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &stubEmbedder{fn: func(_ context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
					if failure != nil {
						return provider.EmbeddingResult{}, failure
					}
					return goodEmbedding(req), nil
				}}
				rec := &fakeRecorder{}
				for _, op := range []string{"embed_query", "embed_document"} {
					body := fmt.Sprintf(`{"operation":%q,"texts":["hello"]}`, op)
					serve(newRetryEmbedChain(stub, rec, retrier(nil)), newValidRequest(t.Context(), body))
				}
				rows := rec.all()
				if len(rows) == 0 {
					t.Fatal("no usage rows")
				}
				for _, r := range rows {
					if r.usage.ReservationID.Valid || r.usage.ChargeReserved {
						t.Errorf("embedding usage row = %+v, want no reservation", r.usage)
					}
				}
			})
		})
	}
}
