package budget_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/budget"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

func TestEstimateChatInput(t *testing.T) {
	cases := map[string]struct {
		messages []provider.Message
		want     int64
	}{
		"no messages":     {nil, 16},
		"ascii":           {[]provider.Message{{Role: "user", Content: "hello"}}, 16 + 8 + 5},
		"empty content":   {[]provider.Message{{Role: "user"}}, 16 + 8},
		"name counts":     {[]provider.Message{{Role: "user", Content: "hi", Name: "bob"}}, 16 + 8 + 2 + 3},
		"bytes not runes": {[]provider.Message{{Role: "user", Content: "привет"}}, 16 + 8 + 12},
		"emoji":           {[]provider.Message{{Role: "user", Content: "😀"}}, 16 + 8 + 4},
		"two messages": {
			[]provider.Message{{Role: "system", Content: "ab"}, {Role: "user", Content: "cde"}},
			16 + 2*8 + 2 + 3,
		},
		"role is not counted": {[]provider.Message{{Role: strings.Repeat("r", 100), Content: "x"}}, 16 + 8 + 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := budget.EstimateChatInput(tc.messages); got != tc.want {
				t.Errorf("EstimateChatInput = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestEstimateTexts(t *testing.T) {
	cases := map[string]struct {
		texts []string
		want  int64
	}{
		"none":      {nil, 0},
		"one":       {[]string{"hello"}, 8 + 5},
		"empty":     {[]string{""}, 8},
		"multibyte": {[]string{"héllo"}, 8 + 6},
		"several":   {[]string{"a", "bc", "日本"}, 3*8 + 1 + 2 + 6},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := budget.EstimateTexts(tc.texts); got != tc.want {
				t.Errorf("EstimateTexts = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestScopeFor(t *testing.T) {
	cases := map[string]string{
		"embed_document":   store.ScopeIndexing,
		"embed_query":      store.ScopeWorkspace,
		"chat.completions": store.ScopeWorkspace,
		"condense":         store.ScopeWorkspace,
		"generate":         store.ScopeWorkspace,
		"":                 store.ScopeWorkspace,
	}
	for op, want := range cases {
		t.Run(op, func(t *testing.T) {
			if got := budget.ScopeFor(op); got != want {
				t.Errorf("ScopeFor(%q) = %q, want %q", op, got, want)
			}
		})
	}
}

// brokenWithStatus is a stream error that carries a status, as stream.fail of the Claude
// adapter builds it, and wraps ErrStreamBroken.
func brokenWithStatus(status int, notSent bool) *provider.Error {
	return &provider.Error{
		Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "anthropic",
		Status: status, NotSent: notSent, Err: fmt.Errorf("%w: overloaded_error", provider.ErrStreamBroken),
	}
}

func TestChargeReserved(t *testing.T) {
	status := func(code int) error { return provider.FromStatus("anthropic", code, "", "boom") }
	cases := map[string]struct {
		err         error
		usageSource string
		want        bool
	}{
		"success with provider usage":       {nil, provider.UsageFromProvider, false},
		"success with estimated usage":      {nil, provider.UsageEstimated, false},
		"success with unknown source":       {nil, provider.UsageUnknown, true},
		"success with empty source":         {nil, "", true},
		"400":                               {status(http.StatusBadRequest), "", false},
		"429 is not sent":                   {status(http.StatusTooManyRequests), "", false},
		"500":                               {status(http.StatusInternalServerError), "", false},
		"529":                               {status(529), "", false},
		"not sent":                          {&provider.Error{Class: provider.ClassProviderUnavailable, NotSent: true}, "", false},
		"reset: status 0, may be sent":      {&provider.Error{Class: provider.ClassProviderUnavailable}, "", true},
		"timeout":                           {&provider.Error{Class: provider.ClassTimeout, Err: context.DeadlineExceeded}, "", true},
		"cancelled":                         {&provider.Error{Class: provider.ClassCancelled, Err: context.Canceled}, "", true},
		"broken stream":                     {provider.Broken(context.Background(), "anthropic", nil), "", true},
		"plain error":                       {errors.New("boom"), "", true},
		"wrapped provider status error":     {errors.Join(errors.New("x"), status(http.StatusBadGateway)), "", false},
		"failure ignores a provider source": {errors.New("boom"), provider.UsageFromProvider, true},
		// An error event after output (Claude's overloaded_error after thinking) has the status
		// of its type, but the output may be billed, so a broken stream is charged.
		"broken stream with 529":           {brokenWithStatus(529, false), "", true},
		"broken stream with 500":           {brokenWithStatus(http.StatusInternalServerError, false), "", true},
		"broken stream with 429":           {brokenWithStatus(http.StatusTooManyRequests, false), "", true},
		"broken stream with 529, not sent": {brokenWithStatus(529, true), "", false},
		"broken stream, not sent": {
			&provider.Error{Class: provider.ClassProviderError, NotSent: true, Err: provider.ErrStreamBroken}, "", false,
		},
		"broken stream wrapped further": {fmt.Errorf("relay: %w", brokenWithStatus(529, false)), "", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := budget.ChargeReserved(tc.err, tc.usageSource); got != tc.want {
				t.Errorf("ChargeReserved(%v, %q) = %v, want %v", tc.err, tc.usageSource, got, tc.want)
			}
		})
	}
}

// fakeReserver records its requests and answers from reply.
type fakeReserver struct {
	mu       sync.Mutex
	requests []store.ReserveRequest
	defaults []store.Limits
	reply    func(r store.ReserveRequest) (uuid.UUID, error)
	// released are the IDs ReleaseReservation got; releaseErr is its answer. releaseCtxErr
	// and releaseDeadline are what the context of the last call showed during the call.
	released        []uuid.UUID
	releaseErr      error
	releaseCtxErr   error
	releaseDeadline time.Time
	releaseHasDL    bool
	// onRelease runs inside ReleaseReservation, before it answers.
	onRelease func()
}

func (f *fakeReserver) ReleaseReservation(ctx context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
	f.releaseCtxErr = ctx.Err()
	f.releaseDeadline, f.releaseHasDL = ctx.Deadline()
	if f.onRelease != nil {
		f.onRelease()
	}
	return f.releaseErr
}

func (f *fakeReserver) Reserve(_ context.Context, r store.ReserveRequest, d store.Limits) (uuid.UUID, error) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.defaults = append(f.defaults, d)
	f.mu.Unlock()
	return f.reply(r)
}

var (
	cloudEntry = catalog.Entry{Alias: "c", Provider: "anthropic", ProviderModel: "claude-x", Locality: catalog.LocalityCloud}
	localEntry = catalog.Entry{Alias: "l", Provider: "ollama", ProviderModel: "llama"}
)

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(&lockedBuffer{}, nil)) }

func newGate(r budget.Reserver, op string) *budget.Gate {
	return budget.NewGate(budget.Request{
		Reserver:      r,
		Defaults:      store.Limits{USD: "10"},
		TTL:           2 * time.Minute,
		Logger:        quietLogger(),
		WorkspaceID:   uuid.MustParse("11111111-1111-7111-8111-111111111111"),
		ApplicationID: uuid.NullUUID{UUID: uuid.MustParse("22222222-2222-7222-8222-222222222222"), Valid: true},
		RequestID:     "req-1",
		Operation:     op,
		InputTokens:   100,
	})
}

func TestGateAdmitCloud(t *testing.T) {
	id := uuid.MustParse("33333333-3333-7333-8333-333333333333")
	f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return id, nil }}
	g := newGate(f, "chat.completions")

	if err := g.Admit(t.Context(), 2, cloudEntry, 500); err != nil {
		t.Fatalf("Admit = %v", err)
	}
	if got := g.Reservation(); !got.Valid || got.UUID != id {
		t.Errorf("Reservation = %+v, want %s", got, id)
	}
	if len(f.requests) != 1 {
		t.Fatalf("Reserve called %d times", len(f.requests))
	}
	r := f.requests[0]
	if r.Scope != store.ScopeWorkspace || r.ScopeID != r.WorkspaceID || !r.ApplicationID.Valid ||
		r.RequestID != "req-1" || r.Operation != "chat.completions" || r.Provider != "anthropic" ||
		r.Model != "claude-x" || r.Attempt != 2 || r.InputTokens != 100 || r.OutputTokens != 500 ||
		r.TTL != 2*time.Minute {
		t.Errorf("ReserveRequest = %+v", r)
	}
	if f.defaults[0].USD != "10" {
		t.Errorf("defaults = %+v", f.defaults[0])
	}
}

// LGW-67: a call with a site also reserves in the site's daily budget, but only in the
// workspace scope and only for a cloud model.
func TestGateAdmitSite(t *testing.T) {
	site := uuid.MustParse("55555555-5555-7555-8555-555555555555")
	siteTokens := int64(9)
	siteDefaults := store.Limits{USD: "1", Tokens: &siteTokens}
	withSite := uuid.NullUUID{UUID: site, Valid: true}
	gate := func(f budget.Reserver, op string, siteID uuid.NullUUID, logs *lockedBuffer) *budget.Gate {
		return budget.NewGate(budget.Request{
			Reserver: f, Defaults: store.Limits{USD: "10"}, TTL: time.Minute, Logger: slog.New(slog.NewTextHandler(logs, nil)),
			WorkspaceID: uuid.MustParse("11111111-1111-7111-8111-111111111111"),
			SiteID:      siteID, SiteDefaults: siteDefaults, RequestID: "req-1", Operation: op, InputTokens: 100,
		})
	}
	ok := func(store.ReserveRequest) (uuid.UUID, error) { return uuid.New(), nil }

	t.Run("a site is passed with its defaults", func(t *testing.T) {
		f := &fakeReserver{reply: ok}
		if err := gate(f, "chat.completions", withSite, &lockedBuffer{}).Admit(t.Context(), 1, cloudEntry, 10); err != nil {
			t.Fatal(err)
		}
		r := f.requests[0]
		if r.Scope != store.ScopeWorkspace || r.Site == nil || r.Site.ID != site ||
			r.Site.Defaults.USD != "1" || r.Site.Defaults.Tokens == nil || *r.Site.Defaults.Tokens != 9 {
			t.Errorf("ReserveRequest = %+v, site %+v; want the workspace scope with the site and its defaults", r, r.Site)
		}
		if f.defaults[0].USD != "10" {
			t.Errorf("workspace defaults = %+v, want the workspace's", f.defaults[0])
		}
	})
	t.Run("no site, no Site", func(t *testing.T) {
		f := &fakeReserver{reply: ok}
		if err := gate(f, "chat.completions", uuid.NullUUID{}, &lockedBuffer{}).Admit(t.Context(), 1, cloudEntry, 10); err != nil {
			t.Fatal(err)
		}
		if f.requests[0].Site != nil {
			t.Errorf("Site = %+v, want nil", f.requests[0].Site)
		}
	})
	t.Run("an invalid SiteID with a set UUID is no site", func(t *testing.T) {
		f := &fakeReserver{reply: ok}
		if err := gate(f, "chat.completions", uuid.NullUUID{UUID: site}, &lockedBuffer{}).Admit(t.Context(), 1, cloudEntry, 10); err != nil {
			t.Fatal(err)
		}
		if f.requests[0].Site != nil {
			t.Errorf("Site = %+v, want nil", f.requests[0].Site)
		}
	})
	t.Run("embed_document reserves in indexing only", func(t *testing.T) {
		f := &fakeReserver{reply: ok}
		if err := gate(f, "embed_document", withSite, &lockedBuffer{}).Admit(t.Context(), 1, cloudEntry, 0); err != nil {
			t.Fatal(err)
		}
		if r := f.requests[0]; r.Scope != store.ScopeIndexing || r.Site != nil {
			t.Errorf("scope %q, Site %+v; want indexing and nil", r.Scope, r.Site)
		}
	})
	t.Run("a local model never reserves", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			t.Error("Reserve called for a local model")
			return uuid.Nil, nil
		}}
		g := gate(f, "chat.completions", withSite, &lockedBuffer{})
		if err := g.Admit(t.Context(), 1, localEntry, 10); err != nil || g.Reservation().Valid {
			t.Errorf("Admit = %v, reservation %+v", err, g.Reservation())
		}
	})
	t.Run("a site refusal is returned and logged with the site", func(t *testing.T) {
		want := &store.BudgetExceededError{Scope: store.ScopeSite}
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.Nil, want }}
		logs := &lockedBuffer{}
		err := gate(f, "chat.completions", withSite, logs).Admit(t.Context(), 1, cloudEntry, 10)
		if be, isBE := errors.AsType[*store.BudgetExceededError](err); !isBE || be.Scope != store.ScopeSite {
			t.Fatalf("Admit = %v, want a site refusal", err)
		}
		if !strings.Contains(logs.String(), "site_id="+site.String()) || !strings.Contains(logs.String(), "scope=site") {
			t.Errorf("log %q lacks the site ID and scope", logs.String())
		}
	})
	t.Run("a failed reservation is logged with the site", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.Nil, errors.New("boom") }}
		logs := &lockedBuffer{}
		err := gate(f, "chat.completions", withSite, logs).Admit(t.Context(), 1, cloudEntry, 10)
		if _, isUE := errors.AsType[*budget.UnavailableError](err); !isUE {
			t.Fatalf("Admit = %v, want *UnavailableError", err)
		}
		if !strings.Contains(logs.String(), "site_id="+site.String()) {
			t.Errorf("log %q lacks the site ID", logs.String())
		}
	})
	t.Run("no site ID in the log without a site", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			return uuid.Nil, &store.BudgetExceededError{Scope: store.ScopeWorkspace}
		}}
		logs := &lockedBuffer{}
		_ = gate(f, "chat.completions", uuid.NullUUID{}, logs).Admit(t.Context(), 1, cloudEntry, 10)
		if strings.Contains(logs.String(), "site_id") {
			t.Errorf("log %q has a site_id without a site", logs.String())
		}
	})
}

func TestGateAdmitIndexingScope(t *testing.T) {
	f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.New(), nil }}
	g := newGate(f, "embed_document")
	if err := g.Admit(t.Context(), 1, cloudEntry, 0); err != nil {
		t.Fatal(err)
	}
	if f.requests[0].Scope != store.ScopeIndexing {
		t.Errorf("scope = %q, want indexing", f.requests[0].Scope)
	}
}

func TestGateAdmitNoReservation(t *testing.T) {
	never := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
		t.Error("Reserve called")
		return uuid.Nil, nil
	}}
	t.Run("local model", func(t *testing.T) {
		g := newGate(never, "chat.completions")
		if err := g.Admit(t.Context(), 1, localEntry, 100); err != nil || g.Reservation().Valid {
			t.Errorf("Admit = %v, reservation %+v; want nil and none", err, g.Reservation())
		}
	})
	t.Run("nil reserver", func(t *testing.T) {
		g := newGate(nil, "chat.completions")
		if err := g.Admit(t.Context(), 1, cloudEntry, 100); err != nil || g.Reservation().Valid {
			t.Errorf("Admit = %v, reservation %+v; want nil and none", err, g.Reservation())
		}
	})
	t.Run("a local attempt clears the previous reservation", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.New(), nil }}
		g := newGate(f, "chat.completions")
		if err := g.Admit(t.Context(), 1, cloudEntry, 100); err != nil || !g.Reservation().Valid {
			t.Fatalf("first Admit = %v", err)
		}
		if err := g.Admit(t.Context(), 2, localEntry, 100); err != nil || g.Reservation().Valid {
			t.Errorf("local Admit = %v, reservation %+v; want nil and none", err, g.Reservation())
		}
	})
	t.Run("a refusal clears the previous reservation", func(t *testing.T) {
		calls := 0
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			calls++
			if calls == 1 {
				return uuid.New(), nil
			}
			return uuid.Nil, &store.BudgetExceededError{Scope: store.ScopeWorkspace}
		}}
		g := newGate(f, "chat.completions")
		_ = g.Admit(t.Context(), 1, cloudEntry, 100)
		if err := g.Admit(t.Context(), 2, cloudEntry, 100); err == nil || g.Reservation().Valid {
			t.Errorf("second Admit = %v, reservation %+v; want a refusal and none", err, g.Reservation())
		}
	})
}

func TestGateAdmitRefusals(t *testing.T) {
	t.Run("budget exceeded is returned as is", func(t *testing.T) {
		want := &store.BudgetExceededError{Scope: store.ScopeIndexing}
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.Nil, want }}
		err := newGate(f, "embed_document").Admit(t.Context(), 1, cloudEntry, 10)
		if err != want { //nolint:errorlint // the same error value
			t.Errorf("Admit = %#v, want %#v", err, want)
		}
	})
	t.Run("budget exceeded wrapped", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			return uuid.Nil, errors.Join(errors.New("ctx"), &store.BudgetExceededError{Scope: store.ScopeWorkspace})
		}}
		err := newGate(f, "condense").Admit(t.Context(), 1, cloudEntry, 10)
		be, ok := errors.AsType[*store.BudgetExceededError](err)
		if !ok || be.Scope != store.ScopeWorkspace {
			t.Errorf("Admit = %v, want *BudgetExceededError", err)
		}
	})
	t.Run("store failure", func(t *testing.T) {
		boom := errors.New("connection refused")
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.Nil, boom }}
		err := newGate(f, "condense").Admit(t.Context(), 1, cloudEntry, 10)
		ue, ok := errors.AsType[*budget.UnavailableError](err)
		if !ok || !errors.Is(ue, boom) {
			t.Errorf("Admit = %v, want *UnavailableError wrapping the store error", err)
		}
	})
	t.Run("request cancelled: its own error, not a 503", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			cancel()
			return uuid.Nil, context.Canceled
		}}
		err := newGate(f, "condense").Admit(ctx, 1, cloudEntry, 10)
		pe, ok := errors.AsType[*provider.Error](err)
		if !ok || pe.Class != provider.ClassCancelled {
			t.Errorf("Admit = %v, want a cancelled *provider.Error", err)
		}
	})
	t.Run("request deadline: timeout error", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			return uuid.Nil, context.DeadlineExceeded
		}}
		err := newGate(f, "condense").Admit(ctx, 1, cloudEntry, 10)
		pe, ok := errors.AsType[*provider.Error](err)
		if !ok || pe.Class != provider.ClassTimeout {
			t.Errorf("Admit = %v, want a timeout *provider.Error", err)
		}
	})
}

func TestGateRelease(t *testing.T) {
	id := uuid.MustParse("44444444-4444-7444-8444-444444444444")
	admitted := func(t *testing.T, logs *lockedBuffer) (*fakeReserver, *budget.Gate) {
		t.Helper()
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return id, nil }}
		g := budget.NewGate(budget.Request{
			Reserver: f, Defaults: store.Limits{USD: "10"}, TTL: time.Minute,
			Logger: slog.New(slog.NewTextHandler(logs, nil)), RequestID: "req-1", Operation: "condense",
		})
		if err := g.Admit(t.Context(), 1, cloudEntry, 10); err != nil {
			t.Fatalf("Admit = %v", err)
		}
		return f, g
	}

	t.Run("releases the admitted reservation once and clears it", func(t *testing.T) {
		f, g := admitted(t, &lockedBuffer{})
		g.Release(t.Context())
		if len(f.released) != 1 || f.released[0] != id {
			t.Errorf("released = %v, want [%s]", f.released, id)
		}
		if g.Reservation().Valid {
			t.Errorf("Reservation after Release = %+v, want none", g.Reservation())
		}
		g.Release(t.Context())
		if len(f.released) != 1 {
			t.Errorf("a second Release released again: %v", f.released)
		}
	})
	t.Run("nothing to release", func(t *testing.T) {
		f := &fakeReserver{}
		g := newGate(f, "condense")
		g.Release(t.Context())
		if len(f.released) != 0 {
			t.Errorf("released = %v, want none", f.released)
		}
	})
	t.Run("a local attempt has nothing to release", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.New(), nil }}
		g := newGate(f, "condense")
		if err := g.Admit(t.Context(), 1, localEntry, 10); err != nil {
			t.Fatal(err)
		}
		g.Release(t.Context())
		if len(f.released) != 0 {
			t.Errorf("released = %v, want none", f.released)
		}
	})
	t.Run("a refused attempt has nothing to release", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			return uuid.Nil, &store.BudgetExceededError{Scope: store.ScopeWorkspace}
		}}
		g := newGate(f, "condense")
		_ = g.Admit(t.Context(), 1, cloudEntry, 10)
		g.Release(t.Context())
		if len(f.released) != 0 {
			t.Errorf("released = %v, want none", f.released)
		}
	})
	t.Run("a refusal after an admitted attempt leaves nothing to release", func(t *testing.T) {
		calls := 0
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			calls++
			if calls == 1 {
				return id, nil
			}
			return uuid.Nil, &store.BudgetExceededError{Scope: store.ScopeWorkspace}
		}}
		g := newGate(f, "condense")
		_ = g.Admit(t.Context(), 1, cloudEntry, 10)
		_ = g.Admit(t.Context(), 2, cloudEntry, 10)
		g.Release(t.Context())
		if len(f.released) != 0 {
			t.Errorf("released = %v, want none (the first attempt's reservation belongs to its record)", f.released)
		}
	})
	t.Run("works after the request context ended", func(t *testing.T) {
		f, g := admitted(t, &lockedBuffer{})
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		g.Release(ctx)
		if len(f.released) != 1 {
			t.Fatalf("released = %v, want one", f.released)
		}
		if err := f.releaseCtxErr; err != nil {
			t.Errorf("the release context was already done: %v", err)
		}
	})
	t.Run("the release is bounded in time", func(t *testing.T) {
		f, g := admitted(t, &lockedBuffer{})
		g.Release(t.Context())
		if !f.releaseHasDL {
			t.Fatal("the release context has no deadline")
		}
		if left := time.Until(f.releaseDeadline); left > 3*time.Second {
			t.Errorf("release deadline in %v; want a short one", left)
		}
	})
	t.Run("a failure is logged, not returned, and the reservation is dropped", func(t *testing.T) {
		logs := &lockedBuffer{}
		f, g := admitted(t, logs)
		f.releaseErr = errors.New("connection refused")
		g.Release(t.Context())
		if !strings.Contains(logs.String(), "budget reservation not released") ||
			!strings.Contains(logs.String(), "connection refused") {
			t.Errorf("log = %q", logs.String())
		}
		if g.Reservation().Valid {
			t.Errorf("Reservation = %+v, want none", g.Reservation())
		}
	})
}

// LGW-68: Reserve returns an ID together with an error when its COMMIT may have taken
// effect; Admit releases that reservation itself and returns the error it chose before.
func TestGateAdmitReleasesLostCommit(t *testing.T) {
	lostID := uuid.MustParse("55555555-5555-7555-8555-555555555555")
	boom := errors.New("store: reserve: conn closed")
	lost := func(store.ReserveRequest) (uuid.UUID, error) { return lostID, boom }
	// gate builds a gate whose logs go to logs.
	gate := func(f *fakeReserver, logs *lockedBuffer) *budget.Gate {
		return budget.NewGate(budget.Request{
			Reserver: f, Defaults: store.Limits{USD: "10"}, TTL: time.Minute,
			Logger: slog.New(slog.NewTextHandler(logs, nil)), RequestID: "req-1", Operation: "condense",
		})
	}
	wantReleased := func(t *testing.T, f *fakeReserver, want ...uuid.UUID) {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		if fmt.Sprint(f.released) != fmt.Sprint(want) {
			t.Errorf("released = %v, want %v", f.released, want)
		}
	}

	t.Run("store failure: released once, unavailable, nothing left for Release", func(t *testing.T) {
		f := &fakeReserver{reply: lost}
		g := gate(f, &lockedBuffer{})
		err := g.Admit(t.Context(), 1, cloudEntry, 10)
		ue, ok := errors.AsType[*budget.UnavailableError](err)
		if !ok || !errors.Is(ue, boom) {
			t.Fatalf("Admit = %v, want *UnavailableError wrapping the store error", err)
		}
		wantReleased(t, f, lostID)
		if g.Reservation().Valid {
			t.Errorf("Reservation = %+v, want none", g.Reservation())
		}
		g.Release(t.Context())
		wantReleased(t, f, lostID)
	})
	t.Run("the release context is live and bounded", func(t *testing.T) {
		f := &fakeReserver{reply: lost}
		_ = gate(f, &lockedBuffer{}).Admit(t.Context(), 1, cloudEntry, 10)
		if f.releaseCtxErr != nil {
			t.Errorf("release context was done: %v", f.releaseCtxErr)
		}
		if !f.releaseHasDL {
			t.Fatal("the release context has no deadline")
		}
		if left := time.Until(f.releaseDeadline); left > 3*time.Second {
			t.Errorf("release deadline in %v; want a short one", left)
		}
	})
	t.Run("request cancelled during Reserve: cancelled error, released with a live context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			cancel()
			return lostID, context.Canceled
		}}
		err := gate(f, &lockedBuffer{}).Admit(ctx, 1, cloudEntry, 10)
		pe, ok := errors.AsType[*provider.Error](err)
		if !ok || pe.Class != provider.ClassCancelled {
			t.Errorf("Admit = %v, want a cancelled *provider.Error", err)
		}
		wantReleased(t, f, lostID)
		if f.releaseCtxErr != nil {
			t.Errorf("release context was done: %v", f.releaseCtxErr)
		}
	})
	t.Run("request deadline passed: timeout error, released with a live context", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			return lostID, context.DeadlineExceeded
		}}
		err := gate(f, &lockedBuffer{}).Admit(ctx, 1, cloudEntry, 10)
		pe, ok := errors.AsType[*provider.Error](err)
		if !ok || pe.Class != provider.ClassTimeout {
			t.Errorf("Admit = %v, want a timeout *provider.Error", err)
		}
		wantReleased(t, f, lostID)
		if f.releaseCtxErr != nil {
			t.Errorf("release context was done: %v", f.releaseCtxErr)
		}
		if left := time.Until(f.releaseDeadline); !f.releaseHasDL || left > 3*time.Second {
			t.Errorf("release deadline = %v (has=%v); want within about 2s", left, f.releaseHasDL)
		}
	})
	t.Run("no ID, no release", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		expired, cancelExp := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancelExp()
		cases := map[string]struct {
			ctx context.Context
			err error
		}{
			"store failure": {t.Context(), boom},
			"cancel":        {cancelled, context.Canceled},
			"deadline":      {expired, context.DeadlineExceeded},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.Nil, tc.err }}
				if err := gate(f, &lockedBuffer{}).Admit(tc.ctx, 1, cloudEntry, 10); err == nil {
					t.Fatal("Admit = nil, want an error")
				}
				wantReleased(t, f)
			})
		}
	})
	t.Run("a refusal never releases, also with an ID", func(t *testing.T) {
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			return lostID, &store.BudgetExceededError{Scope: store.ScopeSite}
		}}
		err := gate(f, &lockedBuffer{}).Admit(t.Context(), 1, cloudEntry, 10)
		if _, ok := errors.AsType[*store.BudgetExceededError](err); !ok {
			t.Errorf("Admit = %v, want *BudgetExceededError", err)
		}
		wantReleased(t, f)
	})
	t.Run("a failed release is logged and the error is unchanged", func(t *testing.T) {
		logs := &lockedBuffer{}
		f := &fakeReserver{reply: lost, releaseErr: errors.New("release refused")}
		err := gate(f, logs).Admit(t.Context(), 1, cloudEntry, 10)
		ue, ok := errors.AsType[*budget.UnavailableError](err)
		if !ok || !errors.Is(ue, boom) {
			t.Errorf("Admit = %v, want *UnavailableError wrapping the store error", err)
		}
		if !strings.Contains(logs.String(), "budget reservation not released") ||
			!strings.Contains(logs.String(), "release refused") {
			t.Errorf("log = %q", logs.String())
		}
		wantReleased(t, f, lostID)
	})
	t.Run("the request ending during the release does not change the error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f := &fakeReserver{reply: lost, onRelease: cancel}
		err := gate(f, &lockedBuffer{}).Admit(ctx, 1, cloudEntry, 10)
		if _, ok := errors.AsType[*budget.UnavailableError](err); !ok {
			t.Errorf("Admit = %v, want *UnavailableError", err)
		}
		wantReleased(t, f, lostID)
	})
	t.Run("the next attempt is admitted and not released", func(t *testing.T) {
		newID := uuid.MustParse("66666666-6666-7666-8666-666666666666")
		calls := 0
		f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) {
			calls++
			if calls == 1 {
				return lostID, boom
			}
			return newID, nil
		}}
		g := gate(f, &lockedBuffer{})
		if err := g.Admit(t.Context(), 1, cloudEntry, 10); err == nil {
			t.Fatal("first Admit = nil, want an error")
		}
		if err := g.Admit(t.Context(), 2, cloudEntry, 10); err != nil {
			t.Fatalf("second Admit = %v", err)
		}
		if got := g.Reservation(); got != (uuid.NullUUID{UUID: newID, Valid: true}) {
			t.Errorf("Reservation = %+v, want %s", got, newID)
		}
		wantReleased(t, f, lostID)
	})
}

func TestGateAdmitClamps(t *testing.T) {
	cases := map[string]struct {
		n    int
		out  int64
		want [2]int64 // attempt, output tokens
	}{
		"attempt below 1":   {n: 0, out: 5, want: [2]int64{1, 5}},
		"attempt too large": {n: 1 << 20, out: 5, want: [2]int64{32767, 5}},
		"negative output":   {n: 1, out: -7, want: [2]int64{1, 0}},
		// Input plus output must not overflow in the reservation: output stops at int32.
		"output at int32":    {n: 1, out: math.MaxInt32, want: [2]int64{1, math.MaxInt32}},
		"output above int32": {n: 1, out: math.MaxInt32 + 1, want: [2]int64{1, math.MaxInt32}},
		"output max int64":   {n: 1, out: math.MaxInt64, want: [2]int64{1, math.MaxInt32}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeReserver{reply: func(store.ReserveRequest) (uuid.UUID, error) { return uuid.New(), nil }}
			if err := newGate(f, "condense").Admit(t.Context(), tc.n, cloudEntry, tc.out); err != nil {
				t.Fatal(err)
			}
			r := f.requests[0]
			if int64(r.Attempt) != tc.want[0] || r.OutputTokens != tc.want[1] {
				t.Errorf("attempt %d, output %d; want %v", r.Attempt, r.OutputTokens, tc.want)
			}
		})
	}
}

// lockedBuffer is a log sink that is safe for the reaper goroutine and the test.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeReaper answers each call from script (then 0, nil) and records the limits it got.
type fakeReaper struct {
	mu     sync.Mutex
	script []func() (int, error)
	limits []int
}

func (f *fakeReaper) ReapExpiredReservations(_ context.Context, limit int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limits = append(f.limits, limit)
	if len(f.script) == 0 {
		return 0, nil
	}
	next := f.script[0]
	f.script = f.script[1:]
	return next()
}

func (f *fakeReaper) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.limits)
}

func returns(n int, err error) func() (int, error) { return func() (int, error) { return n, err } }

// startReaper runs RunReaper in a goroutine of the synctest bubble.
func startReaper(ctx context.Context, r budget.Reaper, interval time.Duration, log *slog.Logger) (done chan struct{}) {
	done = make(chan struct{})
	go func() {
		defer close(done)
		budget.RunReaper(ctx, r, interval, log)
	}()
	return done
}

func TestRunReaper(t *testing.T) {
	const interval = 30 * time.Second

	t.Run("first pass runs at once, then every interval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			f := &fakeReaper{}
			done := startReaper(ctx, f, interval, quietLogger())
			synctest.Wait()
			if got := f.calls(); got != 1 {
				t.Fatalf("calls at start = %d, want 1 (before any interval)", got)
			}
			time.Sleep(interval)
			synctest.Wait()
			if got := f.calls(); got != 2 {
				t.Errorf("calls after one interval = %d, want 2", got)
			}
			cancel()
			<-done
		})
	})
	t.Run("a full batch is followed by another at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			f := &fakeReaper{script: []func() (int, error){returns(100, nil), returns(100, nil), returns(7, nil)}}
			logs := &lockedBuffer{}
			done := startReaper(ctx, f, interval, slog.New(slog.NewTextHandler(logs, nil)))
			synctest.Wait()
			if got := f.calls(); got != 3 {
				t.Errorf("calls = %d, want 3 (two full batches, then a short one)", got)
			}
			for _, l := range f.limits {
				if l != 100 {
					t.Errorf("batch limit = %d, want 100", l)
				}
			}
			if !strings.Contains(logs.String(), "count=100") || !strings.Contains(logs.String(), "count=7") {
				t.Errorf("log %q does not report the counts", logs.String())
			}
			cancel()
			<-done
		})
	})
	t.Run("a pass that reaps nothing logs nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			logs := &lockedBuffer{}
			done := startReaper(ctx, &fakeReaper{}, interval, slog.New(slog.NewTextHandler(logs, nil)))
			synctest.Wait()
			cancel()
			<-done
			if logs.String() != "" {
				t.Errorf("log = %q, want empty", logs.String())
			}
		})
	})
	t.Run("an error is logged, ends the pass and the next interval tries again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			f := &fakeReaper{script: []func() (int, error){returns(0, errors.New("db down")), returns(3, nil)}}
			logs := &lockedBuffer{}
			done := startReaper(ctx, f, interval, slog.New(slog.NewTextHandler(logs, nil)))
			synctest.Wait()
			if got := f.calls(); got != 1 {
				t.Fatalf("calls after an error = %d, want 1 (no tight retry loop)", got)
			}
			if !strings.Contains(logs.String(), "db down") || !strings.Contains(logs.String(), "level=ERROR") {
				t.Errorf("log %q does not report the error", logs.String())
			}
			time.Sleep(interval)
			synctest.Wait()
			if got := f.calls(); got != 2 {
				t.Errorf("calls after the next interval = %d, want 2", got)
			}
			if !strings.Contains(logs.String(), "count=3") {
				t.Errorf("log %q does not report the settled count after recovery", logs.String())
			}
			cancel()
			<-done
		})
	})
	t.Run("stops when the context ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			f := &fakeReaper{}
			done := startReaper(ctx, f, interval, quietLogger())
			synctest.Wait()
			cancel()
			<-done // RunReaper returned
			before := f.calls()
			time.Sleep(10 * interval)
			if got := f.calls(); got != before {
				t.Errorf("calls after stop = %d, want %d", got, before)
			}
		})
	})
	t.Run("an error caused by the ended context is not logged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			f := &fakeReaper{script: []func() (int, error){func() (int, error) {
				cancel()
				return 0, context.Canceled
			}}}
			logs := &lockedBuffer{}
			done := startReaper(ctx, f, interval, slog.New(slog.NewTextHandler(logs, nil)))
			<-done
			if logs.String() != "" {
				t.Errorf("log = %q, want empty on shutdown", logs.String())
			}
		})
	})
	t.Run("an already ended context reaps nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			f := &fakeReaper{}
			<-startReaper(ctx, f, interval, quietLogger())
			if got := f.calls(); got != 0 {
				t.Errorf("calls = %d, want 0", got)
			}
		})
	})
}
