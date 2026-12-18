package internalapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// Chat operation names (gateway.yaml InternalChatRequest.operation).
const (
	OperationCondense = "condense"
	OperationGenerate = "generate"
)

// Idempotency headers (ADR-009). They are checked, but nothing is stored or replayed until
// LGW-60.
const (
	IdempotencyKeyHashHeader     = "X-Idempotency-Key-Hash"
	IdempotencyRequestHashHeader = "X-Idempotency-Request-Hash"
)

const (
	// maxChatBodyBytes caps a chat request body, as on the public route.
	maxChatBodyBytes = 1 << 20
	// maxMetadataBytes caps client_metadata as canonical JSON (ADR-009).
	maxMetadataBytes = 16 << 10
	// sha256HexLen is the length of a SHA-256 in hex (gateway.yaml Sha256Hex).
	sha256HexLen = 64
)

// The request schemas are closed: any other field is an error.
var (
	knownChatFields    = []string{"operation", "messages", "max_output_tokens", "temperature", "client_metadata"}
	knownMessageFields = []string{"role", "content"}
)

// Router returns the candidates of a request for a model alias under a data policy,
// primary first (*routing.Router).
type Router interface {
	Candidates(alias string, messages []provider.Message, p catalog.Policy) ([]provider.Route, error)
}

// ChatConfig holds the model alias of each operation and the data policy of internal
// calls. The gateway picks the model; the caller cannot (ADR-003). An alias may be a rule,
// which picks its model per request, so the candidates are found per request; startup
// (cmd/gateway) checks that the policy leaves each alias a candidate.
type ChatConfig struct {
	Router Router
	// Policy is the data policy of every internal call (GATEWAY_INTERNAL_*): internal calls
	// have no application.
	Policy        catalog.Policy
	CondenseModel string
	GenerateModel string
	MaxDeadline   time.Duration
}

// ChatHandler serves POST /internal/v1/chat/completions: provider attempts through the
// retry runner, with the fallback to the next candidate before any reply.
type ChatHandler struct {
	cfg      ChatConfig
	recorder AttemptRecorder
	observer AttemptObserver
	retry    *retry.Runner
	logger   *slog.Logger
	// budgeter is nil when nothing reserves (WithBudget).
	budgeter       Budgeter
	budgetDefaults store.Limits
	reservationTTL time.Duration
}

// NewChat returns the handler for POST /internal/v1/chat/completions.
func NewChat(cfg ChatConfig, recorder AttemptRecorder, observer AttemptObserver, logger *slog.Logger) *ChatHandler {
	return &ChatHandler{cfg: cfg, recorder: recorder, observer: observer, retry: retry.Single(), logger: logger}
}

// WithRetry sets the runner of provider attempts; the default is retry.Single(), and nil
// restores it.
func (h *ChatHandler) WithRetry(r *retry.Runner) *ChatHandler {
	if r == nil {
		r = retry.Single()
	}
	h.retry = r
	return h
}

// WithBudget makes every attempt on a cloud model reserve its worst-case cost in the
// budget of the X-Workspace-ID workspace first (spec §6.4): defaults are the limits of a
// new period whose workspace has no limits of its own, and ttl how long a reservation
// lives before the reaper settles it. A nil budgeter, the default, reserves nothing.
func (h *ChatHandler) WithBudget(b Budgeter, defaults store.Limits, ttl time.Duration) *ChatHandler {
	h.budgeter, h.budgetDefaults, h.reservationTTL = b, defaults, ttl
	return h
}

// chatBudget is the budget state of one request.
type chatBudget struct {
	// gate reserves before each cloud attempt; its Reservation belongs to the attempt that
	// runs, or that was reported last (report runs before the next gate).
	gate *budget.Gate
	// attempted reports that an earlier attempt of the request was made and reported.
	attempted bool
}

// chatInput is a decoded and checked request body.
type chatInput struct {
	operation       string
	messages        []provider.Message
	maxOutputTokens int
	temperature     *float64
	// metadata is the caller's client_metadata, byte for byte; nil when absent.
	metadata json.RawMessage
}

type chatResponse struct {
	Content      string            `json:"content"`
	FinishReason string            `json:"finish_reason"`
	Provider     string            `json:"provider"`
	Model        string            `json:"model"`
	Usage        chatUsageResponse `json:"usage"`
	UsageSource  string            `json:"usage_source"`
	LatencyMs    int64             `json:"latency_ms"`
	Replayed     bool              `json:"replayed"`
	// ClientMetadata is raw, so large numbers keep their value.
	ClientMetadata json.RawMessage `json:"client_metadata,omitempty"`
	RequestID      string          `json:"request_id"`
}

// chatUsageResponse is gateway.yaml TokenUsage with the cache counts, always sent.
type chatUsageResponse struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens"`
}

func (h *ChatHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	arrived := arrivalFromContext(ctx, r)
	reqID := requestid.FromContext(ctx)

	hdr, e := checkHeaders(r, arrived, h.cfg.MaxDeadline)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	idempotent, e := checkIdempotencyHeaders(r.Header)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	if hdr.zeroBudget {
		writeExpired(w, r)
		return
	}

	raw, e := readObject(w, r, maxChatBodyBytes)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	in, e := decodeChatRequest(raw)
	if e != nil {
		apierror.Write(w, r, http.StatusUnprocessableEntity, *e)
		return
	}
	alias := h.cfg.GenerateModel
	if in.operation == OperationCondense {
		alias = h.cfg.CondenseModel
	}
	cands, err := h.cfg.Router.Candidates(alias, in.messages, h.cfg.Policy)
	if err != nil {
		// Startup checks every configured alias under the internal policy, so this is a
		// wiring bug. Nothing was sent, but a repeat would fail the same way.
		h.logger.ErrorContext(ctx, "internal chat routing failed",
			"request_id", reqID, "operation", in.operation, "model_alias", alias, "error", err)
		writeFailure(w, r, mapped{
			status: http.StatusServiceUnavailable, code: provider.ClassProviderUnavailable,
			body: apierror.Error{
				Message: "The model service is temporarily unavailable", Type: apierror.TypeAPI,
				Code: apierror.CodeProviderUnavailable,
			},
		})
		return
	}
	if in.temperature != nil {
		// Never dropped silently (ADR-013): only the candidates that support it remain.
		cands = slices.DeleteFunc(cands, func(c provider.Route) bool { return !c.Entry.Supports("temperature") })
		if len(cands) == 0 {
			apierror.Write(w, r, http.StatusUnprocessableEntity, *validationFailed("temperature",
				"temperature is not supported by the model configured for "+in.operation, nil))
			return
		}
	}
	if idempotent && in.operation == OperationCondense {
		apierror.Write(w, r, http.StatusBadRequest, *invalid(IdempotencyKeyHashHeader,
			"Idempotency headers are only allowed with operation generate"))
		return
	}

	// An internal call has no application and so no pii_mode: a request that may reach a
	// cloud model always gets redacted text (ADR-016), also on a local primary. Once,
	// before any provider call: every retry and fallback reuses the redacted messages.
	var redactions pii.Counts
	if slices.ContainsFunc(cands, func(c provider.Route) bool { return c.Entry.Cloud() }) {
		in.messages, redactions = pii.Redact(in.messages)
	}

	callCtx, cancel := context.WithDeadline(ctx, arrived.at.Add(hdr.budget))
	defer cancel()
	if callCtx.Err() != nil {
		beforeCall(w, r, h.logger, "client gone before the internal chat call")
		return
	}

	a := chatAttempt{
		workspaceID: hdr.workspaceID,
		requestID:   reqID,
		operation:   in.operation,
		alias:       alias,
		localOnly:   h.cfg.Policy.LocalOnly,
		route:       cands[0],
		redactions:  redactions,
		promptHash:  provider.PromptHash(in.messages),
	}
	keys := make([]retry.Key, len(cands))
	for i, c := range cands {
		keys[i] = retry.Key{Provider: c.Entry.Provider, Model: c.Entry.ProviderModel}
	}
	cb := &chatBudget{gate: budget.NewGate(budget.Request{
		Reserver: h.budgeter, Defaults: h.budgetDefaults, TTL: h.reservationTTL, Logger: h.logger,
		WorkspaceID: hdr.workspaceID,
		// ApplicationID stays invalid: internal calls have no application.
		RequestID:   reqID,
		Operation:   in.operation,
		InputTokens: budget.EstimateChatInput(in.messages),
	})}
	// A cloud candidate reserves before each of its attempts, with max_output_tokens (always
	// set: the contract requires it) as the output bound; a refusal moves on to the next
	// candidate like an open breaker.
	gate := func(ctx context.Context, n, candidate int) (func(), error) {
		return func() { cb.gate.Release(ctx) },
			cb.gate.Admit(ctx, n, cands[candidate].Entry, int64(in.maxOutputTokens))
	}
	var res provider.ChatResult
	run, callErr := h.retry.RunRouteGated(callCtx, keys, gate, func(at retry.Attempt) error {
		c := cands[at.Candidate]
		var err error
		res, err = c.Adapter.Generate(at.Ctx, provider.ChatRequest{
			Model:           c.Entry.ProviderModel,
			Messages:        in.messages,
			MaxOutputTokens: &in.maxOutputTokens,
			Temperature:     in.temperature,
			ReasoningEffort: c.Entry.ReasoningEffort,
			// max_output_tokens is required here, so the default is only a fallback.
			DefaultMaxOutputTokens: c.Entry.MaxOutputTokensDefault(),
			Operation:              in.operation,
		})
		return err
	}, h.report(ctx, a, cands, cb))
	a.route = cands[run.Candidate]
	a.n, a.latency = run.Attempt, run.Latency
	a.reservation, a.err = cb.gate.Reservation(), run.Err
	if callErr != nil {
		deadlineHit := errors.Is(callCtx.Err(), context.DeadlineExceeded)
		if run.Attempt == 0 {
			notCalled(w, r, h.logger, callErr, keys[run.Candidate], deadlineHit, cb.attempted)
			return
		}
		h.fail(w, r, a, callErr, deadlineHit)
		return
	}
	a.usage, a.usageSource = res.Usage, res.UsageSource

	// Reply first: the usage and audit write must not delay an answer that is already paid for.
	limitWrite(w)
	writeJSON(w, http.StatusOK, chatResponse{
		Content:      res.Content,
		FinishReason: res.FinishReason,
		Provider:     res.Provider,
		Model:        res.Model,
		// input_tokens excludes the cache tokens (gateway.yaml TokenUsage), unlike the public
		// prompt_tokens.
		Usage: chatUsageResponse{
			InputTokens:      res.Usage.InputTokens,
			OutputTokens:     res.Usage.OutputTokens,
			CacheWriteTokens: res.Usage.CacheWriteTokens,
			CacheReadTokens:  res.Usage.CacheReadTokens,
		},
		UsageSource:    res.UsageSource,
		LatencyMs:      time.Since(arrived.at).Milliseconds(),
		ClientMetadata: in.metadata,
		RequestID:      reqID,
	})
	flush(w)
	h.record(ctx, a, store.OutcomeSuccess, "")
}

// checkIdempotencyHeaders applies the rules that do not depend on the body, and reports
// whether the pair was sent. It reads Values, not Get, so an empty or repeated header does
// not pass as absent. Errors never repeat a value.
func checkIdempotencyHeaders(header http.Header) (bool, *apierror.Error) {
	key, request := header.Values(IdempotencyKeyHashHeader), header.Values(IdempotencyRequestHashHeader)
	if len(key) == 0 && len(request) == 0 {
		return false, nil
	}
	const pairMsg = IdempotencyKeyHashHeader + " and " + IdempotencyRequestHashHeader + " must be sent together"
	if len(request) == 0 {
		return false, invalid(IdempotencyRequestHashHeader, pairMsg)
	}
	if len(key) == 0 {
		return false, invalid(IdempotencyKeyHashHeader, pairMsg)
	}
	if e := checkHashHeader(IdempotencyKeyHashHeader, key); e != nil {
		return false, e
	}
	if e := checkHashHeader(IdempotencyRequestHashHeader, request); e != nil {
		return false, e
	}
	return true, nil
}

func checkHashHeader(name string, values []string) *apierror.Error {
	if len(values) > 1 {
		return invalid(name, "Header "+name+" must be sent once")
	}
	if len(values[0]) != sha256HexLen || strings.Trim(values[0], "0123456789abcdef") != "" {
		return invalid(name, "Header "+name+" must be a SHA-256 as 64 lowercase hex characters")
	}
	return nil
}

// decodeChatRequest checks the field rules of InternalChatRequest. Every error is a 422. An
// explicit null breaks the type of any field: the schema has no nullable one.
func decodeChatRequest(raw map[string]json.RawMessage) (chatInput, *apierror.Error) {
	if f, ok := firstUnknown(raw, knownChatFields); ok {
		return chatInput{}, validationFailed(f, "Unknown field: "+f, nil)
	}
	var (
		in chatInput
		e  *apierror.Error
	)
	if in.operation, e = requiredString(raw, "operation", "operation"); e != nil {
		return chatInput{}, e
	}
	if in.operation != OperationCondense && in.operation != OperationGenerate {
		return chatInput{}, validationFailed("operation", "operation must be condense or generate", nil)
	}
	if in.messages, e = decodeChatMessages(raw); e != nil {
		return chatInput{}, e
	}
	if in.maxOutputTokens, e = decodeMaxOutputTokens(raw); e != nil {
		return chatInput{}, e
	}
	if v, ok := raw["temperature"]; ok {
		var t float64
		if isNull(v) || json.Unmarshal(v, &t) != nil || t < 0 || t > 2 {
			return chatInput{}, validationFailed("temperature", "temperature must be a number from 0 to 2", nil)
		}
		in.temperature = &t
	}
	if v, ok := raw["client_metadata"]; ok {
		if in.operation != OperationGenerate {
			return chatInput{}, validationFailed("client_metadata",
				"client_metadata is only allowed with operation generate", nil)
		}
		if e := checkClientMetadata(v); e != nil {
			return chatInput{}, e
		}
		in.metadata = v
	}
	return in, nil
}

func decodeChatMessages(raw map[string]json.RawMessage) ([]provider.Message, *apierror.Error) {
	v, ok := raw["messages"]
	if !ok {
		return nil, validationFailed("messages", "messages is required", nil)
	}
	var items []json.RawMessage
	if isNull(v) || json.Unmarshal(v, &items) != nil {
		return nil, validationFailed("messages", "messages must be an array of objects", nil)
	}
	if len(items) == 0 {
		return nil, validationFailed("messages", "messages must not be empty", nil)
	}
	msgs := make([]provider.Message, len(items))
	for i, item := range items {
		param := fmt.Sprintf("messages[%d]", i)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item, &fields); err != nil || fields == nil {
			return nil, validationFailed(param, param+" must be an object", nil)
		}
		if f, ok := firstUnknown(fields, knownMessageFields); ok {
			return nil, validationFailed(param+"."+f, "Unknown field: "+param+"."+f, nil)
		}
		role, e := requiredString(fields, "role", param+".role")
		if e != nil {
			return nil, e
		}
		switch role {
		case provider.RoleSystem, provider.RoleUser, provider.RoleAssistant:
		default:
			return nil, validationFailed(param+".role", param+".role must be one of system, user, assistant", nil)
		}
		content, e := requiredString(fields, "content", param+".content")
		if e != nil {
			return nil, e
		}
		if content == "" {
			return nil, validationFailed(param+".content", param+".content must not be empty", nil)
		}
		msgs[i] = provider.Message{Role: role, Content: content}
	}
	return msgs, nil
}

// requiredString decodes the string field name; param is its path in the request.
func requiredString(raw map[string]json.RawMessage, name, param string) (string, *apierror.Error) {
	v, ok := raw[name]
	if !ok {
		return "", validationFailed(param, param+" is required", nil)
	}
	var s string
	if isNull(v) || json.Unmarshal(v, &s) != nil {
		return "", validationFailed(param, param+" must be a string", nil)
	}
	return s, nil
}

func decodeMaxOutputTokens(raw map[string]json.RawMessage) (int, *apierror.Error) {
	const name = "max_output_tokens"
	v, ok := raw[name]
	if !ok {
		return 0, validationFailed(name, name+" is required", nil)
	}
	// v is valid JSON, so whatever ParseFloat accepts is a JSON number. A number too large
	// for float64 comes back as ±Inf with ErrRange, and the range check below rejects it.
	s := string(bytes.TrimSpace(v))
	f, err := strconv.ParseFloat(s, 64)
	switch {
	case err != nil && !errors.Is(err, strconv.ErrRange):
		return 0, validationFailed(name, name+" must be an integer", nil)
	case f < 1:
		return 0, validationFailed(name, name+" must be at least 1", nil)
	case f > math.MaxInt32:
		return 0, validationFailed(name, fmt.Sprintf("%s must be at most %d", name, math.MaxInt32), nil)
	case !isInteger(s):
		return 0, validationFailed(name, name+" must be an integer", nil)
	}
	return int(f), nil
}

// isInteger reports whether a JSON number from 1 to 2^31-1 has no fraction, such as 64,
// 64.0 or 6.4e1. It works on the digits, because float64 rounds 1.0000000000000000001 to 1.
func isInteger(s string) bool {
	mantissa, exponent, hasExponent := strings.Cut(strings.ToLower(s), "e")
	shift := 0
	if hasExponent {
		var err error
		if shift, err = strconv.Atoi(exponent); err != nil {
			return false
		}
		// ParseFloat stops reading longer exponents, so its range check means nothing for them.
		if shift >= 10000 || shift <= -10000 {
			return false
		}
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := whole + fraction
	trailingZeros := len(digits) - len(strings.TrimRight(digits, "0"))
	return shift+trailingZeros >= len(fraction)
}

// checkClientMetadata checks the type and the canonical size of client_metadata. The
// caller's whitespace and escapes do not count: the value is decoded and encoded again.
func checkClientMetadata(v json.RawMessage) *apierror.Error {
	const name = "client_metadata"
	dec := json.NewDecoder(bytes.NewReader(v))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return validationFailed(name, name+" must be an object", nil)
	}
	var canonical bytes.Buffer
	enc := json.NewEncoder(&canonical)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return validationFailed(name, name+" must be an object", nil)
	}
	// Encode adds a newline that is not part of the value.
	if canonical.Len()-1 > maxMetadataBytes {
		return validationFailed(name, name+" exceeds 16 KiB", map[string]any{"max_bytes": maxMetadataBytes})
	}
	return nil
}

// chatAttempt is what the usage row, the audit event and the log line need about one
// provider call.
type chatAttempt struct {
	workspaceID uuid.UUID
	requestID   string
	operation   string
	// alias is the configured alias of the operation; route is the candidate of this
	// attempt, which may be a fallback or a rule's model.
	alias string
	// localOnly is the internal data policy (GATEWAY_INTERNAL_LOCAL_ONLY), for the audit.
	localOnly bool
	route     provider.Route
	// n is the 1-based attempt number.
	n       int
	latency time.Duration
	// redactions are the personal-data counts by type; nil for a local model.
	redactions pii.Counts
	// promptHash covers the messages as sent, after redaction.
	promptHash []byte
	// usage and usageSource are the counts of a successful attempt; a failed one keeps
	// zeros and an empty source (stored as unknown), and is charged its reserved amount
	// when it may have been billed (budget.ChargeReserved).
	usage       provider.Usage
	usageSource string
	// reservation is the attempt's budget reservation, which record settles; invalid for a
	// local model.
	reservation uuid.NullUUID
	// err is the attempt's own error (retry.Result.Err, not the request's error), nil for a
	// success. It decides what the attempt is charged.
	err error
}

// fail answers a failed attempt, then records it. deadlineHit reports that the request's
// own time budget ran out during the call.
func (h *ChatHandler) fail(w http.ResponseWriter, r *http.Request, a chatAttempt, callErr error, deadlineHit bool) {
	ctx := r.Context()
	pe := asProviderError(callErr, a.route.Entry.Provider)
	m := mapError(pe, deadlineHit)
	attrs := []any{
		"request_id", a.requestID, "operation", a.operation, "model_alias", a.alias,
		"provider", a.route.Entry.Provider, "attempt", a.n, "error_class", string(pe.Class),
	}
	if pe.Status != 0 {
		// The text of a provider's error reply can quote the prompt, so only the status is logged.
		attrs = append(attrs, "provider_status", pe.Status)
	} else {
		attrs = append(attrs, "error", callErr)
	}

	if ctx.Err() != nil {
		// Nobody reads a reply, but the attempt may still be billed. A real provider failure
		// that raced the disconnect keeps its own code.
		h.logger.DebugContext(ctx, "client gone during the internal chat call", attrs...)
		if pe.Class == provider.ClassCancelled || errors.Is(callErr, context.Canceled) {
			h.record(ctx, a, store.OutcomeCancelled, string(provider.ClassCancelled))
		} else {
			h.record(ctx, a, store.OutcomeError, string(m.code))
		}
		return
	}

	h.logger.WarnContext(ctx, "internal chat attempt failed", attrs...)
	writeFailure(w, r, m)
	h.record(ctx, a, store.OutcomeError, string(m.code))
}

// report records a failed attempt after which the runner retries the same model or falls
// back to the next candidate, and logs which, with the provider's status only: the text
// of its error reply can quote the prompt. The attempt's reservation is the gate's current
// one: the gate of the next attempt runs only after report.
func (h *ChatHandler) report(ctx context.Context, a chatAttempt, cands []provider.Route, cb *chatBudget,
) retry.RouteReport {
	return func(f retry.FailedAttempt) {
		cb.attempted = true
		a.route = cands[f.Candidate]
		a.n, a.latency = f.N, f.Latency
		a.reservation, a.err = cb.gate.Reservation(), f.Err
		from := retry.Key{Provider: a.route.Entry.Provider, Model: a.route.Entry.ProviderModel}
		var outcome, code string
		if f.Next == f.Candidate {
			outcome, code = reportAttempt(ctx, h.logger, f.N, f.Err, from, a.requestID)
		} else {
			next := cands[f.Next].Entry
			outcome, code = reportFallback(ctx, h.logger, f, from,
				retry.Key{Provider: next.Provider, Model: next.ProviderModel}, a.requestID, a.alias)
		}
		h.record(ctx, a, outcome, code)
	}
}

// record logs the attempt, counts it in the metrics and stores its usage row and audit
// event.
func (h *ChatHandler) record(ctx context.Context, a chatAttempt, outcome, errorCode string) {
	entry := a.route.Entry
	ms := min(a.latency.Milliseconds(), math.MaxInt32)
	attrs := []any{
		"request_id", a.requestID, "operation", a.operation, "model_alias", a.alias, "provider", entry.Provider,
		"model", entry.ProviderModel, "attempt", attemptNumber(a.n), "outcome", outcome, "error_code", errorCode,
		"latency_ms", ms,
	}
	if a.redactions != nil {
		attrs = append(attrs, "pii_redactions", a.redactions)
	}
	h.logger.InfoContext(ctx, "internal chat attempt", attrs...)

	result := errorCode
	if outcome == store.OutcomeSuccess {
		result = metrics.ResultSuccess
	}
	if h.observer != nil {
		h.observer.ObserveAttempt(entry.Alias, entry.Provider, result, a.latency)
	}

	storeAttempt(ctx, h.recorder, h.logger, store.UsageEvent{
		WorkspaceID: a.workspaceID,
		// ApplicationID is NULL for internal calls (gateway.llm_usage_events).
		RequestID:        a.requestID,
		Operation:        a.operation,
		Provider:         entry.Provider,
		Model:            entry.ProviderModel,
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
	}, store.AuditEvent{
		WorkspaceID: a.workspaceID,
		RequestID:   a.requestID,
		Operation:   a.operation,
		// The configured alias; the locality, provider and model are the candidate's.
		ModelAlias: a.alias,
		Locality:   entry.LocalityName(),
		Provider:   entry.Provider,
		Model:      entry.ProviderModel,
		Attempt:    attemptNumber(a.n),
		// The policy of internal calls, also for a local model, where it does not apply.
		PIIMode:      pii.ModeRedact,
		LocalOnly:    a.localOnly,
		Outcome:      outcome,
		ErrorCode:    errorCode,
		PromptSHA256: a.promptHash,
	})
}
