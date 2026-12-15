// Package chatapi serves POST /v1/chat/completions on the public listener: the
// OpenAI-compatible subset of gateway.yaml (ADR-013), as JSON or, with stream=true, as
// Server-Sent Events (ADR-004).
//
// A retryable provider failure is retried by the retry runner (ADR-003), but never once
// the first chunk of a stream was sent; fallback comes later. Every attempt is recorded
// in gateway.llm_usage_events, in the append-only gateway.audit_events (LGW-31) and in
// the metrics (ADR-011). A request that a policy
// blocks gets an audit event only.
package chatapi

import (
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
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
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

// Resolver maps a public model alias to its route (*provider.Registry).
type Resolver interface {
	Resolve(alias string) (provider.Route, error)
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

// Handler serves POST /v1/chat/completions. auth.Middleware and requestid.Middleware
// must run first.
type Handler struct {
	models      Resolver
	recorder    AttemptRecorder
	observer    AttemptObserver
	maxDeadline time.Duration
	retry       *retry.Runner
	logger      *slog.Logger
}

// New returns the handler. maxDeadline bounds every request (GATEWAY_MAX_DEADLINE).
func New(models Resolver, recorder AttemptRecorder, observer AttemptObserver, maxDeadline time.Duration,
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

	route, err := h.models.Resolve(in.alias)
	if err != nil {
		// The only Resolve error is an unknown alias.
		apierror.Write(w, r, http.StatusNotFound, apierror.Error{
			Message: fmt.Sprintf("The model '%s' does not exist or you do not have access to it", in.alias),
			Type:    apierror.TypeInvalidRequest, Code: apierror.CodeModelNotFound, Param: paramPtr("model"),
		})
		return
	}
	if e := in.checkCapabilities(route.Entry); e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	req := in.req
	req.Model = route.Entry.ProviderModel
	// From the catalog only; the closed schema keeps clients from setting it (ADR-013).
	req.ReasoningEffort = route.Entry.ReasoningEffort
	// The output limit when the client sets none; the Claude API requires one (ADR-013).
	req.DefaultMaxOutputTokens = route.Entry.MaxOutputTokensDefault()
	// Once, before any provider call: every attempt of this request, including a later
	// retry or fallback, must get the redacted messages (ADR-016).
	redactions, blocked := h.applyPIIPolicy(ctx, principal, route, &req)
	if blocked != nil {
		// Reply first, as for an attempt: the audit insert must not delay the 400.
		limitWrite(w)
		apierror.Write(w, r, http.StatusBadRequest, *blocked)
		flush(w)
		h.recordBlocked(ctx, principal, route, blocked.Code)
		return
	}

	callCtx, cancel := context.WithDeadline(ctx, arrived.Add(budget))
	defer cancel()
	if callCtx.Err() != nil {
		h.beforeCall(w, r)
		return
	}

	a := attempt{
		principal: principal, requestID: reqID, route: route, redactions: redactions,
		promptHash: provider.PromptHash(req.Messages),
	}
	if in.stream {
		h.serveStream(callCtx, w, r, a, in, req, arrived)
		return
	}

	var res provider.ChatResult
	run, callErr := h.retry.Run(callCtx, breakerKey(route), func(at retry.Attempt) error {
		var err error
		res, err = route.Adapter.Generate(at.Ctx, req)
		return err
	}, h.report(ctx, a))
	a.n, a.latency = run.Attempt, run.Latency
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
		h.notCalled(w, r, a, callErr, deadlineHit)
	default:
		h.fail(w, r, a, callErr, deadlineHit)
	}
}

// breakerKey is the circuit breaker of a route: its provider and provider model.
func breakerKey(route provider.Route) retry.Key {
	return retry.Key{Provider: route.Entry.Provider, Model: route.Entry.ProviderModel}
}

// report records a failed attempt that the runner retries, and logs the retry. The
// provider's error text is not logged: the final failure logs it once.
func (h *Handler) report(ctx context.Context, a attempt) retry.Report {
	return func(n int, latency time.Duration, err error) {
		a.n, a.latency = n, latency
		pe := asProviderError(err, a.route.Entry.Provider)
		attrs := []any{
			"request_id", a.requestID, "provider", a.route.Entry.Provider, "model", a.route.Entry.ProviderModel,
			"attempt", n, "error_class", string(pe.Class),
		}
		if pe.Status != 0 {
			attrs = append(attrs, "provider_status", pe.Status)
		}
		h.logger.InfoContext(ctx, "retrying provider attempt", attrs...)
		outcome, code := store.OutcomeError, string(mapError(pe, false).code)
		if pe.Class == provider.ClassCancelled {
			outcome, code = store.OutcomeCancelled, string(provider.ClassCancelled)
		}
		h.record(ctx, a, outcome, code)
	}
}

// asProviderError returns err as a *provider.Error; anything else is a provider_error.
func asProviderError(err error, providerName string) *provider.Error {
	if pe, ok := errors.AsType[*provider.Error](err); ok {
		return pe
	}
	return &provider.Error{Class: provider.ClassProviderError, Provider: providerName, Err: err}
}

// notCalled answers a request that ended without an attempt to record: the circuit
// breaker refused the call, the request ended during a backoff wait, or too little time
// was left after it (the attempt before it is already recorded). Nothing is recorded here.
func (h *Handler) notCalled(w http.ResponseWriter, r *http.Request, a attempt, callErr error, deadlineHit bool) {
	if errors.Is(callErr, retry.ErrCircuitOpen) {
		h.logger.WarnContext(r.Context(), "circuit breaker open",
			"request_id", a.requestID, "provider", a.route.Entry.Provider, "model", a.route.Entry.ProviderModel)
	}
	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "client gone before the next provider attempt", "request_id", a.requestID)
		return
	}
	writeFailure(w, r, mapError(asProviderError(callErr, a.route.Entry.Provider), deadlineHit))
}

// attempt is what the usage row, the audit event and the log line need about one
// provider call.
type attempt struct {
	principal store.Principal
	requestID string
	route     provider.Route
	// n is the 1-based attempt number.
	n       int
	latency time.Duration
	// ttfc is the time from arrival to the first flushed SSE chunk; zero when none was.
	ttfc time.Duration
	// redactions are the personal-data counts by type; nil when redaction did not apply.
	redactions pii.Counts
	// promptHash is the SHA-256 of the messages as sent, after redaction (audit only).
	promptHash []byte
	// usage and usageSource are the counts of a successful attempt. A failed, cancelled or
	// broken one keeps zeros and an empty source (stored as unknown): partial usage of
	// broken streams comes with budgets (LGW-59).
	usage       provider.Usage
	usageSource string
}

// applyPIIPolicy applies the application's pii_mode to a request for a cloud model
// (ADR-016). It rewrites req.Messages in redact mode and returns the counts, or returns
// the error for a request that block mode refuses. Local models are not checked, and the
// counts are nil for them and for mode off.
func (h *Handler) applyPIIPolicy(ctx context.Context, principal store.Principal, route provider.Route,
	req *provider.ChatRequest,
) (pii.Counts, *apierror.Error) {
	if !route.Entry.Cloud() {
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
			"request_id", requestid.FromContext(ctx), "model_alias", route.Entry.Alias, "pii", found)
		types := found.Types()
		return nil, &apierror.Error{
			Message: fmt.Sprintf("The request contains personal data (%s), which this application does not send to "+
				"the model '%s'", strings.Join(types, ", "), route.Entry.Alias),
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
		// The provider refused the call, so nothing was billed.
		return mapped{
			status: http.StatusTooManyRequests, code: provider.ClassRateLimited, retryAfter: pe.RetryAfter,
			body: apierror.Error{
				Message: "Too many requests, retry later", Type: apierror.TypeRateLimit, Code: apierror.CodeRateLimited,
				Retryable: true,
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
		"request_id", a.requestID, "model_alias", a.route.Entry.Alias, "provider", a.route.Entry.Provider,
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
