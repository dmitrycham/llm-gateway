package chatapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The budget defaults and the reservation TTL that the test handler passes to WithBudget.
var budgetDefaults = store.Limits{USD: "7.5"}

const budgetTTL = 3 * time.Minute

// budgetSpy is the Budgeter fake. It records every reservation request and answers with a
// fresh ID, or with refuse's error when refuse is set and returns one.
type budgetSpy struct {
	mu       sync.Mutex
	reqs     []store.ReserveRequest
	defaults []store.Limits
	ids      []uuid.UUID
	refuse   func(call int, r store.ReserveRequest) error // call is 1-based
	// afterReserve runs after a successful reservation, outside the lock (a test ends the
	// request there, as a slow reservation would).
	afterReserve func()
	released     []uuid.UUID
	releaseErr   error
}

func (b *budgetSpy) Reserve(_ context.Context, r store.ReserveRequest, d store.Limits) (uuid.UUID, error) {
	b.mu.Lock()
	b.reqs = append(b.reqs, r)
	b.defaults = append(b.defaults, d)
	if b.refuse != nil {
		if err := b.refuse(len(b.reqs), r); err != nil {
			b.mu.Unlock()
			return uuid.Nil, err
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
	return b.releaseErr
}

func (b *budgetSpy) releases() []uuid.UUID {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uuid.UUID(nil), b.released...)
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

func exhausted(int, store.ReserveRequest) error {
	return &store.BudgetExceededError{Scope: store.ScopeWorkspace}
}

// cloudResult is a successful answer of the cloud model with usage from the provider.
func cloudResult(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
	res, err := fakeOK(req)
	res.UsageSource = provider.UsageFromProvider
	return res, err
}

func cloudStreamOK() *streamScript {
	return &streamScript{
		recv: words("ok"),
		res: provider.ChatResult{
			FinishReason: provider.FinishStop, Usage: provider.Usage{InputTokens: 3, OutputTokens: 2},
			UsageSource: provider.UsageFromProvider,
		},
	}
}

// postModes runs fn for a plain and for a streaming request to alias.
func postModes(t *testing.T, fn func(t *testing.T, extra string)) {
	t.Helper()
	for name, extra := range map[string]string{"plain": "", "stream": `"stream":true`} {
		t.Run(name, func(t *testing.T) { fn(t, extra) })
	}
}

type budgetError struct {
	Error struct {
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func wantDetails(t *testing.T, rec *httptest.ResponseRecorder, key, want string) {
	t.Helper()
	var b budgetError
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body, err)
	}
	if got := b.Error.Details[key]; got != want {
		t.Errorf("details.%s = %v, want %q; body %s", key, got, want, rec.Body)
	}
}

// AC2: an exhausted workspace budget answers 402 before the first byte, calls no provider,
// leaves no usage row and writes one blocked audit event.
func TestBudgetRefusalAnswers402(t *testing.T) {
	postModes(t, func(t *testing.T, extra string) {
		spy := &budgetSpy{refuse: exhausted}
		e := newRouteEnv(t, routeSetup{
			cloud: forbidden(t), cloudStream: forbiddenStream(t),
			local: forbidden(t), localStream: forbiddenStream(t), budget: spy,
		})
		rec := e.post(t, body("secondary", "hi", extra), nil)
		wantError(t, rec, http.StatusPaymentRequired, apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, "", false)
		wantDetails(t, rec, "scope", store.ScopeWorkspace)
		if ct := sent(rec).Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want a JSON error, not a stream", ct)
		}
		if n := len(e.cloud.calls()) + len(e.local.calls()); n != 0 {
			t.Errorf("provider calls = %d, want none", n)
		}
		if got := len(spy.requests()); got != 1 {
			t.Errorf("reservation attempts = %d, want 1", got)
		}

		a := e.oneBlocked(t)
		if a.Outcome != store.OutcomeBlocked || a.ErrorCode != apierror.CodeBudgetExceeded ||
			a.Operation != "chat.completions" || a.ModelAlias != "secondary" || a.Provider != catalog.ProviderAnthropic ||
			a.Model != secondaryModel || a.Locality != catalog.LocalityCloud || a.WorkspaceID != e.principal.WorkspaceID {
			t.Errorf("blocked audit event = %+v", a)
		}
		if got := e.usage.repliesAtBlockedInsert(); len(got) != 1 || got[0].status != http.StatusPaymentRequired {
			t.Errorf("replies at audit time = %+v, want the 402 already sent", got)
		}
	})
}

// A refusal of the retry of an attempt that already failed also ends the request with 402;
// the failed attempt keeps its usage row and its reservation.
func TestBudgetRefusalOfRetry(t *testing.T) {
	spy := &budgetSpy{refuse: func(call int, r store.ReserveRequest) error {
		if call == 2 {
			return exhausted(call, r)
		}
		return nil
	}}
	e := newRouteEnv(t, routeSetup{
		cloud: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, fakeStatus(http.StatusServiceUnavailable, "")
		},
		local: forbidden(t), budget: spy,
	})
	rec := e.post(t, body("secondary", "hi", ""), nil)
	wantError(t, rec, http.StatusPaymentRequired, apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, "", false)
	events := e.events(t)
	if len(events) != 1 || events[0].Attempt != 1 || events[0].Outcome != store.OutcomeError {
		t.Fatalf("usage events = %+v, want only the failed first attempt", events)
	}
	if ids := spy.issued(); len(ids) != 1 || events[0].ReservationID != (uuid.NullUUID{UUID: ids[0], Valid: true}) {
		t.Errorf("reservation of the failed attempt = %+v, issued %v", events[0].ReservationID, ids)
	}
	if events[0].ChargeReserved {
		t.Error("an attempt the provider answered with 503 is charged its reserved amount, want its real (zero) usage")
	}
	_, blocked := e.usage.recordedAudits()
	if len(blocked) != 1 || blocked[0].ErrorCode != apierror.CodeBudgetExceeded {
		t.Errorf("blocked audit events = %+v, want one budget_exceeded", blocked)
	}
}

// AC3: the refusal of a cloud candidate falls back to the local model, which answers 200;
// the refusal writes no usage row and no audit event.
func TestBudgetRefusalFallsBackToLocal(t *testing.T) {
	cases := map[string]struct{ alias, content string }{
		"catalog fallback":         {"cloud-first", "hi"},
		"auto rule, long":          {"auto", long},
		"auto rule, short":         {"auto", "hi"},
		"local first, never asked": {"primary", "hi"},
	}
	for name, tc := range cases {
		postModes(t, func(t *testing.T, extra string) {
			t.Run(name, func(t *testing.T) {
				spy := &budgetSpy{refuse: exhausted}
				e := newRouteEnv(t, routeSetup{
					local: answers, localStream: cloudStreamOK(), cloud: forbidden(t), cloudStream: forbiddenStream(t),
					budget: spy,
				})
				rec := e.post(t, body(tc.alias, tc.content, extra), nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d, body %s; want the local model's answer", rec.Code, rec.Body)
				}
				u, _ := e.oneRecord(t)
				if u.Provider != catalog.ProviderOllama || u.Model != primaryModel || u.Outcome != store.OutcomeSuccess ||
					u.Attempt != 1 {
					t.Errorf("usage row = %+v, want the local attempt, numbered 1", u)
				}
				if u.ReservationID.Valid || u.ChargeReserved {
					t.Errorf("local attempt has reservation %+v, charge %v", u.ReservationID, u.ChargeReserved)
				}
				if n := len(e.cloud.calls()); n != 0 {
					t.Errorf("cloud calls = %d", n)
				}
			})
		})
	}
}

// A store failure of the reservation is 503 dependency_unavailable: retryable only when no
// earlier attempt of the request was made.
func TestBudgetStoreFailure(t *testing.T) {
	down := func(int, store.ReserveRequest) error { return errors.New("connection refused") }
	postModes(t, func(t *testing.T, extra string) {
		t.Run("first attempt: safe to repeat", func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{
				cloud: forbidden(t), cloudStream: forbiddenStream(t), budget: &budgetSpy{refuse: down},
			})
			rec := e.post(t, body("secondary", "hi", extra), nil)
			wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, "", true)
			wantDetails(t, rec, "dependency", "postgres")
			e.noEvents(t)
		})
		t.Run("after an earlier attempt: not safe", func(t *testing.T) {
			var calls int
			e := newRouteEnv(t, routeSetup{
				local: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
					return provider.ChatResult{}, fakeStatus(http.StatusServiceUnavailable, "")
				},
				localStream: &streamScript{open: func(context.Context) error { return fakeStatus(http.StatusServiceUnavailable, "") }},
				cloud:       forbidden(t), cloudStream: forbiddenStream(t),
				budget: &budgetSpy{refuse: func(c int, r store.ReserveRequest) error { calls++; return down(c, r) }},
			})
			rec := e.post(t, body("primary", "hi", extra), nil)
			wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, "", false)
			if calls != 1 {
				t.Errorf("reservation attempts = %d, want 1 (the cloud fallback)", calls)
			}
			// The three failed local attempts were recorded; the unreserved fallback was not.
			if events := e.events(t); len(events) != 3 {
				t.Errorf("usage events = %d, want the 3 local attempts", len(events))
			}
		})
	})
	t.Run("a store failure is not a blocked audit event", func(t *testing.T) {
		e := newRouteEnv(t, routeSetup{cloud: forbidden(t), budget: &budgetSpy{refuse: down}})
		e.post(t, body("secondary", "hi", ""), nil)
		if _, blocked := e.usage.recordedAudits(); len(blocked) != 0 {
			t.Errorf("blocked audit events = %+v, want none", blocked)
		}
	})
}

// A store failure of the first cloud candidate with a local fallback falls back too: the
// gate's refusal moves on whatever its error.
func TestBudgetStoreFailureFallsBack(t *testing.T) {
	spy := &budgetSpy{refuse: func(int, store.ReserveRequest) error { return errors.New("db down") }}
	e := newRouteEnv(t, routeSetup{local: answers, cloud: forbidden(t), budget: spy})
	rec := e.post(t, body("cloud-first", "hi", ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	if u := e.oneEvent(t); u.Provider != catalog.ProviderOllama || u.ReservationID.Valid {
		t.Errorf("usage row = %+v, want the unreserved local attempt", u)
	}
}

// The reservation is made with the workspace, application, request and attempt of the
// request, the output bound of the request or of the catalog, and the handler's settings.
func TestBudgetReserveRequest(t *testing.T) {
	cases := map[string]struct {
		extra     string
		maxOutput int64
	}{
		"catalog default":       {"", 512},
		"max_tokens":            {`"max_tokens":77`, 77},
		"max_completion_tokens": {`"max_completion_tokens":99`, 99},
		// The gate caps the reservation so that input plus output cannot overflow.
		"max_tokens above int32": {`"max_tokens":3000000000`, math.MaxInt32},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newRouteEnv(t, routeSetup{cloud: cloudResult, budget: spy})
			if rec := e.post(t, body("secondary", "hello there", tc.extra), nil); rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body)
			}
			reqs := spy.requests()
			if len(reqs) != 1 {
				t.Fatalf("reservations = %d, want 1", len(reqs))
			}
			r := reqs[0]
			p := e.principal
			if r.Scope != store.ScopeWorkspace || r.ScopeID != p.WorkspaceID || r.WorkspaceID != p.WorkspaceID ||
				r.ApplicationID != (uuid.NullUUID{UUID: p.ApplicationID, Valid: true}) ||
				r.RequestID != reqID || r.Operation != "chat.completions" ||
				r.Provider != catalog.ProviderAnthropic || r.Model != secondaryModel || r.Attempt != 1 {
				t.Errorf("ReserveRequest = %+v", r)
			}
			// 16 per request, 8 per message and the 11 bytes of "hello there".
			if r.InputTokens != 16+8+11 || r.OutputTokens != tc.maxOutput {
				t.Errorf("input %d, output %d; want %d, %d", r.InputTokens, r.OutputTokens, 16+8+11, tc.maxOutput)
			}
			if r.TTL != budgetTTL {
				t.Errorf("TTL = %s, want %s", r.TTL, budgetTTL)
			}
			if d := spy.defaults[0]; d != budgetDefaults {
				t.Errorf("defaults = %+v, want %+v", d, budgetDefaults)
			}
		})
	}
}

// LGW-67: the public listener ignores X-Site-ID, valid or not: it reserves in the workspace
// only and records no site.
func TestBudgetIgnoresSiteIDHeader(t *testing.T) {
	for name, value := range map[string]string{
		"valid":     "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a",
		"malformed": "not-a-uuid",
		"empty":     "",
	} {
		t.Run(name, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newRouteEnv(t, routeSetup{cloud: cloudResult, budget: spy})
			if rec := e.post(t, body("secondary", "hello", ""), map[string]string{"X-Site-ID": value}); rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body)
			}
			reqs := spy.requests()
			if len(reqs) != 1 || reqs[0].Site != nil || reqs[0].Scope != store.ScopeWorkspace {
				t.Fatalf("reservations = %+v, want one in the workspace scope without a site", reqs)
			}
			if u := e.oneEvent(t); u.SiteID.Valid {
				t.Errorf("usage row SiteID = %+v, want NULL", u.SiteID)
			}
		})
	}
}

// The estimate counts the text that is sent: after redaction (the cloud model gets the
// redacted text), not the client's original.
func TestBudgetEstimateCountsRedactedText(t *testing.T) {
	spy := &budgetSpy{}
	e := newRouteEnv(t, routeSetup{cloud: cloudResult, budget: spy})
	if rec := e.post(t, body("secondary", "mail "+email, ""), nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	sent := e.cloud.calls()
	if len(sent) != 1 {
		t.Fatalf("cloud calls = %d", len(sent))
	}
	want := int64(16 + 8 + len(sent[0].Messages[0].Content))
	if got := spy.requests()[0].InputTokens; got != want {
		t.Errorf("InputTokens = %d, want %d (the bytes of the text sent: %q)", got, want, sent[0].Messages[0].Content)
	}
}

// The reservation ID reaches the usage row, and what the attempt is charged follows the
// rule of budget.ChargeReserved.
func TestBudgetReservationReachesUsageRow(t *testing.T) {
	t.Run("success with provider usage", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newRouteEnv(t, routeSetup{cloud: cloudResult, budget: spy})
		e.post(t, body("secondary", "hi", ""), nil)
		u := e.oneEvent(t)
		ids := spy.issued()
		if len(ids) != 1 || u.ReservationID != (uuid.NullUUID{UUID: ids[0], Valid: true}) {
			t.Errorf("ReservationID = %+v, issued %v", u.ReservationID, ids)
		}
		if u.ChargeReserved {
			t.Error("ChargeReserved = true for a success with reported usage")
		}
	})
	t.Run("success without reported usage is charged the reservation", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newRouteEnv(t, routeSetup{
			cloud: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
				res, err := fakeOK(req)
				res.Usage, res.UsageSource = provider.Usage{}, provider.UsageUnknown
				return res, err
			}, budget: spy,
		})
		e.post(t, body("secondary", "hi", ""), nil)
		if u := e.oneEvent(t); !u.ReservationID.Valid || !u.ChargeReserved {
			t.Errorf("usage row = %+v, want a reservation charged in full", u)
		}
	})
	t.Run("plain streaming success", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newRouteEnv(t, routeSetup{cloudStream: cloudStreamOK(), budget: spy})
		e.post(t, body("secondary", "hi", `"stream":true`), nil)
		u := e.oneEvent(t)
		if ids := spy.issued(); len(ids) != 1 || u.ReservationID.UUID != ids[0] || u.ChargeReserved {
			t.Errorf("usage row = %+v, issued %v", u, ids)
		}
	})
	t.Run("a stream cut after its first chunk is charged the reservation", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newRouteEnv(t, routeSetup{
			cloudStream: &streamScript{recv: wordsThen(func(context.Context) error {
				return errors.New("connection reset by peer")
			}, "partial")},
			budget: spy,
		})
		e.post(t, body("secondary", "hi", `"stream":true`), nil)
		u := e.oneEvent(t)
		if u.Outcome != store.OutcomeError || !u.ReservationID.Valid || !u.ChargeReserved {
			t.Errorf("usage row = %+v, want an error charged its reservation", u)
		}
	})
	t.Run("a stream the provider failed with a status costs nothing", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newRouteEnv(t, routeSetup{
			cloudStream: &streamScript{open: func(context.Context) error { return fakeStatus(http.StatusBadRequest, "") }},
			budget:      spy,
		})
		e.post(t, body("secondary", "hi", `"stream":true`), nil)
		u := e.oneEvent(t)
		if !u.ReservationID.Valid || u.ChargeReserved {
			t.Errorf("usage row = %+v, want a reservation that settles at real (zero) usage", u)
		}
	})
}

// A retried attempt reserves again: two usage rows, two reservations. An attempt that may
// have been billed is charged its reservation, one the provider refused with a status is not.
func TestBudgetRetriedAttempts(t *testing.T) {
	reset := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake"}
	timeout := &provider.Error{Class: provider.ClassTimeout, Retryable: true, Provider: "fake"}
	cases := map[string]struct {
		firstErr   error
		wantCharge bool
	}{
		"500":                      {fakeStatus(http.StatusInternalServerError, ""), false},
		"503":                      {fakeStatus(http.StatusServiceUnavailable, ""), false},
		"429, not sent":            {fakeStatus(http.StatusTooManyRequests, ""), false},
		"connection reset":         {reset, true},
		"timeout without a status": {timeout, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newRouteEnv(t, routeSetup{
				cloud: func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
					if provider.AttemptFromContext(ctx) == 1 {
						return provider.ChatResult{}, tc.firstErr
					}
					return cloudResult(ctx, req)
				}, budget: spy,
			})
			if rec := e.post(t, body("secondary", "hi", ""), nil); rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body)
			}
			events := e.events(t)
			if len(events) != 2 {
				t.Fatalf("usage events = %d, want 2", len(events))
			}
			ids, reqs := spy.issued(), spy.requests()
			if len(ids) != 2 || ids[0] == ids[1] {
				t.Fatalf("reservations = %v, want two different ones", ids)
			}
			for i, ev := range events {
				if ev.Attempt != int16(i+1) || ev.ReservationID != (uuid.NullUUID{UUID: ids[i], Valid: true}) ||
					reqs[i].Attempt != int16(i+1) {
					t.Errorf("attempt %d: usage %+v, reservation request %+v, issued %v", i+1, ev, reqs[i], ids)
				}
			}
			if events[0].ChargeReserved != tc.wantCharge {
				t.Errorf("first attempt ChargeReserved = %v, want %v", events[0].ChargeReserved, tc.wantCharge)
			}
			if events[1].ChargeReserved {
				t.Error("the successful retry is charged its reservation, want its reported usage")
			}
		})
	}
}

// Local candidates never reserve and never carry a reservation, whatever happens to them.
func TestBudgetLocalNeverReserves(t *testing.T) {
	spy := &budgetSpy{}
	reset := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake"}
	cases := map[string]struct {
		local func(context.Context, provider.ChatRequest) (provider.ChatResult, error)
		alias string
		code  int
	}{
		"success": {answers, "solo", http.StatusOK},
		"reset": {func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, reset
		}, "solo", http.StatusBadGateway},
		"auto short": {answers, "auto", http.StatusOK},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newRouteEnv(t, routeSetup{local: tc.local, cloud: forbidden(t), budget: spy})
			e.post(t, body(tc.alias, "hi", ""), nil)
			for _, u := range e.events(t) {
				if u.ReservationID.Valid || u.ChargeReserved {
					t.Errorf("local usage row %+v has a reservation", u)
				}
			}
		})
	}
	if reqs := spy.requests(); len(reqs) != 0 {
		t.Errorf("the budget was asked %d times for local models: %+v", len(reqs), reqs)
	}
}

// Without WithBudget nothing reserves, even for a cloud model.
func TestNoBudgeterReservesNothing(t *testing.T) {
	e := newRouteEnv(t, routeSetup{cloud: cloudResult})
	if rec := e.post(t, body("secondary", "hi", ""), nil); rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body)
	}
	if u := e.oneEvent(t); u.ReservationID.Valid || u.ChargeReserved {
		t.Errorf("usage row = %+v, want no reservation", u)
	}
}

// The last attempt is charged by its own error: a failed connection after a possibly sent
// attempt never reached the provider, so it costs nothing, though the request's error
// (which loses NotSent) would say otherwise.
func TestBudgetUnsentAfterSentAttempt(t *testing.T) {
	reset := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake"}
	unsent := &provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true, Provider: "fake"}
	spy := &budgetSpy{}
	e := newRouteEnv(t, routeSetup{
		cloud: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
			if provider.AttemptFromContext(ctx) == 1 {
				return provider.ChatResult{}, reset
			}
			return provider.ChatResult{}, unsent
		}, budget: spy,
	})
	if rec := e.post(t, body("secondary", "hi", ""), nil); rec.Code == http.StatusOK {
		t.Fatalf("status %d, want a failure", rec.Code)
	}
	events := e.events(t)
	if len(events) < 2 {
		t.Fatalf("usage events = %d, want at least 2", len(events))
	}
	if !events[0].ChargeReserved {
		t.Error("the connection reset (may have been billed) is not charged its reservation")
	}
	for i, ev := range events[1:] {
		if ev.ChargeReserved {
			t.Errorf("attempt %d never reached the provider but is charged its reservation", i+2)
		}
	}
}

// A reservation that a request cut short cannot make: the client is gone, so nothing is
// answered and no 402/503 audit event is written.
func TestBudgetClientGoneDuringReservation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	spy := &budgetSpy{refuse: func(int, store.ReserveRequest) error {
		cancel()
		return context.Canceled
	}}
	e := newRouteEnv(t, routeSetup{cloud: forbidden(t), budget: spy})
	rec := e.postCtx(ctx, t, body("secondary", "hi", ""), nil)
	if strings.Contains(rec.Body.String(), apierror.CodeDependencyUnavailable) {
		t.Errorf("a cancelled request got a dependency error: %s", rec.Body)
	}
	if events := e.events(t); len(events) != 0 {
		t.Errorf("usage events = %+v, want none", events)
	}
	if n := len(e.cloud.calls()); n != 0 {
		t.Errorf("cloud calls = %d, want none", n)
	}
}
