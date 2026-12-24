// Package chatapi serves POST /v1/chat/completions on the public listener: the
// OpenAI-compatible subset of gateway.yaml (ADR-013), as JSON or, with stream=true, as
// Server-Sent Events (ADR-004).
//
// The model alias names a route, not one model: the router turns it into the candidates
// the application's data policy allows (a model and its fallback, or a rule's local and
// cloud model), and the request parameters remove the candidates that do not support them
// (ADR-003, ADR-013, spec §6.1, §6.5). A retryable provider failure is retried by the retry
// runner, and when the retries of a model end, or its breaker is open, the next candidate
// takes over; neither ever happens once the first chunk of a stream was sent. An attempt
// on a cloud model first reserves its worst-case cost in the workspace budget (spec §6.4);
// a refusal moves on to the next candidate like an open breaker, and ends the request with
// 402 when none is left. Every attempt is recorded in gateway.llm_usage_events, in the
// append-only gateway.audit_events (LGW-31) and in the metrics (ADR-011). A request that a
// policy or the budget blocks gets an audit event only.
package chatapi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/budget"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// DeadlineHeader is the client's time budget in milliseconds (gateway.yaml).
const DeadlineHeader = "X-Request-Deadline-Ms"

// idempotencyKeyHeader is refused until replay exists (ADR-009). A client that sends it
// expects a retry with the same key to reuse the first result; ignoring the key would run
// and bill the call twice.
const idempotencyKeyHeader = "Idempotency-Key"

// Operation is the usage label of public chat completions.
const Operation = "chat.completions"

// usageWriteTimeout bounds the usage and audit inserts, which run after the provider
// call and outlive a client that already left.
const usageWriteTimeout = 2 * time.Second

// replyWriteTimeout bounds writing the reply, and each SSE chunk of a stream. A client
// that stops reading must not hold the handler before it records the attempt. A
// stream's writes are also capped at the request deadline plus this timeout, so either
// reply ends by then. Together with usageWriteTimeout it stays within the 5s that
// shutdown drains beyond GATEWAY_MAX_DEADLINE (cmd/gateway).
const replyWriteTimeout = 2 * time.Second

type arrivalKey struct{}

// Arrival stores when the request reached the listener. It must run before
// auth.Middleware, so the client's time budget also covers the API key lookup.
func Arrival(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), arrivalKey{}, time.Now())))
	})
}

// arrivedAt returns the time Arrival stored, or now when it did not run.
func arrivedAt(ctx context.Context) time.Time {
	if t, ok := ctx.Value(arrivalKey{}).(time.Time); ok {
		return t
	}
	return time.Now()
}

// Router returns the candidates of a request for a public model alias under a data
// policy, primary first (*routing.Router). An unknown alias wraps provider.ErrUnknownModel;
// an alias the policy leaves without a candidate is routing.ErrNotAllowed.
type Router interface {
	Candidates(alias string, messages []provider.Message, p catalog.Policy) ([]provider.Route, error)
}

// AttemptRecorder stores the usage row and the audit event of every provider attempt,
// and the audit event of a blocked request (*store.Store).
type AttemptRecorder interface {
	RecordAttempt(ctx context.Context, u store.UsageEvent, a store.AuditEvent) error
	InsertAuditEvent(ctx context.Context, a store.AuditEvent) error
}

// AttemptObserver records the metrics of one provider attempt (*metrics.Metrics).
// result is metrics.ResultSuccess or the usage error code.
type AttemptObserver interface {
	ObserveAttempt(model, adapter, result string, d time.Duration)
	ObserveTTFC(model, adapter string, d time.Duration)
}

// Budgeter reserves the budget of a cloud attempt before the provider call (*store.Store,
// spec §6.4). RecordAttempt settles the reservation; ReleaseReservation gives back the one
// of an attempt that never started.
type Budgeter interface {
	Reserve(ctx context.Context, r store.ReserveRequest, defaults store.Limits) (uuid.UUID, error)
	ReleaseReservation(ctx context.Context, id uuid.UUID) error
}

// Handler serves POST /v1/chat/completions. auth.Middleware and requestid.Middleware
// must run first.
type Handler struct {
	models      Router
	recorder    AttemptRecorder
	observer    AttemptObserver
	maxDeadline time.Duration
	retry       *retry.Runner
	logger      *slog.Logger
	// budgeter is nil when nothing reserves (WithBudget).
	budgeter       Budgeter
	budgetDefaults store.Limits
	reservationTTL time.Duration
}

// New returns the handler. maxDeadline bounds every request (GATEWAY_MAX_DEADLINE).
func New(models Router, recorder AttemptRecorder, observer AttemptObserver, maxDeadline time.Duration,
	logger *slog.Logger,
) *Handler {
	return &Handler{
		models: models, recorder: recorder, observer: observer, maxDeadline: maxDeadline,
		retry: retry.Single(), logger: logger,
	}
}

// WithRetry sets the runner of provider attempts; the default is retry.Single(), and nil
// restores it.
func (h *Handler) WithRetry(r *retry.Runner) *Handler {
	if r == nil {
		r = retry.Single()
	}
	h.retry = r
	return h
}

// WithBudget makes every attempt on a cloud model reserve its worst-case cost in the
// workspace budget first (spec §6.4): defaults are the limits of a new period whose
// workspace has no limits of its own, and ttl how long a reservation lives before the
// reaper settles it. A nil budgeter, the default, reserves nothing.
func (h *Handler) WithBudget(b Budgeter, defaults store.Limits, ttl time.Duration) *Handler {
	h.budgeter, h.budgetDefaults, h.reservationTTL = b, defaults, ttl
	return h
}

// requestBudget is the budget state of one request.
type requestBudget struct {
	// gate reserves before each cloud attempt; its Reservation belongs to the attempt that
	// runs, or that was reported last (report runs before the next gate).
	gate *budget.Gate
	// attempted reports that an earlier attempt of the request was made and reported. It may
	// have reached the provider, so a later failure of the store is not safe to repeat.
	attempted bool
}

// newRequestBudget returns the budget state of one request and its retry.Gate: a cloud
// candidate reserves before each of its attempts, and a refusal moves on to the next
// candidate like an open breaker.
func (h *Handler) newRequestBudget(principal store.Principal, reqID string, cands []provider.Route,
	base provider.ChatRequest,
) (*requestBudget, retry.Gate) {
	b := &requestBudget{gate: budget.NewGate(budget.Request{
		Reserver: h.budgeter, Defaults: h.budgetDefaults, TTL: h.reservationTTL, Logger: h.logger,
		WorkspaceID:   principal.WorkspaceID,
		ApplicationID: uuid.NullUUID{UUID: principal.ApplicationID, Valid: true},
		RequestID:     reqID,
		Operation:     Operation,
		InputTokens:   budget.EstimateChatInput(base.Messages),
	})}
	return b, func(ctx context.Context, n, candidate int) (func(), error) {
		e := cands[candidate].Entry
		// The limit candidateRequest sends. Nil only for a local model, which never reserves.
		var out int64
		if limit := maxOutputTokens(base, e); limit != nil {
			out = int64(*limit)
		}
		return func() { b.gate.Release(ctx) }, b.gate.Admit(ctx, n, e, out)
	}
}

// maxOutputTokens is the output limit sent to the model e: the client's max_tokens, else
// the catalog default of a cloud model (every cloud entry has one), whose reservation is an
// upper bound only when the provider enforces the same limit. A local model gets no limit
// that the client did not set.
func maxOutputTokens(base provider.ChatRequest, e catalog.Entry) *int {
	if base.MaxOutputTokens == nil && e.Cloud() {
		return e.DefaultMaxOutputTokens
	}
	return base.MaxOutputTokens
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The client's budget counts from arrival, so the time spent on the key lookup and on
	// reading and checking the body is taken from it; a request that spent it there never
	// reaches the provider. Those steps are not cut off when the budget ends: a slow body
	// upload is bounded only by the server's ReadTimeout, and the 504 comes after it.
	arrived := arrivedAt(r.Context())
	ctx := r.Context()
	reqID := requestid.FromContext(ctx)
	principal, ok := auth.FromContext(ctx)
	if !ok {
		// Only a wiring bug gets here: the route must sit behind auth.Middleware.
		h.logger.ErrorContext(ctx, "chat request without principal", "request_id", reqID)
		w.Header().Set("WWW-Authenticate", "Bearer")
		apierror.Write(w, r, http.StatusUnauthorized, apierror.Error{
			Message: "API key is missing or invalid", Type: apierror.TypeAuthentication, Code: apierror.CodeUnauthenticated,
		})
		return
	}

	budget, e := h.deadline(r.Header.Get(DeadlineHeader))
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	in, e := decodeRequest(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if e == nil && in.stream {
		// Before the key check, so a refused stream request is still counted as a stream.
		metrics.MarkStream(ctx)
	}
	// The key check needs the decoded body, because a stream gets its own error, but it
	// still wins over every body error and over the model lookup.
	if r.Header.Values(idempotencyKeyHeader) != nil {
		apierror.Write(w, r, http.StatusBadRequest, *idempotencyKeyError(e == nil && in.stream))
		return
	}
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}

	cands, err := h.models.Candidates(in.alias, in.req.Messages, principal.Policy)
	if err != nil {
		// An unknown alias, or one whose models the application's data policy excludes: the
		// same reply, so the policy is not disclosed. Any other error is a wiring bug.
		if !errors.Is(err, provider.ErrUnknownModel) && !errors.Is(err, routing.ErrNotAllowed) {
			h.logger.ErrorContext(ctx, "model routing failed", "request_id", reqID, "error", err)
		}
		apierror.Write(w, r, http.StatusNotFound, apierror.Error{
			Message: fmt.Sprintf("The model '%s' does not exist or you do not have access to it", in.alias),
			Type:    apierror.TypeInvalidRequest, Code: apierror.CodeModelNotFound, Param: paramPtr("model"),
		})
		return
	}
	cands, e = in.capable(cands)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	// The client's fields and, after the PII policy, the messages every attempt sends; each
	// attempt adds its candidate's model settings (candidateRequest).
	base := in.req
	// Once, before any provider call: every attempt of this request, local or cloud, retry
	// or fallback, must get the same redacted messages (ADR-016).
	cloud, anyCloud := firstCloud(cands)
	redactions, blocked := h.applyPIIPolicy(ctx, principal, anyCloud, in.alias, &base)
	if blocked != nil {
		// Reply first, as for an attempt: the audit insert must not delay the 400.
		limitWrite(w)
		apierror.Write(w, r, http.StatusBadRequest, *blocked)
		flush(w)
		h.recordBlocked(ctx, principal, in.alias, cloud, blocked.Code)
		return
	}

	callCtx, cancel := context.WithDeadline(ctx, arrived.Add(budget))
	defer cancel()
	if callCtx.Err() != nil {
		h.beforeCall(w, r)
		return
	}

	a := attempt{
		principal: principal, requestID: reqID, alias: in.alias, route: cands[0], redactions: redactions,
		promptHash: provider.PromptHash(base.Messages),
	}
	rb, gate := h.newRequestBudget(principal, reqID, cands, base)
	if in.stream {
		h.serveStream(callCtx, w, r, a, in, cands, base, arrived, rb, gate)
		return
	}

	var res provider.ChatResult
	run, callErr := h.retry.RunRouteGated(callCtx, breakerKeys(cands), gate, func(at retry.Attempt) error {
		c := cands[at.Candidate]
		var err error
		res, err = c.Adapter.Generate(at.Ctx, candidateRequest(base, c.Entry))
		return err
	}, h.report(ctx, a, cands, rb))
	a.route = cands[run.Candidate]
	a.n, a.latency = run.Attempt, run.Latency
	a.reservation, a.err = rb.gate.Reservation(), run.Err
	deadlineHit := errors.Is(callCtx.Err(), context.DeadlineExceeded)
	switch {
	case callErr == nil:
		a.usage, a.usageSource = res.Usage, res.UsageSource
		// Reply first: the usage and audit write must not delay an answer that is already
		// paid for.
		limitWrite(w)
		writeJSON(w, http.StatusOK, newCompletion(in.alias, res, time.Now()))
		flush(w)
		h.record(ctx, a, store.OutcomeSuccess, "")
	case run.Attempt == 0:
		h.notCalled(w, r, a, callErr, deadlineHit, rb.attempted)
	default:
		h.fail(w, r, a, callErr, deadlineHit)
	}
}

// breakerKey is the circuit breaker of a route: its provider and provider model.
func breakerKey(route provider.Route) retry.Key {
	return retry.Key{Provider: route.Entry.Provider, Model: route.Entry.ProviderModel}
}

// breakerKeys are the circuit breakers of the candidates, in order.
func breakerKeys(cands []provider.Route) []retry.Key {
	keys := make([]retry.Key, len(cands))
	for i, c := range cands {
		keys[i] = breakerKey(c)
	}
	return keys
}

// capable keeps the candidates that support every optional field the request sets, in
// order (ADR-013: a field is never dropped, so a model that does not honour it is never
// called). With none left, it returns the error of the first candidate, which names the
// alias the client asked for.
func (in chatInput) capable(cands []provider.Route) ([]provider.Route, *apierror.Error) {
	out := make([]provider.Route, 0, len(cands))
	for _, c := range cands {
		if in.checkCapabilities(c.Entry) == nil {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, in.checkCapabilities(cands[0].Entry)
	}
	return out, nil
}

// firstCloud returns the first cloud candidate, and whether there is one.
func firstCloud(cands []provider.Route) (provider.Route, bool) {
	for _, c := range cands {
		if c.Entry.Cloud() {
			return c, true
		}
	}
	return provider.Route{}, false
}

// candidateRequest is the provider request of one attempt: the shared base (the client's
// fields and the messages after the PII policy) with the model settings of the candidate's
// catalog entry. The messages are never read from the client again.
func candidateRequest(base provider.ChatRequest, e catalog.Entry) provider.ChatRequest {
	req := base
	req.Model = e.ProviderModel
	// From the catalog only; the closed schema keeps clients from setting it (ADR-013).
	req.ReasoningEffort = e.ReasoningEffort
	// The entry's defaults fill only the fields that the client left out. cmp.Or compares
	// the pointers, so a client's 0 wins.
	req.Temperature = cmp.Or(base.Temperature, e.DefaultTemperature)
	req.PresencePenalty = cmp.Or(base.PresencePenalty, e.DefaultPresencePenalty)
	req.MaxOutputTokens = maxOutputTokens(base, e)
	// For the adapter whose API requires a limit (ADR-013), also for a local entry.
	req.DefaultMaxOutputTokens = e.MaxOutputTokensDefault()
	return req
}

// report records a failed attempt after which the runner retries the same model or falls
// back to the next candidate, and logs which. The provider's error text is not logged:
// the final failure logs it once. The attempt's reservation is the gate's current one: the
// gate of the next attempt runs only after report.
func (h *Handler) report(ctx context.Context, a attempt, cands []provider.Route, rb *requestBudget,
) retry.RouteReport {
	return func(f retry.FailedAttempt) {
		rb.attempted = true
		a.route = cands[f.Candidate]
		a.n, a.latency = f.N, f.Latency
		a.reservation, a.err = rb.gate.Reservation(), f.Err
		pe := asProviderError(f.Err, a.route.Entry.Provider)
		if f.Next == f.Candidate {
			h.logger.InfoContext(ctx, "retrying provider attempt", withStatus([]any{
				"request_id", a.requestID, "provider", a.route.Entry.Provider, "model", a.route.Entry.ProviderModel,
				"attempt", f.N, "error_class", string(pe.Class),
			}, pe)...)
		} else {
			next := cands[f.Next].Entry
			h.logger.InfoContext(ctx, "falling back to the next model", withStatus([]any{
				"request_id", a.requestID, "model_alias", a.alias,
				"from_provider", a.route.Entry.Provider, "from_model", a.route.Entry.ProviderModel,
				"to_provider", next.Provider, "to_model", next.ProviderModel,
				"attempt", f.N, "error_class", string(pe.Class),
			}, pe)...)
		}
		outcome, code := store.OutcomeError, string(mapError(pe, false).code)
		if pe.Class == provider.ClassCancelled {
			outcome, code = store.OutcomeCancelled, string(provider.ClassCancelled)
		}
		h.record(ctx, a, outcome, code)
	}
}

// withStatus adds the provider's status to the log attributes, when it answered with one.
func withStatus(attrs []any, pe *provider.Error) []any {
	if pe.Status != 0 {
		attrs = append(attrs, "provider_status", pe.Status)
	}
	return attrs
}

// asProviderError returns err as a *provider.Error; anything else is a provider_error.
func asProviderError(err error, providerName string) *provider.Error {
	if pe, ok := errors.AsType[*provider.Error](err); ok {
		return pe
	}
	return &provider.Error{Class: provider.ClassProviderError, Provider: providerName, Err: err}
}

// notCalled answers a request that ended without an attempt to record: the circuit
// breaker or the budget refused the call, the request ended during a backoff wait, or too
// little time was left after it (the attempt before it is already recorded). No usage row
// is written here; a budget refusal writes a blocked audit event (budgetRefused).
// attempted reports that an earlier attempt of the request was made.
func (h *Handler) notCalled(w http.ResponseWriter, r *http.Request, a attempt, callErr error, deadlineHit,
	attempted bool,
) {
	if be, ok := errors.AsType[*store.BudgetExceededError](callErr); ok {
		h.budgetRefused(w, r, a, be)
		return
	}
	if errors.Is(callErr, retry.ErrCircuitOpen) {
		h.logger.WarnContext(r.Context(), "circuit breaker open",
			"request_id", a.requestID, "provider", a.route.Entry.Provider, "model", a.route.Entry.ProviderModel)
	}
	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "client gone before the next provider attempt", "request_id", a.requestID)
		return
	}
	if _, ok := errors.AsType[*budget.UnavailableError](callErr); ok {
		// The store could not reserve; budget.Gate logged why. Safe to repeat only when no
		// attempt of the request was made: an earlier one may have been billed.
		writeFailure(w, r, mapped{
			status: http.StatusServiceUnavailable,
			body: apierror.Error{
				Message: "A required dependency is unavailable", Type: apierror.TypeAPI,
				Code: apierror.CodeDependencyUnavailable, Retryable: !attempted,
				Details: map[string]any{"dependency": "postgres"},
			},
		})
		return
	}
	writeFailure(w, r, mapError(asProviderError(callErr, a.route.Entry.Provider), deadlineHit))
}

// budgetRefused answers a request whose last candidate the budget refused (402, spec
// §6.4): nothing was attempted, so no usage row; a blocked audit event records the refusal,
// with the refused candidate as its route. Reply first, as for a PII block.
func (h *Handler) budgetRefused(w http.ResponseWriter, r *http.Request, a attempt, be *store.BudgetExceededError) {
	if r.Context().Err() == nil {
		limitWrite(w)
		apierror.Write(w, r, http.StatusPaymentRequired, apierror.Error{
			Message: "The budget for this workspace is exhausted",
			Type:    apierror.TypeInsufficientQuota, Code: apierror.CodeBudgetExceeded,
			Details: map[string]any{"scope": be.Scope},
		})
		flush(w)
	}
	h.recordBlocked(r.Context(), a.principal, a.alias, a.route, apierror.CodeBudgetExceeded)
}

// attempt is what the usage row, the audit event and the log line need about one
// provider call.
type attempt struct {
	principal store.Principal
	requestID string
	// alias is the model alias the client asked for; route is the candidate of this
	// attempt, which may be a fallback or a rule's model.
	alias string
	route provider.Route
	// n is the 1-based attempt number.
	n       int
	latency time.Duration
	// ttfc is the time from arrival to the first flushed SSE chunk; zero when none was.
	ttfc time.Duration
	// redactions are the personal-data counts by type; nil when redaction did not apply.
	redactions pii.Counts
	// promptHash is the SHA-256 of the messages as sent, after redaction (audit only).
	promptHash []byte
	// usage and usageSource are the counts of a successful attempt, or of a stream that the
	// provider finished but the client left before its last events. Any other failed,
	// cancelled or broken one keeps zeros and an empty source (stored as unknown); when it
	// may have been billed (a timeout, a reset, a broken stream), it is charged its reserved
	// amount instead (budget.ChargeReserved).
	usage       provider.Usage
	usageSource string
	// reservation is the attempt's budget reservation, which record settles; invalid for a
	// local model.
	reservation uuid.NullUUID
	// err is the attempt's own error (retry.Result.Err, not the request's error): nil for a
	// success and for a stream that the provider finished; for a stream that broke or was cut
	// off after its first byte, the cause that ended it. It decides what the attempt is
	// charged.
	err error
}

// applyPIIPolicy applies the application's pii_mode to a request that may reach a cloud
// model: anyCloud reports that any of its candidates is one, even when the primary is
// local, because a fallback must not send what the primary got unredacted (ADR-016). It
// rewrites req.Messages in redact mode and returns the counts, or returns the error for a
// request that block mode refuses; alias is the model the client asked for. A request
// with local candidates only is not checked, and the counts are nil for it and for mode
// off.
func (h *Handler) applyPIIPolicy(ctx context.Context, principal store.Principal, anyCloud bool, alias string,
	req *provider.ChatRequest,
) (pii.Counts, *apierror.Error) {
	if !anyCloud {
		return nil, nil
	}
	switch principal.PIIMode {
	case pii.ModeOff:
		return nil, nil
	case pii.ModeBlock:
		found := pii.Detect(req.Messages)
		if found.Total() == 0 {
			return found, nil
		}
		// Types and counts only: the values never reach a log or a response.
		h.logger.InfoContext(ctx, "request blocked by pii_mode",
			"request_id", requestid.FromContext(ctx), "model_alias", alias, "pii", found)
		types := found.Types()
		return nil, &apierror.Error{
			Message: fmt.Sprintf("The request contains personal data (%s), which this application does not send to "+
				"the model '%s'", strings.Join(types, ", "), alias),
			Type: apierror.TypeInvalidRequest, Code: apierror.CodePIIDetected, Param: paramPtr("messages"),
			Details: map[string]any{"types": types},
		}
	default:
		// redact, and any mode this code does not know: a cloud model gets redacted text
		// rather than raw values when the policy is unclear.
		var counts pii.Counts
		req.Messages, counts = pii.Redact(req.Messages)
		return counts, nil
	}
}

// idempotencyKeyError refuses an Idempotency-Key. A valid stream request gets the
// contract's stream error (ADR-009); anything else gets the generic "not available yet".
func idempotencyKeyError(stream bool) *apierror.Error {
	if stream {
		return invalid(idempotencyKeyHeader, "Idempotency-Key is not supported with stream=true")
	}
	return unsupported(idempotencyKeyHeader,
		"Unsupported parameter: Idempotency-Key. Idempotent replay is not available yet; retry without the header.")
}

// deadline returns the time budget of the request: the header value, clamped to the
// maximum, or the maximum when the header is absent.
func (h *Handler) deadline(v string) (time.Duration, *apierror.Error) {
	if v == "" {
		return h.maxDeadline, nil
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	// A positive value too large for int64 is still a valid integer: clamp it, never
	// reject. ParseInt stops at the overflow, so check that the rest is digits too.
	if errors.Is(err, strconv.ErrRange) && ms > 0 && allDigits(strings.TrimPrefix(v, "+")) {
		return h.maxDeadline, nil
	}
	if err != nil || ms < 1 {
		return 0, invalid(DeadlineHeader, DeadlineHeader+" must be a positive integer")
	}
	// Compare in whole milliseconds first, so the multiplication cannot overflow, then
	// in full precision: a maximum such as 1500us must not grant a 1 ms request 1.5 ms.
	if ms > h.maxDeadline.Milliseconds() {
		return h.maxDeadline, nil
	}
	return min(time.Duration(ms)*time.Millisecond, h.maxDeadline), nil
}

// beforeCall answers a request whose context ended before the provider call. Nothing
// was sent, so a timeout is retryable.
func (h *Handler) beforeCall(w http.ResponseWriter, r *http.Request) {
	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "client gone before the provider call",
			"request_id", requestid.FromContext(r.Context()))
		return
	}
	apierror.Write(w, r, http.StatusGatewayTimeout, apierror.Error{
		Message: "The request deadline expired", Type: apierror.TypeTimeout, Code: apierror.CodeTimeout, Retryable: true,
	})
}

// fail answers a failed attempt with its gateway.yaml error, then records it.
// deadlineHit reports that the request's own time budget ran out during the call.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, a attempt, callErr error, deadlineHit bool) {
	pe := asProviderError(callErr, a.route.Entry.Provider)
	m := mapError(pe, deadlineHit)

	if r.Context().Err() != nil {
		// The client left, so nobody reads a reply; the attempt may still be billed. A real
		// provider failure that raced the disconnect keeps its own code.
		h.logger.DebugContext(r.Context(), "client gone during the provider call",
			"request_id", a.requestID, "error", callErr)
		if pe.Class == provider.ClassCancelled || errors.Is(callErr, context.Canceled) {
			h.record(r.Context(), a, store.OutcomeCancelled, string(provider.ClassCancelled))
		} else {
			h.record(r.Context(), a, store.OutcomeError, string(m.code))
		}
		return
	}

	h.logger.WarnContext(r.Context(), "provider attempt failed",
		"request_id", a.requestID, "provider", a.route.Entry.Provider, "attempt", a.n, "error", callErr)
	writeFailure(w, r, m)
	h.record(r.Context(), a, store.OutcomeError, string(m.code))
}

// writeFailure sends and flushes the reply to a failed request, so recording the attempt
// does not delay it.
func writeFailure(w http.ResponseWriter, r *http.Request, m mapped) {
	if m.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(m.retryAfter.Seconds()))))
	}
	limitWrite(w)
	apierror.Write(w, r, m.status, m.body)
	flush(w)
}

// attemptNumber is the attempt column value of a; an unset number counts as the first.
func attemptNumber(n int) int16 {
	return int16(min(max(n, 1), math.MaxInt16)) //nolint:gosec // clamped to the int16 range
}

// mapped is the client response for a failed attempt and the usage error code.
type mapped struct {
	status     int
	body       apierror.Error
	code       provider.Class
	retryAfter time.Duration
}

// mapError maps a failed attempt to its gateway.yaml response. retryable is true only
// when a retry cannot cause a second paid call.
func mapError(pe *provider.Error, deadlineHit bool) mapped {
	switch {
	// A provider reply (Status set) wins over our deadline: when a 429 arrives just
	// before the budget runs out, the client must still see the 429.
	case (deadlineHit && pe.Status == 0) || pe.Class == provider.ClassTimeout:
		// The attempt was sent and its outcome is unknown: it may be billed, so no retry.
		return mapped{
			status: http.StatusGatewayTimeout, code: provider.ClassTimeout,
			body: apierror.Error{Message: "The request deadline expired", Type: apierror.TypeTimeout, Code: apierror.CodeTimeout},
		}
	case pe.Class == provider.ClassRateLimited:
		// The provider refused this call, but an earlier attempt of the request may have
		// been sent and billed; sentAware then cleared NotSent, and the reply is not safe
		// to repeat (gateway.yaml RateLimited).
		return mapped{
			status: http.StatusTooManyRequests, code: provider.ClassRateLimited, retryAfter: pe.RetryAfter,
			body: apierror.Error{
				Message: "Too many requests, retry later", Type: apierror.TypeRateLimit, Code: apierror.CodeRateLimited,
				Retryable: pe.NotSent,
			},
		}
	case pe.Class == provider.ClassProviderUnavailable || (pe.Class == provider.ClassProviderError && pe.Retryable):
		// A transient failure (5xx, reset, broken body) is not the final provider_error,
		// which ADR-009 stores and replays for 24 h.
		return mapped{
			status: http.StatusServiceUnavailable, code: provider.ClassProviderUnavailable, retryAfter: pe.RetryAfter,
			body: apierror.Error{
				Message: "The model service is temporarily unavailable", Type: apierror.TypeAPI,
				Code: apierror.CodeProviderUnavailable, Retryable: pe.NotSent,
			},
		}
	default:
		// The provider rejected the call: the final provider_error (gateway.yaml
		// ProviderError). Anything unclassified is treated the same way.
		return mapped{
			status: http.StatusBadGateway, code: provider.ClassProviderError,
			body: apierror.Error{Message: "The model provider returned an error", Type: apierror.TypeAPI, Code: apierror.CodeProviderError},
		}
	}
}

// record stores the usage row and the audit event of an attempt, in one transaction,
// and logs it. The write outlives the request, so a client that left still gets its
// rows; a failed write does not change the response, because the provider call has
// already happened. usageWriteTimeout covers the whole transaction.
func (h *Handler) record(ctx context.Context, a attempt, outcome, errorCode string) {
	ms := min(a.latency.Milliseconds(), math.MaxInt32)
	attrs := []any{
		"request_id", a.requestID, "model_alias", a.alias, "provider", a.route.Entry.Provider,
		"model", a.route.Entry.ProviderModel, "attempt", attemptNumber(a.n), "outcome", outcome,
		"error_code", errorCode, "latency_ms", ms,
	}
	if a.ttfc > 0 {
		attrs = append(attrs, "time_to_first_chunk_ms", a.ttfc.Milliseconds())
	}
	if a.redactions != nil {
		attrs = append(attrs, "pii_redactions", a.redactions)
	}
	h.logger.InfoContext(ctx, "provider attempt", attrs...)

	result := errorCode
	if outcome == store.OutcomeSuccess {
		result = metrics.ResultSuccess
	}
	h.observer.ObserveAttempt(a.route.Entry.Alias, a.route.Entry.Provider, result, a.latency)
	if a.ttfc > 0 {
		h.observer.ObserveTTFC(a.route.Entry.Alias, a.route.Entry.Provider, a.ttfc)
	}

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageWriteTimeout)
	defer cancel()
	err := h.recorder.RecordAttempt(wctx, store.UsageEvent{
		WorkspaceID:      a.principal.WorkspaceID,
		ApplicationID:    uuid.NullUUID{UUID: a.principal.ApplicationID, Valid: true},
		RequestID:        a.requestID,
		Operation:        Operation,
		Provider:         a.route.Entry.Provider,
		Model:            a.route.Entry.ProviderModel,
		Attempt:          attemptNumber(a.n),
		LatencyMs:        int32(ms), //nolint:gosec // clamped to MaxInt32 above
		Outcome:          outcome,
		ErrorCode:        errorCode,
		PIIRedactions:    a.redactions,
		InputTokens:      store.ClampTokens(a.usage.InputTokens),
		OutputTokens:     store.ClampTokens(a.usage.OutputTokens),
		CacheWriteTokens: store.ClampTokens(a.usage.CacheWriteTokens),
		CacheReadTokens:  store.ClampTokens(a.usage.CacheReadTokens),
		UsageSource:      a.usageSource,
		ReservationID:    a.reservation,
		// Only a reserved attempt has an amount to charge.
		ChargeReserved: a.reservation.Valid && budget.ChargeReserved(a.err, a.usageSource),
	}, auditEvent(a, outcome, errorCode))
	if err != nil {
		h.logger.ErrorContext(ctx, "usage and audit not recorded", "request_id", a.requestID, "error", err)
	}
}

// writeJSON sends v with a Content-Length, so a flush right after it does not switch
// the response to chunked encoding.
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		// Our own response types always marshal; this guards against a future change.
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// limitWrite sets a write deadline for the reply. Errors are ignored: a writer without
// deadline support (a test recorder) just writes without one.
func limitWrite(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(replyWriteTimeout))
}

// flush sends the buffered reply now. net/http holds a small body until the handler
// returns, so without it the usage insert that follows would delay the reply.
func flush(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
}
