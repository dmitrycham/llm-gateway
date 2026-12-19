package chatapi_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// A stream that breaks after output may carry the status of the provider's error event (Claude's
// overloaded_error after thinking is 529): the output may have been billed, so the attempt is
// charged its reservation. When the error proves that nothing was sent, it costs nothing.
func TestBudgetBrokenStreamWithStatusIsCharged(t *testing.T) {
	overloaded := func(notSent bool) error {
		return &provider.Error{
			Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake", Status: 529, NotSent: notSent,
			Err: fmt.Errorf("%w: overloaded_error", provider.ErrStreamBroken),
		}
	}
	cases := map[string]struct {
		err  error
		want bool
	}{
		"may have been billed": {overloaded(false), true},
		"proved not sent":      {overloaded(true), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newRouteEnv(t, routeSetup{
				cloudStream: &streamScript{recv: wordsThen(func(context.Context) error { return tc.err }, "partial")},
				budget:      spy,
			})
			e.post(t, body("secondary", "hi", `"stream":true`), nil)
			u := e.oneEvent(t)
			if u.Outcome != store.OutcomeError || !u.ReservationID.Valid {
				t.Fatalf("usage row = %+v, want an error with a reservation", u)
			}
			if u.ChargeReserved != tc.want {
				t.Errorf("ChargeReserved = %v, want %v", u.ChargeReserved, tc.want)
			}
		})
	}
}

// The output bound is real for every cloud model: the limit that the reservation counts on is
// the limit the provider gets, whichever adapter it is. A local model gets only the client's.
func TestBudgetOutputBoundIsSentToEveryCloudModel(t *testing.T) {
	cases := map[string]struct {
		alias string
		extra string
		cloud bool // the entry is served by the cloud (anthropic) fake, else by the ollama fake
		// sent is the MaxOutputTokens the provider got; reserved the output bound reserved, or
		// -1 when nothing may be reserved.
		sent     *int
		reserved int64
	}{
		"anthropic cloud, no limit":     {"secondary", "", true, new(512), 512},
		"anthropic cloud, client limit": {"secondary", `"max_tokens":30`, true, new(30), 30},
		"cloud ollama, no limit":        {"cloud-ollama", "", false, new(100), 100},
		"cloud ollama, client limit":    {"cloud-ollama", `"max_tokens":30`, false, new(30), 30},
		"local, no limit":               {"primary", "", false, nil, -1},
		"local, client limit":           {"primary", `"max_tokens":30`, false, new(30), -1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			postModes(t, func(t *testing.T, stream string) {
				spy := &budgetSpy{}
				e := newRouteEnv(t, routeSetup{
					local: answers, cloud: cloudResult, localStream: cloudStreamOK(), cloudStream: cloudStreamOK(),
					budget: spy,
				})
				extra := tc.extra
				if stream != "" {
					if extra != "" {
						extra += ","
					}
					extra += stream
				}
				if rec := e.post(t, body(tc.alias, "hi", extra), nil); rec.Code != http.StatusOK {
					t.Fatalf("status %d, body %s", rec.Code, rec.Body)
				}
				calls := e.local.calls()
				if tc.cloud {
					calls = e.cloud.calls()
				}
				if len(calls) != 1 {
					t.Fatalf("provider calls = %d, want 1", len(calls))
				}
				switch got := calls[0].MaxOutputTokens; {
				case tc.sent == nil && got != nil:
					t.Errorf("MaxOutputTokens sent = %d, want none", *got)
				case tc.sent != nil && (got == nil || *got != *tc.sent):
					t.Errorf("MaxOutputTokens sent = %v, want %d", got, *tc.sent)
				}
				reqs := spy.requests()
				if tc.reserved < 0 {
					if len(reqs) != 0 {
						t.Errorf("reservations = %+v, want none for a local model", reqs)
					}
					return
				}
				if len(reqs) != 1 || reqs[0].OutputTokens != tc.reserved {
					t.Errorf("reservations = %+v, want one with output bound %d", reqs, tc.reserved)
				}
			})
		})
	}
}

// A reservation that the request outlives before its attempt can start is given back: the gate
// admitted the attempt, but the request ended while the reservation was made, so nothing is
// called, no usage row is written, and the reservation is released (not charged, not left to the
// reaper).
func TestBudgetReleasesAttemptThatCannotStart(t *testing.T) {
	postModes(t, func(t *testing.T, extra string) {
		ctx, cancel := context.WithCancel(t.Context())
		spy := &budgetSpy{afterReserve: cancel}
		e := newRouteEnv(t, routeSetup{
			cloud: forbidden(t), cloudStream: forbiddenStream(t),
			local: forbidden(t), localStream: forbiddenStream(t), budget: spy,
		})
		e.postCtx(ctx, t, body("secondary", "hi", extra), nil)

		if n := len(e.cloud.calls()) + len(e.local.calls()); n != 0 {
			t.Errorf("provider calls = %d, want none", n)
		}
		e.noEvents(t)
		issued, released := spy.issued(), spy.releases()
		if len(issued) != 1 || !slices.Equal(released, issued) {
			t.Errorf("issued %v, released %v; want the one reservation released", issued, released)
		}
	})
}

// A reservation that belongs to an attempt that started, or that was never made, is not
// released: the usage row settles the first, and a refusal has nothing to release.
func TestBudgetStartedAttemptsAreNotReleased(t *testing.T) {
	t.Run("retry then success", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newRouteEnv(t, routeSetup{
			cloud: func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
				if provider.AttemptFromContext(ctx) == 1 {
					return provider.ChatResult{}, fakeStatus(http.StatusInternalServerError, "")
				}
				return cloudResult(ctx, req)
			}, budget: spy,
		})
		if rec := e.post(t, body("secondary", "hi", ""), nil); rec.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rec.Code, rec.Body)
		}
		if got := len(e.events(t)); got != 2 {
			t.Fatalf("usage events = %d, want 2", got)
		}
		if released := spy.releases(); len(released) != 0 {
			t.Errorf("released %v, want none: both attempts started and are settled by their usage rows", released)
		}
	})
	t.Run("refusal", func(t *testing.T) {
		spy := &budgetSpy{refuse: exhausted}
		e := newRouteEnv(t, routeSetup{cloud: forbidden(t), budget: spy})
		e.post(t, body("secondary", "hi", ""), nil)
		if released := spy.releases(); len(released) != 0 {
			t.Errorf("released %v, want none for a refused reservation", released)
		}
	})
	t.Run("a failing release does not change the answer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		spy := &budgetSpy{afterReserve: cancel, releaseErr: fmt.Errorf("connection refused")}
		e := newRouteEnv(t, routeSetup{cloud: forbidden(t), budget: spy})
		e.postCtx(ctx, t, body("secondary", "hi", ""), nil)
		if got := spy.releases(); len(got) != 1 || got[0] == uuid.Nil {
			t.Errorf("released %v, want the one attempt tried once", got)
		}
		e.noEvents(t)
	})
}

// When the provider finished the stream (io.EOF) and only a later write to the client fails,
// the attempt is settled on the usage that the provider reported, not charged its reservation;
// the outcome stays cancelled. A finished stream without reported usage is still charged the
// reservation, and so is a stream that was cut before io.EOF.
func TestBudgetStreamFinishedThenClientWriteFails(t *testing.T) {
	// Events with include_usage: 1 role, 2 "ok", 3 finish, 4 usage, 5 [DONE].
	reported := provider.ChatResult{
		FinishReason: provider.FinishStop, Usage: provider.Usage{InputTokens: 3, OutputTokens: 2},
		UsageSource: provider.UsageFromProvider,
	}
	src := provider.UsageFromProvider
	unreported := provider.ChatResult{FinishReason: provider.FinishStop, UsageSource: provider.UsageUnknown}
	cases := map[string]struct {
		res        provider.ChatResult
		failWrite  int
		failFlush  int
		wantCharge bool
		wantUsage  [2]int32 // input, output tokens of the usage row
		wantSource string
	}{
		"finish chunk write": {res: reported, failWrite: 3, wantUsage: [2]int32{3, 2}, wantSource: src},
		"usage chunk write":  {res: reported, failWrite: 4, wantUsage: [2]int32{3, 2}, wantSource: src},
		"[DONE] write":       {res: reported, failWrite: 5, wantUsage: [2]int32{3, 2}, wantSource: src},
		"[DONE] flush":       {res: reported, failFlush: 5, wantUsage: [2]int32{3, 2}, wantSource: src},
		"finished without usage": {
			res: unreported, failWrite: 3, wantCharge: true, wantSource: provider.UsageUnknown,
		},
		// The stream broke the contract of "finished": Result is not read, so no usage is known.
		"cut before io.EOF (content write)": {res: reported, failWrite: 2, wantCharge: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spy := &budgetSpy{}
			e := newRouteEnv(t, routeSetup{
				cloudStream: &streamScript{recv: words("ok"), res: tc.res},
				budget:      spy,
			})
			w := newOpWriter()
			w.failWrite, w.failFlush, w.err = tc.failWrite, tc.failFlush, io.ErrClosedPipe
			e.h.ServeHTTP(w, chatRequest(t.Context(), body("secondary", "hi", streamWithUsage), nil))

			u := e.oneEvent(t)
			wantOutcome(t, u, store.OutcomeCancelled, "cancelled")
			ids := spy.issued()
			if len(ids) != 1 || u.ReservationID != (uuid.NullUUID{UUID: ids[0], Valid: true}) {
				t.Fatalf("ReservationID = %+v, issued %v; want the one reservation", u.ReservationID, ids)
			}
			if u.ChargeReserved != tc.wantCharge {
				t.Errorf("ChargeReserved = %v, want %v", u.ChargeReserved, tc.wantCharge)
			}
			if u.UsageSource != tc.wantSource {
				t.Errorf("UsageSource = %q, want %q", u.UsageSource, tc.wantSource)
			}
			if got := [2]int32{u.InputTokens, u.OutputTokens}; got != tc.wantUsage {
				t.Errorf("tokens (in, out) = %v, want %v", got, tc.wantUsage)
			}
		})
	}
}
