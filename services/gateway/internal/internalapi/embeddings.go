// Package internalapi serves the internal model operations (/internal/v1/*) on the
// internal listener (:8081, gateway.yaml tag internal) for the Python RAG service and
// the indexing worker (ADR-003).
package internalapi

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// Required internal request headers (gateway.yaml).
const (
	WorkspaceIDHeader = "X-Workspace-ID"
	DeadlineHeader    = "X-Request-Deadline-Ms"
)

// Embedding operation names (gateway.yaml EmbeddingsRequest.operation).
const (
	OperationEmbedQuery    = "embed_query"
	OperationEmbedDocument = "embed_document"
)

const (
	// maxBodyBytes caps an embedding request body. 64 chunks of ~500 tokens is ~250 KB;
	// 4 MiB leaves headroom while keeping memory bounded.
	maxBodyBytes      = 4 << 20
	maxEcho           = 64
	usageWriteTimeout = 2 * time.Second
	replyWriteTimeout = 2 * time.Second
)

var knownEmbedFields = []string{"operation", "texts"}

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

// AttemptObserver records the metrics of one provider attempt (*metrics.Metrics).
type AttemptObserver interface {
	ObserveAttempt(model, adapter, result string, d time.Duration)
}

// EmbeddingConfig configures the single active embedding model until per-workspace
// embedding profiles exist.
type EmbeddingConfig struct {
	ProviderName string
	Model        string
	Dimensions   int
	MaxBatchSize int
	MaxDeadline  time.Duration
}

// EmbeddingsHandler serves POST /internal/v1/embeddings.
type EmbeddingsHandler struct {
	embedder provider.EmbeddingProvider
	cfg      EmbeddingConfig
	recorder AttemptRecorder
	observer AttemptObserver
	logger   *slog.Logger
}

// NewEmbeddings returns the handler for POST /internal/v1/embeddings.
func NewEmbeddings(embedder provider.EmbeddingProvider, cfg EmbeddingConfig, recorder AttemptRecorder,
	observer AttemptObserver, logger *slog.Logger,
) *EmbeddingsHandler {
	return &EmbeddingsHandler{
		embedder: embedder,
		cfg:      cfg,
		recorder: recorder,
		observer: observer,
		logger:   logger,
	}
}

type embedInput struct {
	operation string
	texts     []string
}

type tokenUsageResponse struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type embeddingsResponse struct {
	Vectors     [][]float64        `json:"vectors"`
	Provider    string             `json:"provider"`
	Model       string             `json:"model"`
	Dimensions  int                `json:"dimensions"`
	Usage       tokenUsageResponse `json:"usage"`
	UsageSource string             `json:"usage_source"`
	RequestID   string             `json:"request_id"`
}

func (h *EmbeddingsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	arrived := arrivalFromContext(ctx, r)
	reqID := requestid.FromContext(ctx)

	if !arrived.incomingRequestIDOK {
		apierror.Write(w, r, http.StatusBadRequest, *invalid(requestid.Header,
			"Header "+requestid.Header+" must be a valid UUID or ULID"))
		return
	}
	workspaceID, e := parseWorkspaceID(r.Header.Get(WorkspaceIDHeader))
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	budget, zeroBudget, e := h.parseDeadline(r.Header.Get(DeadlineHeader))
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	if zeroBudget {
		// gateway.yaml: 0 means no time is left after the caller's margin -> 504 at once.
		apierror.Write(w, r, http.StatusGatewayTimeout, apierror.Error{
			Message: "The request deadline expired", Type: apierror.TypeTimeout,
			Code: apierror.CodeTimeout, Retryable: true,
		})
		return
	}

	in, status, e := decodeEmbeddingsRequest(http.MaxBytesReader(w, r.Body, maxBodyBytes), h.cfg.MaxBatchSize)
	if e != nil {
		apierror.Write(w, r, status, *e)
		return
	}

	callCtx, cancel := context.WithDeadline(ctx, arrived.at.Add(budget))
	defer cancel()
	if callCtx.Err() != nil {
		h.beforeCall(w, r)
		return
	}

	start := time.Now()
	res, callErr := h.embedder.Embed(callCtx, provider.EmbeddingRequest{
		Model:      h.cfg.Model,
		Texts:      in.texts,
		Dimensions: h.cfg.Dimensions,
		Operation:  in.operation,
	})
	latency := time.Since(start)
	if callErr == nil {
		callErr = validateEmbeddingResult(res, len(in.texts), h.cfg.Dimensions, h.cfg.ProviderName)
	}

	a := embedAttempt{
		workspaceID: workspaceID,
		requestID:   reqID,
		operation:   in.operation,
		latency:     latency,
		promptHash:  textsHash(in.texts),
	}
	if callErr == nil {
		// Reply first: the usage and audit write must not delay a response that is already paid for.
		limitWrite(w)
		writeJSON(w, http.StatusOK, embeddingsResponse{
			Vectors:    res.Vectors,
			Provider:   res.Provider,
			Model:      res.Model,
			Dimensions: res.Dimensions,
			Usage: tokenUsageResponse{
				InputTokens:  res.Usage.InputTokens,
				OutputTokens: res.Usage.OutputTokens,
			},
			UsageSource: res.UsageSource,
			RequestID:   reqID,
		})
		flush(w)
		h.record(ctx, a, store.OutcomeSuccess, "")
		return
	}
	h.fail(w, r, a, callErr, errors.Is(callCtx.Err(), context.DeadlineExceeded))
}

type embedAttempt struct {
	workspaceID uuid.UUID
	requestID   string
	operation   string
	latency     time.Duration
	promptHash  []byte
}

func validateEmbeddingResult(res provider.EmbeddingResult, wantCount, wantDims int, providerName string) error {
	if len(res.Vectors) != wantCount {
		return &provider.Error{
			Class: provider.ClassProviderError, Provider: providerName,
			Err: fmt.Errorf("got %d vectors for %d texts", len(res.Vectors), wantCount),
		}
	}
	if res.Dimensions != wantDims {
		return &provider.Error{
			Class: provider.ClassProviderError, Provider: providerName,
			Err: fmt.Errorf("dimensions = %d, want %d", res.Dimensions, wantDims),
		}
	}
	for i, vec := range res.Vectors {
		if len(vec) != wantDims {
			return &provider.Error{
				Class: provider.ClassProviderError, Provider: providerName,
				Err: fmt.Errorf("vector %d has %d dimensions, want %d", i, len(vec), wantDims),
			}
		}
		for _, v := range vec {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return &provider.Error{
					Class: provider.ClassProviderError, Provider: providerName,
					Err: fmt.Errorf("vector %d contains non-finite value", i),
				}
			}
		}
	}
	return nil
}

func parseWorkspaceID(v string) (uuid.UUID, *apierror.Error) {
	if v == "" {
		return uuid.Nil, invalid(WorkspaceIDHeader, "Header "+WorkspaceIDHeader+" is required")
	}
	// OpenAPI format: uuid requires the canonical 36-character hyphenated form.
	if len(v) != 36 {
		return uuid.Nil, invalid(WorkspaceIDHeader, "Header "+WorkspaceIDHeader+" must be a valid UUID")
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return uuid.Nil, invalid(WorkspaceIDHeader, "Header "+WorkspaceIDHeader+" must be a valid UUID")
	}
	return id, nil
}

func (h *EmbeddingsHandler) parseDeadline(v string) (budget time.Duration, zero bool, e *apierror.Error) {
	if v == "" {
		return 0, false, invalid(DeadlineHeader, "Header "+DeadlineHeader+" is required")
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if errors.Is(err, strconv.ErrRange) && ms > 0 && allDigits(strings.TrimPrefix(v, "+")) {
		return h.cfg.MaxDeadline, false, nil
	}
	if err != nil || ms < 0 {
		return 0, false, invalid(DeadlineHeader, DeadlineHeader+" must be a non-negative integer")
	}
	if ms == 0 {
		return 0, true, nil
	}
	if ms > h.cfg.MaxDeadline.Milliseconds() {
		return h.cfg.MaxDeadline, false, nil
	}
	return min(time.Duration(ms)*time.Millisecond, h.cfg.MaxDeadline), false, nil
}

func decodeEmbeddingsRequest(body io.Reader, maxBatchSize int) (embedInput, int, *apierror.Error) {
	data, err := io.ReadAll(body)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return embedInput{}, http.StatusBadRequest, invalid("", fmt.Sprintf("Request body exceeds %d bytes", maxBodyBytes))
		}
		return embedInput{}, http.StatusBadRequest, invalid("", "Request body could not be read")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return embedInput{}, http.StatusBadRequest, invalid("", "Request body must be a JSON object")
	}
	if f, ok := firstUnknown(raw, knownEmbedFields); ok {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed(f, "Unknown field: "+f, nil)
	}

	opRaw, ok := raw["operation"]
	if !ok || isNull(opRaw) {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed("operation", "operation is required", nil)
	}
	var op string
	if err := json.Unmarshal(opRaw, &op); err != nil {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed("operation", "operation must be a string", nil)
	}
	if op != OperationEmbedQuery && op != OperationEmbedDocument {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed("operation",
			"operation must be embed_query or embed_document", nil)
	}

	textsRaw, ok := raw["texts"]
	if !ok || isNull(textsRaw) {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed("texts", "texts is required", nil)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(textsRaw, &items); err != nil {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed("texts", "texts must be an array of strings", nil)
	}
	if len(items) == 0 {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed("texts", "texts must not be empty", nil)
	}
	if len(items) > maxBatchSize {
		return embedInput{}, http.StatusUnprocessableEntity, validationFailed("texts",
			fmt.Sprintf("texts exceeds maximum batch size of %d", maxBatchSize),
			map[string]any{"max_batch_size": maxBatchSize})
	}
	texts := make([]string, len(items))
	for i, item := range items {
		var s string
		if isNull(item) || json.Unmarshal(item, &s) != nil {
			param := fmt.Sprintf("texts[%d]", i)
			return embedInput{}, http.StatusUnprocessableEntity, validationFailed(param, param+" must be a string", nil)
		}
		if s == "" {
			param := fmt.Sprintf("texts[%d]", i)
			return embedInput{}, http.StatusUnprocessableEntity, validationFailed(param, param+" must not be empty", nil)
		}
		texts[i] = s
	}

	return embedInput{operation: op, texts: texts}, 0, nil
}

func (h *EmbeddingsHandler) beforeCall(w http.ResponseWriter, r *http.Request) {
	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "client gone before the embedding call",
			"request_id", requestid.FromContext(r.Context()))
		return
	}
	apierror.Write(w, r, http.StatusGatewayTimeout, apierror.Error{
		Message: "The request deadline expired", Type: apierror.TypeTimeout,
		Code: apierror.CodeTimeout, Retryable: true,
	})
}

func (h *EmbeddingsHandler) fail(w http.ResponseWriter, r *http.Request, a embedAttempt, callErr error, deadlineHit bool) {
	pe, ok := errors.AsType[*provider.Error](callErr)
	if !ok {
		pe = &provider.Error{Class: provider.ClassProviderError, Provider: h.cfg.ProviderName, Err: callErr}
	}
	m := mapError(pe, deadlineHit)

	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "client gone during the embedding call",
			"request_id", a.requestID, "error", callErr)
		if pe.Class == provider.ClassCancelled || errors.Is(callErr, context.Canceled) {
			h.record(r.Context(), a, store.OutcomeCancelled, string(provider.ClassCancelled))
		} else {
			h.record(r.Context(), a, store.OutcomeError, string(m.code))
		}
		return
	}

	h.logger.WarnContext(r.Context(), "embedding attempt failed",
		"request_id", a.requestID, "provider", h.cfg.ProviderName, "error", callErr)
	if m.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(m.retryAfter.Seconds()))))
	}
	limitWrite(w)
	apierror.Write(w, r, m.status, m.body)
	flush(w)
	h.record(r.Context(), a, store.OutcomeError, string(m.code))
}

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
		return mapped{
			status: http.StatusTooManyRequests, code: provider.ClassRateLimited, retryAfter: pe.RetryAfter,
			body: apierror.Error{
				Message: "Too many requests, retry later", Type: apierror.TypeRateLimit,
				Code: apierror.CodeRateLimited, Retryable: true,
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

func (h *EmbeddingsHandler) record(ctx context.Context, a embedAttempt, outcome, errorCode string) {
	ms := min(a.latency.Milliseconds(), math.MaxInt32)
	h.logger.InfoContext(ctx, "embedding attempt",
		"request_id", a.requestID, "operation", a.operation, "provider", h.cfg.ProviderName,
		"model", h.cfg.Model, "outcome", outcome, "error_code", errorCode, "latency_ms", ms)

	result := errorCode
	if outcome == store.OutcomeSuccess {
		result = metrics.ResultSuccess
	}
	if h.observer != nil {
		h.observer.ObserveAttempt(h.cfg.Model, h.cfg.ProviderName, result, a.latency)
	}
	if h.recorder == nil {
		return
	}

	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageWriteTimeout)
	defer cancel()
	err := h.recorder.RecordAttempt(wctx, store.UsageEvent{
		WorkspaceID: a.workspaceID,
		// ApplicationID is NULL for internal calls (gateway.llm_usage_events).
		RequestID: a.requestID,
		Operation: a.operation,
		Provider:  h.cfg.ProviderName,
		Model:     h.cfg.Model,
		Attempt:   1,
		LatencyMs: int32(ms), //nolint:gosec // clamped to MaxInt32 above
		Outcome:   outcome,
		ErrorCode: errorCode,
	}, store.AuditEvent{
		WorkspaceID:  a.workspaceID,
		RequestID:    a.requestID,
		Operation:    a.operation,
		ModelAlias:   h.cfg.Model,
		Locality:     catalog.LocalityLocal,
		Provider:     h.cfg.ProviderName,
		Model:        h.cfg.Model,
		Attempt:      1,
		PIIMode:      pii.ModeOff,
		Outcome:      outcome,
		ErrorCode:    errorCode,
		PromptSHA256: a.promptHash,
	})
	if err != nil {
		h.logger.ErrorContext(ctx, "usage and audit not recorded", "request_id", a.requestID, "error", err)
	}
}

func textsHash(texts []string) []byte {
	b, _ := json.Marshal(texts) //nolint:errchkjson // []string always marshals
	sum := sha256.Sum256(b)
	return sum[:]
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
