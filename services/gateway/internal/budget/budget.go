// Package budget is the gateway side of model prices and budgets (spec §6.3, §6.4,
// ADR-003) that is not SQL: the input estimate a reservation needs before the provider
// call, the budget scope of an operation, what a finished attempt is charged, and the loop
// that settles expired reservations. The reservation, the settlement and every amount in
// USD are SQL (store.Reserve, store.RecordAttempt): Go handles token counts only.
package budget

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/sweep"
)

// Overheads of the input estimate, in tokens: role and framing tokens that the provider
// adds around the text.
const (
	perMessageOverhead = 8
	perRequestOverhead = 16
	perTextOverhead    = 8
)

// EstimateChatInput returns an upper bound of the input tokens of messages: their UTF-8
// bytes (content and name) plus 8 per message and 16 per request. No tokenizer makes more
// tokens than bytes; the overhead covers role and framing tokens. It over-reserves, by
// roughly 3-4 times for English text, which the reservation returns when the attempt
// settles.
func EstimateChatInput(messages []provider.Message) int64 {
	n := int64(perRequestOverhead)
	for _, m := range messages {
		n += int64(len(m.Content)) + int64(len(m.Name)) + perMessageOverhead
	}
	return n
}

// EstimateTexts is the same bound for embedding inputs: their UTF-8 bytes plus 8 per text.
func EstimateTexts(texts []string) int64 {
	var n int64
	for _, t := range texts {
		n += int64(len(t)) + perTextOverhead
	}
	return n
}

// Operations with a scope of their own (gateway.yaml EmbeddingsRequest.operation).
const operationEmbedDocument = "embed_document"

// ScopeFor returns the budget scope of an operation: indexing for embed_document,
// workspace for everything else (chat.completions, condense, generate, embed_query). The
// site budget is not the scope of an operation: Admit adds it to the workspace's.
func ScopeFor(operation string) string {
	if operation == operationEmbedDocument {
		return store.ScopeIndexing
	}
	return store.ScopeWorkspace
}

// ChargeReserved reports whether an attempt is charged its reserved amount rather than its
// reported usage: a success without reported usage (usageSource empty or unknown), or a
// failure that may have been billed: any error that is not a *provider.Error, or one
// without NotSent that has Status 0 (a timeout, a reset, a cancel) or is a broken stream. A
// broken stream may have a status: an error event that follows output, such as Claude's
// overloaded_error after thinking, gets the status of its type, but the output may be
// billed. A failure with NotSent, or an HTTP error reply (the provider answered with a
// status instead of output and billed nothing), costs nothing.
func ChargeReserved(err error, usageSource string) bool {
	if err == nil {
		return usageSource == "" || usageSource == provider.UsageUnknown
	}
	pe, ok := errors.AsType[*provider.Error](err)
	if !ok {
		return true
	}
	return !pe.NotSent && (pe.Status == 0 || errors.Is(err, provider.ErrStreamBroken))
}

// Reserver reserves the budget of one attempt, and releases the reservation of an attempt
// that never started (*store.Store). An ID that Reserve returns together with an error means
// that the reservation may exist, so the caller must release it; uuid.Nil with an error means
// that none exists.
type Reserver interface {
	Reserve(ctx context.Context, r store.ReserveRequest, defaults store.Limits) (uuid.UUID, error)
	ReleaseReservation(ctx context.Context, id uuid.UUID) error
}

// reserveTimeout bounds one reservation, and one release: a short transaction on one period
// row, or two for a call with a site. A release, also the one after a failed reservation, may
// run after the request deadline and before the reply, but then no usage row follows the
// reply, so it takes no more than the handlers' usageWriteTimeout.
const reserveTimeout = 2 * time.Second

// UnavailableError is a reservation that failed for another reason than the budget: the
// store did not answer. The handlers answer 503 dependency_unavailable when it ends the
// request.
type UnavailableError struct {
	Err error
}

func (e *UnavailableError) Error() string { return "budget: reservation failed: " + e.Err.Error() }

func (e *UnavailableError) Unwrap() error { return e.Err }

// Request is what the reservations of one request share.
type Request struct {
	// Reserver is the store; nil reserves nothing (tests that do not care).
	Reserver Reserver
	// Defaults are the limits of a new period whose scope has no budget_limits row.
	Defaults store.Limits
	// TTL is how long a reservation lives before the reaper may settle it.
	TTL    time.Duration
	Logger *slog.Logger

	WorkspaceID uuid.UUID
	// ApplicationID is invalid (NULL) for internal calls.
	ApplicationID uuid.NullUUID
	// SiteID is the site of the call: an attempt in the workspace scope also reserves in its
	// daily budget. Invalid for a call without a site.
	SiteID uuid.NullUUID
	// SiteDefaults are the limits of a new period of a site that has no budget_limits row.
	SiteDefaults store.Limits
	RequestID    string
	Operation    string
	// InputTokens is the upper bound of the request's input (EstimateChatInput).
	InputTokens int64
}

// Gate reserves the budget of each cloud attempt of one request (spec §6.4) and remembers
// the reservation of the attempt it admitted last. The retry runner calls the gate, the
// attempt and its report of one request in turn, never at once, so Gate needs no lock.
type Gate struct {
	req     Request
	current uuid.NullUUID
}

// NewGate returns the gate of one request.
func NewGate(r Request) *Gate {
	return &Gate{req: r}
}

// Admit reserves attempt n on the catalog entry e, whose max output tokens are
// outputTokens. A local model never reserves (decision of LGW-59: only cloud models count
// against a budget), and then Admit returns nil and Reservation is invalid. It returns:
//
//   - *store.BudgetExceededError when a period, the workspace's or the site's, refuses the
//     attempt;
//   - the timeout or cancelled *provider.Error when ctx ended meanwhile;
//   - *UnavailableError for any other failure.
//
// Each refusal is logged: the handler records nothing for an attempt that never started.
//
// When Reserve cannot tell whether its COMMIT took effect (the reply was lost), Admit
// releases the reservation itself before it returns. A COMMIT that takes effect only after
// that release stays with the reaper: the release cannot see an uncommitted row.
func (g *Gate) Admit(ctx context.Context, n int, e catalog.Entry, outputTokens int64) error {
	g.current = uuid.NullUUID{}
	if g.req.Reserver == nil || !e.Cloud() {
		return nil
	}
	scope := ScopeFor(g.req.Operation)
	var site *store.SiteBudget
	if g.req.SiteID.Valid && scope == store.ScopeWorkspace {
		site = &store.SiteBudget{ID: g.req.SiteID.UUID, Defaults: g.req.SiteDefaults}
	}
	rctx, cancel := context.WithTimeout(ctx, reserveTimeout)
	defer cancel()
	id, err := g.req.Reserver.Reserve(rctx, store.ReserveRequest{
		Scope:         scope,
		ScopeID:       g.req.WorkspaceID,
		Site:          site,
		WorkspaceID:   g.req.WorkspaceID,
		ApplicationID: g.req.ApplicationID,
		RequestID:     g.req.RequestID,
		Operation:     g.req.Operation,
		Provider:      e.Provider,
		Model:         e.ProviderModel,
		Attempt:       int16(min(max(n, 1), math.MaxInt16)), //nolint:gosec // clamped to the int16 range
		InputTokens:   g.req.InputTokens,
		// A client may send any int64 as max_tokens; no model writes 2^31 tokens, and the cap
		// keeps the sums of Reserve inside bigint, so a huge value is refused, not an error.
		OutputTokens: min(max(outputTokens, 0), math.MaxInt32),
		TTL:          g.req.TTL,
	}, g.req.Defaults)
	if err == nil {
		g.current = uuid.NullUUID{UUID: id, Valid: true}
		return nil
	}
	attrs := []any{
		"request_id", g.req.RequestID, "operation", g.req.Operation, "provider", e.Provider,
		"model", e.ProviderModel, "attempt", n,
	}
	if g.req.SiteID.Valid {
		attrs = append(attrs, "site_id", g.req.SiteID.UUID.String())
	}
	if be, ok := errors.AsType[*store.BudgetExceededError](err); ok {
		g.req.Logger.InfoContext(ctx, "budget refused attempt", append(attrs, "scope", be.Scope)...)
		return be
	}
	// The error is chosen before the release: the request may end during it, and that must not
	// turn a store failure into a timeout.
	var failure error
	if perr := provider.FromContext(ctx, e.Provider); perr != nil {
		// The request ended while the store worked: its own end, not a store failure.
		failure = perr
	} else {
		g.req.Logger.ErrorContext(ctx, "budget reservation failed", append(attrs, "error", err)...)
		failure = &UnavailableError{Err: err}
	}
	if id != uuid.Nil {
		g.release(ctx, id)
	}
	return failure
}

// Release gives back the reservation of the attempt Admit admitted last, which never
// started: nothing is charged. It outlives ctx, which may have ended. A failure is only
// logged: the reaper then settles the reservation and charges it.
func (g *Gate) Release(ctx context.Context) {
	if !g.current.Valid {
		return
	}
	id := g.current.UUID
	g.current = uuid.NullUUID{}
	g.release(ctx, id)
}

// release removes reservation id from the store. It outlives ctx, which may have ended, and
// only logs a failure.
func (g *Gate) release(ctx context.Context, id uuid.UUID) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reserveTimeout)
	defer cancel()
	if err := g.req.Reserver.ReleaseReservation(rctx, id); err != nil {
		g.req.Logger.ErrorContext(ctx, "budget reservation not released",
			"request_id", g.req.RequestID, "operation", g.req.Operation, "error", err)
	}
}

// Reservation is the reservation of the attempt Admit admitted last; invalid when that was
// a local model, when Admit refused it, or after Release.
func (g *Gate) Reservation() uuid.NullUUID {
	return g.current
}

// Reaper settles expired reservations (*store.Store).
type Reaper interface {
	ReapExpiredReservations(ctx context.Context, limit int) (int, error)
}

// reapBatch is the most reservations one reap transaction settles.
const reapBatch = 100

// RunReaper calls ReapExpiredReservations every interval until ctx ends, in batches of 100
// while a batch comes back full. The first pass runs at once. It logs the count when it is
// not 0, and every error; an error ends the pass, and the next interval tries again, so a
// database that is down only fills the log.
func RunReaper(ctx context.Context, r Reaper, interval time.Duration, logger *slog.Logger) {
	sweep.Run(ctx, sweep.Job{
		Interval: interval,
		Batch:    reapBatch,
		Do:       r.ReapExpiredReservations,
		DoneMsg:  "expired budget reservations settled",
		ErrorMsg: "budget reservations not reaped",
		Logger:   logger,
	})
}
