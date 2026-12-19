package internalapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/budget"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// Internal request headers (gateway.yaml). The workspace and the deadline are required; the
// site is optional, and only the chat route reads it.
const (
	WorkspaceIDHeader = "X-Workspace-ID"
	SiteIDHeader      = "X-Site-ID"
	DeadlineHeader    = "X-Request-Deadline-Ms"
)

const (
	// maxEcho bounds the client strings that error messages repeat.
	maxEcho = 64
	// Together these stay within the 5s that shutdown drains beyond GATEWAY_MAX_DEADLINE
	// (cmd/gateway). A keyed generate writes first (generationTimeout) and replies second, so
	// a slow database can cost it the reply at shutdown, never the stored result.
	usageWriteTimeout = 2 * time.Second
	replyWriteTimeout = 2 * time.Second
)

type arrivalKey struct{}

type arrivalInfo struct {
	at                  time.Time
	incomingRequestIDOK bool
}

// Arrival records when the request reached the internal listener and whether the caller
// sent a valid X-Request-ID. It must run before requestid.Middleware so the handler can
// still reject a missing or malformed X-Request-ID with 400 while every response (401 and
// 400 included) carries a valid X-Request-ID.
func Arrival(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := arrivalInfo{
			at:                  time.Now(),
			incomingRequestIDOK: requestid.Valid(r.Header.Get(requestid.Header)),
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), arrivalKey{}, info)))
	})
}

func arrivalFromContext(ctx context.Context, r *http.Request) arrivalInfo {
	if info, ok := ctx.Value(arrivalKey{}).(arrivalInfo); ok {
		return info
	}
	return arrivalInfo{
		at:                  time.Now(),
		incomingRequestIDOK: requestid.Valid(r.Header.Get(requestid.Header)),
	}
}

// AttemptRecorder stores the usage row and the audit event of one provider attempt
// (*store.Store).
type AttemptRecorder interface {
	RecordAttempt(ctx context.Context, u store.UsageEvent, a store.AuditEvent) error
}

// Budgeter reserves the budget of a cloud attempt before the provider call (*store.Store,
// spec §6.4). RecordAttempt settles the reservation; ReleaseReservation gives back the one
// of an attempt that never started.
type Budgeter interface {
	Reserve(ctx context.Context, r store.ReserveRequest, defaults store.Limits) (uuid.UUID, error)
	ReleaseReservation(ctx context.Context, id uuid.UUID) error
}

// AttemptObserver records the metrics of one provider attempt (*metrics.Metrics).
type AttemptObserver interface {
	ObserveAttempt(model, adapter, result string, d time.Duration)
}

type tokenUsageResponse struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// requiredHeaders are the checked headers that every internal operation needs.
type requiredHeaders struct {
	workspaceID uuid.UUID
	// budget counts from arrival and is capped by GATEWAY_MAX_DEADLINE.
	budget time.Duration
	// zeroBudget reports a deadline of 0: no time is left after the caller's margin, so
	// the request gets 504 at once (gateway.yaml).
	zeroBudget bool
}

// checkHeaders checks X-Request-ID, X-Workspace-ID and X-Request-Deadline-Ms, in this
// order. Every error is a 400.
func checkHeaders(r *http.Request, arrived arrivalInfo, maxDeadline time.Duration) (requiredHeaders, *apierror.Error) {
	if !arrived.incomingRequestIDOK {
		return requiredHeaders{}, invalid(requestid.Header, "Header "+requestid.Header+" must be a valid UUID or ULID")
	}
	workspaceID, e := parseWorkspaceID(r.Header.Get(WorkspaceIDHeader))
	if e != nil {
		return requiredHeaders{}, e
	}
	budget, zero, e := parseDeadline(r.Header.Get(DeadlineHeader), maxDeadline)
	if e != nil {
		return requiredHeaders{}, e
	}
	return requiredHeaders{workspaceID: workspaceID, budget: budget, zeroBudget: zero}, nil
}

func parseWorkspaceID(v string) (uuid.UUID, *apierror.Error) {
	if v == "" {
		return uuid.Nil, invalid(WorkspaceIDHeader, "Header "+WorkspaceIDHeader+" is required")
	}
	return parseUUIDHeader(WorkspaceIDHeader, v)
}

// parseSiteID reads the optional X-Site-ID: the result is invalid without the header. It
// reads Values, not Get, so an empty or repeated header does not pass as absent. The gateway
// has no table of sites, so it does not check that the site belongs to the workspace: it
// trusts the caller through the service token, as for X-Workspace-ID.
func parseSiteID(header http.Header) (uuid.NullUUID, *apierror.Error) {
	values := header.Values(SiteIDHeader)
	if len(values) == 0 {
		return uuid.NullUUID{}, nil
	}
	if len(values) > 1 {
		return uuid.NullUUID{}, invalid(SiteIDHeader, "Header "+SiteIDHeader+" must be sent once")
	}
	id, e := parseUUIDHeader(SiteIDHeader, values[0])
	if e != nil {
		return uuid.NullUUID{}, e
	}
	return uuid.NullUUID{UUID: id, Valid: true}, nil
}

// parseUUIDHeader parses v, the value of the header name.
func parseUUIDHeader(name, v string) (uuid.UUID, *apierror.Error) {
	// OpenAPI format: uuid requires the canonical 36-character hyphenated form.
	if len(v) != 36 {
		return uuid.Nil, invalid(name, "Header "+name+" must be a valid UUID")
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return uuid.Nil, invalid(name, "Header "+name+" must be a valid UUID")
	}
	return id, nil
}

func parseDeadline(v string, maxDeadline time.Duration) (budget time.Duration, zero bool, e *apierror.Error) {
	if v == "" {
		return 0, false, invalid(DeadlineHeader, "Header "+DeadlineHeader+" is required")
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if errors.Is(err, strconv.ErrRange) && ms > 0 && allDigits(strings.TrimPrefix(v, "+")) {
		return maxDeadline, false, nil
	}
	if err != nil || ms < 0 {
		return 0, false, invalid(DeadlineHeader, DeadlineHeader+" must be a non-negative integer")
	}
	if ms == 0 {
		return 0, true, nil
	}
	if ms > maxDeadline.Milliseconds() {
		return maxDeadline, false, nil
	}
	return min(time.Duration(ms)*time.Millisecond, maxDeadline), false, nil
}

// readObject reads a body of at most limit bytes that must be a JSON object. Every error
// is a 400.
func readObject(w http.ResponseWriter, r *http.Request, limit int64) (map[string]json.RawMessage, *apierror.Error) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, invalid("", fmt.Sprintf("Request body exceeds %d bytes", limit))
		}
		return nil, invalid("", "Request body could not be read")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return nil, invalid("", "Request body must be a JSON object")
	}
	return raw, nil
}

// beforeCall answers a request whose context ended before the provider call. A client
// that left gets no reply, only the log line goneMsg.
func beforeCall(w http.ResponseWriter, r *http.Request, logger *slog.Logger, goneMsg string) {
	if r.Context().Err() != nil {
		logger.DebugContext(r.Context(), goneMsg, "request_id", requestid.FromContext(r.Context()))
		return
	}
	writeExpired(w, r)
}

// writeExpired answers a request whose time ran out before the provider call. Nothing was
// sent, so it is retryable.
func writeExpired(w http.ResponseWriter, r *http.Request) {
	apierror.Write(w, r, http.StatusGatewayTimeout, apierror.Error{
		Message: "The request deadline expired", Type: apierror.TypeTimeout,
		Code: apierror.CodeTimeout, Retryable: true,
	})
}

// mapped is the reply to a failed attempt and its usage error code.
type mapped struct {
	status     int
	body       apierror.Error
	code       provider.Class
	retryAfter time.Duration
}

func mapError(pe *provider.Error, deadlineHit bool) mapped {
	switch {
	case (deadlineHit && pe.Status == 0) || pe.Class == provider.ClassTimeout:
		return mapped{
			status: http.StatusGatewayTimeout, code: provider.ClassTimeout,
			body: apierror.Error{Message: "The request deadline expired", Type: apierror.TypeTimeout, Code: apierror.CodeTimeout},
		}
	case pe.Class == provider.ClassRateLimited:
		// Retryable only if no earlier attempt may have been billed (gateway.yaml RateLimited).
		return mapped{
			status: http.StatusTooManyRequests, code: provider.ClassRateLimited, retryAfter: pe.RetryAfter,
			body: apierror.Error{
				Message: "Too many requests, retry later", Type: apierror.TypeRateLimit,
				Code: apierror.CodeRateLimited, Retryable: pe.NotSent,
			},
		}
	case pe.Class == provider.ClassProviderUnavailable || (pe.Class == provider.ClassProviderError && pe.Retryable):
		return mapped{
			status: http.StatusServiceUnavailable, code: provider.ClassProviderUnavailable, retryAfter: pe.RetryAfter,
			body: apierror.Error{
				Message: "The model service is temporarily unavailable", Type: apierror.TypeAPI,
				Code: apierror.CodeProviderUnavailable, Retryable: pe.NotSent,
			},
		}
	default:
		return mapped{
			status: http.StatusBadGateway, code: provider.ClassProviderError,
			body: apierror.Error{Message: "The model provider returned an error", Type: apierror.TypeAPI, Code: apierror.CodeProviderError},
		}
	}
}

// writeFailure sends and flushes the reply to a failed attempt, so recording the attempt
// does not delay it.
func writeFailure(w http.ResponseWriter, r *http.Request, m mapped) {
	if m.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(m.retryAfter.Seconds()))))
	}
	limitWrite(w)
	apierror.Write(w, r, m.status, m.body)
	flush(w)
}

// asProviderError returns err as a *provider.Error; anything else is a provider_error.
func asProviderError(err error, providerName string) *provider.Error {
	if pe, ok := errors.AsType[*provider.Error](err); ok {
		return pe
	}
	return &provider.Error{Class: provider.ClassProviderError, Provider: providerName, Err: err}
}

// reportAttempt logs the retry of failed attempt n and returns its usage outcome and
// error code. Only the provider's status is logged, never its error text.
func reportAttempt(ctx context.Context, logger *slog.Logger, n int, err error, key retry.Key,
	requestID string,
) (outcome, code string) {
	pe := asProviderError(err, key.Provider)
	attrs := []any{
		"request_id", requestID, "provider", key.Provider, "model", key.Model, "attempt", n,
		"error_class", string(pe.Class),
	}
	if pe.Status != 0 {
		attrs = append(attrs, "provider_status", pe.Status)
	}
	logger.InfoContext(ctx, "retrying provider attempt", attrs...)
	return attemptOutcome(pe)
}

// reportFallback logs the fallback from the model of failed attempt f (from) to the next
// candidate (to), and returns the attempt's usage outcome and error code. Only the
// provider's status is logged, never its error text.
func reportFallback(ctx context.Context, logger *slog.Logger, f retry.FailedAttempt, from, to retry.Key,
	requestID, alias string,
) (outcome, code string) {
	pe := asProviderError(f.Err, from.Provider)
	attrs := []any{
		"request_id", requestID, "model_alias", alias,
		"from_provider", from.Provider, "from_model", from.Model, "to_provider", to.Provider, "to_model", to.Model,
		"attempt", f.N, "error_class", string(pe.Class),
	}
	if pe.Status != 0 {
		attrs = append(attrs, "provider_status", pe.Status)
	}
	logger.InfoContext(ctx, "falling back to the next model", attrs...)
	return attemptOutcome(pe)
}

// attemptOutcome is the usage outcome and error code of a failed attempt that is not the
// last one.
func attemptOutcome(pe *provider.Error) (outcome, code string) {
	if pe.Class == provider.ClassCancelled {
		return store.OutcomeCancelled, string(provider.ClassCancelled)
	}
	return store.OutcomeError, string(mapError(pe, false).code)
}

// notCalled answers a request that ended without an attempt to record: the circuit
// breaker or the budget refused the call, the request ended during a backoff wait, or too
// little time was left after it (the attempt before it is already recorded). A client that
// left gets no reply. attempted reports that an earlier attempt of the request was made.
func notCalled(w http.ResponseWriter, r *http.Request, logger *slog.Logger, callErr error, key retry.Key,
	deadlineHit, attempted bool,
) {
	reqID := requestid.FromContext(r.Context())
	if errors.Is(callErr, retry.ErrCircuitOpen) {
		logger.WarnContext(r.Context(), "circuit breaker open",
			"request_id", reqID, "provider", key.Provider, "model", key.Model)
	}
	if r.Context().Err() != nil {
		logger.DebugContext(r.Context(), "client gone before the next provider attempt", "request_id", reqID)
		return
	}
	writeFailure(w, r, mapNotCalled(callErr, key.Provider, deadlineHit, attempted))
}

// mapNotCalled maps the error of a request that ended without an attempt to record.
func mapNotCalled(callErr error, providerName string, deadlineHit, attempted bool) mapped {
	if m, ok := mapBudgetError(callErr, attempted); ok {
		return m
	}
	return mapError(asProviderError(callErr, providerName), deadlineHit)
}

// mapBudgetError maps a refusal of the budget gate (budget.Gate.Admit) to its gateway.yaml
// response, and reports whether err is one: 402 budget_exceeded when the budget refused,
// 503 dependency_unavailable when the store could not reserve. The 503 is safe to repeat
// only when no attempt of the request was made (attempted false): an earlier one may have
// been billed. Internal calls write no audit event for a refusal.
func mapBudgetError(err error, attempted bool) (mapped, bool) {
	if be, ok := errors.AsType[*store.BudgetExceededError](err); ok {
		msg := "The budget for this workspace is exhausted"
		if be.Scope == store.ScopeSite {
			msg = "The budget for this site is exhausted"
		}
		return mapped{
			status: http.StatusPaymentRequired,
			body: apierror.Error{
				Message: msg, Type: apierror.TypeInsufficientQuota, Code: apierror.CodeBudgetExceeded,
				Details: map[string]any{"scope": be.Scope},
			},
		}, true
	}
	if _, ok := errors.AsType[*budget.UnavailableError](err); ok {
		return postgresUnavailable(!attempted), true
	}
	return mapped{}, false
}

// postgresUnavailable is the 503 dependency_unavailable reply.
func postgresUnavailable(retryable bool) mapped {
	return mapped{
		status: http.StatusServiceUnavailable,
		body: apierror.Error{
			Message: "A required dependency is unavailable", Type: apierror.TypeAPI,
			Code: apierror.CodeDependencyUnavailable, Retryable: retryable,
			Details: map[string]any{"dependency": "postgres"},
		},
	}
}

// attemptNumber is the attempt column value; an unset number counts as the first.
func attemptNumber(n int) int16 {
	return int16(min(max(n, 1), math.MaxInt16)) //nolint:gosec // clamped to the int16 range
}

// storeAttempt writes the usage row and the audit event of an attempt. The write outlives
// the request, and a failed one is only logged: the reply has already been sent.
func storeAttempt(ctx context.Context, recorder AttemptRecorder, logger *slog.Logger,
	u store.UsageEvent, a store.AuditEvent,
) {
	if recorder == nil {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageWriteTimeout)
	defer cancel()
	if err := recorder.RecordAttempt(wctx, u, a); err != nil {
		logger.ErrorContext(ctx, "usage and audit not recorded", "request_id", u.RequestID, "error", err)
	}
}

func invalid(param, msg string) *apierror.Error {
	return &apierror.Error{
		Message: msg, Type: apierror.TypeInvalidRequest, Code: apierror.CodeInvalidRequest, Param: paramPtr(param),
	}
}

func validationFailed(param, msg string, details map[string]any) *apierror.Error {
	return &apierror.Error{
		Message: msg, Type: apierror.TypeInvalidRequest, Code: apierror.CodeValidationFailed,
		Param: paramPtr(param), Details: details,
	}
}

func paramPtr(param string) *string {
	if param == "" {
		return nil
	}
	return &param
}

func isNull(v json.RawMessage) bool {
	return v == nil || bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

func allDigits(s string) bool {
	return s != "" && strings.TrimLeft(s, "0123456789") == ""
}

func firstUnknown(raw map[string]json.RawMessage, known []string) (string, bool) {
	var unknown []string
	for k := range raw {
		if !slices.Contains(known, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return "", false
	}
	slices.Sort(unknown)
	if unknown[0] == "" {
		return `""`, true
	}
	if r := []rune(unknown[0]); len(r) > maxEcho {
		return string(r[:maxEcho]) + "…", true
	}
	return unknown[0], true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func limitWrite(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(replyWriteTimeout))
}

func flush(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
}
