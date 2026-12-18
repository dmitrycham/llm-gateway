package internalapi_test

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// A reservation that the request outlives before its attempt can start is given back: the gate
// admitted the attempt, but the request ended while the reservation was made, so nothing is
// called, no usage row is written, and the reservation is released (not charged, not left to the
// reaper).
func TestInternalBudgetReleasesAttemptThatCannotStart(t *testing.T) {
	for _, op := range []string{"condense", "generate"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			spy := &budgetSpy{afterReserve: cancel}
			e := newBudgetEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
			serve(e.h, newChatRequest(ctx, internalChatBody(op, "")))

			if n := len(e.local.calls()) + len(e.cloud.calls()); n != 0 {
				t.Errorf("provider calls = %d, want none", n)
			}
			if rows := e.rec.all(); len(rows) != 0 {
				t.Errorf("RecordAttempt calls = %+v, want none", rows)
			}
			issued, released := spy.issued(), spy.releases()
			if len(issued) != 1 || !slices.Equal(released, issued) {
				t.Errorf("issued %v, released %v; want the one reservation released", issued, released)
			}
		})
	}
}

// An attempt that started is settled by its usage row, never released, and a refusal has
// nothing to release.
func TestInternalBudgetStartedAttemptsAreNotReleased(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		spy := &budgetSpy{}
		e := newBudgetEnv(t, "cloud", forbiddenStub(t), cloudStub(), spy)
		if rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", ""))); rr.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", rr.Code, rr.Body)
		}
		if released := spy.releases(); len(released) != 0 {
			t.Errorf("released %v, want none", released)
		}
	})
	t.Run("failure", func(t *testing.T) {
		spy := &budgetSpy{}
		reset := &provider.Error{Class: provider.ClassProviderUnavailable, Provider: "fake"}
		e := newBudgetEnv(t, "cloud", forbiddenStub(t), failing(reset), spy)
		serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if released := spy.releases(); len(released) != 0 {
			t.Errorf("released %v, want none", released)
		}
	})
	t.Run("refusal", func(t *testing.T) {
		spy := &budgetSpy{refuse: exhaustedBudget}
		e := newBudgetEnv(t, "cloud", forbiddenStub(t), forbiddenStub(t), spy)
		serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		if released := spy.releases(); len(released) != 0 {
			t.Errorf("released %v, want none", released)
		}
	})
}
