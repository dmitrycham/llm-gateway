// Package internalapi serves the internal model operations (/internal/v1/*) on the
// internal listener (:8081, gateway.yaml tag internal) for the Python RAG service and
// the indexing worker (ADR-003).
package internalapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// Embedding operation names (gateway.yaml EmbeddingsRequest.operation).
const (
	OperationEmbedQuery    = "embed_query"
	OperationEmbedDocument = "embed_document"
)

// maxEmbedBodyBytes caps an embedding request body. 64 chunks of ~500 tokens is ~250 KB;
// 4 MiB leaves headroom while keeping memory bounded.
const maxEmbedBodyBytes = 4 << 20

var knownEmbedFields = []string{"operation", "texts"}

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
	retry    *retry.Runner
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
		retry:    retry.Single(),
		logger:   logger,
	}
}

// WithRetry sets the runner of provider attempts; the default is retry.Single(), and nil
// restores it. Embeddings retry the same model only.
func (h *EmbeddingsHandler) WithRetry(r *retry.Runner) *EmbeddingsHandler {
	if r == nil {
		r = retry.Single()
	}
	h.retry = r
	return h
}

type embedInput struct {
	operation string
	texts     []string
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

	hdr, e := checkHeaders(r, arrived, h.cfg.MaxDeadline)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	if hdr.zeroBudget {
		writeExpired(w, r)
		return
	}

	raw, e := readObject(w, r, maxEmbedBodyBytes)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	in, e := decodeEmbeddingsRequest(raw, h.cfg.MaxBatchSize)
	if e != nil {
		apierror.Write(w, r, http.StatusUnprocessableEntity, *e)
		return
	}

	callCtx, cancel := context.WithDeadline(ctx, arrived.at.Add(hdr.budget))
	defer cancel()
	if callCtx.Err() != nil {
		beforeCall(w, r, h.logger, "client gone before the embedding call")
		return
	}

	a := embedAttempt{
		workspaceID: hdr.workspaceID,
		requestID:   reqID,
		operation:   in.operation,
		promptHash:  textsHash(in.texts),
	}
	req := provider.EmbeddingRequest{
		Model:      h.cfg.Model,
		Texts:      in.texts,
		Dimensions: h.cfg.Dimensions,
		Operation:  in.operation,
	}
	var res provider.EmbeddingResult
	key := retry.Key{Provider: h.cfg.ProviderName, Model: h.cfg.Model}
	// Run, not RunRoute: embeddings never fall back, only retry (spec §6.1), because another
	// model's vectors do not match the index. The embedding adapter is local (Ollama or the
	// mock), so GATEWAY_INTERNAL_LOCAL_ONLY needs no check here yet; the gateway does not
	// start when GATEWAY_INTERNAL_ALLOWED_PROVIDERS leaves out its provider (main.go).
	//
	// No budget reservation either: only cloud models reserve (LGW-59), so RecordAttempt
	// just prices the row (cost 0 at the local '*' price). A cloud embedder would reserve
	// budget.ScopeFor(operation) (indexing for embed_document) with budget.EstimateTexts(texts)
	// input tokens and no output tokens, through RunRouteGated.
	run, callErr := h.retry.Run(callCtx, key, func(at retry.Attempt) error {
		var err error
		if res, err = h.embedder.Embed(at.Ctx, req); err != nil {
			return err
		}
		// Not retryable: a malformed result ends the loop and counts as a breaker failure.
		return validateEmbeddingResult(res, len(in.texts), h.cfg.Dimensions, h.cfg.ProviderName)
	}, h.report(ctx, a))
	a.n, a.latency = run.Attempt, run.Latency
	if callErr != nil && run.Attempt == 0 {
		// Run has no gate, so attempted only matters for a budget refusal, which never happens
		// here.
		notCalled(w, r, h.logger, callErr, key, errors.Is(callCtx.Err(), context.DeadlineExceeded), false)
		return
	}
	if callErr == nil {
		// Embeddings have input tokens only.
		a.inputTokens, a.usageSource = res.Usage.InputTokens, res.UsageSource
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
	// n is the 1-based attempt number.
	n          int
	latency    time.Duration
	promptHash []byte
	// inputTokens and usageSource are the counts of a successful attempt; a failed one
	// keeps zero and an empty source (stored as unknown).
	inputTokens int
	usageSource string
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

// decodeEmbeddingsRequest checks the field rules. Every error is a 422.
func decodeEmbeddingsRequest(raw map[string]json.RawMessage, maxBatchSize int) (embedInput, *apierror.Error) {
	if f, ok := firstUnknown(raw, knownEmbedFields); ok {
		return embedInput{}, validationFailed(f, "Unknown field: "+f, nil)
	}

	opRaw, ok := raw["operation"]
	if !ok || isNull(opRaw) {
		return embedInput{}, validationFailed("operation", "operation is required", nil)
	}
	var op string
	if err := json.Unmarshal(opRaw, &op); err != nil {
		return embedInput{}, validationFailed("operation", "operation must be a string", nil)
	}
	if op != OperationEmbedQuery && op != OperationEmbedDocument {
		return embedInput{}, validationFailed("operation", "operation must be embed_query or embed_document", nil)
	}

	textsRaw, ok := raw["texts"]
	if !ok || isNull(textsRaw) {
		return embedInput{}, validationFailed("texts", "texts is required", nil)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(textsRaw, &items); err != nil {
		return embedInput{}, validationFailed("texts", "texts must be an array of strings", nil)
	}
	if len(items) == 0 {
		return embedInput{}, validationFailed("texts", "texts must not be empty", nil)
	}
	if len(items) > maxBatchSize {
		return embedInput{}, validationFailed("texts",
			fmt.Sprintf("texts exceeds maximum batch size of %d", maxBatchSize),
			map[string]any{"max_batch_size": maxBatchSize})
	}
	texts := make([]string, len(items))
	for i, item := range items {
		var s string
		if isNull(item) || json.Unmarshal(item, &s) != nil {
			param := fmt.Sprintf("texts[%d]", i)
			return embedInput{}, validationFailed(param, param+" must be a string", nil)
		}
		if s == "" {
			param := fmt.Sprintf("texts[%d]", i)
			return embedInput{}, validationFailed(param, param+" must not be empty", nil)
		}
		texts[i] = s
	}

	return embedInput{operation: op, texts: texts}, nil
}

func (h *EmbeddingsHandler) fail(w http.ResponseWriter, r *http.Request, a embedAttempt, callErr error, deadlineHit bool) {
	pe := asProviderError(callErr, h.cfg.ProviderName)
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
		"request_id", a.requestID, "provider", h.cfg.ProviderName, "attempt", a.n, "error", callErr)
	writeFailure(w, r, m)
	h.record(r.Context(), a, store.OutcomeError, string(m.code))
}

// report records a failed attempt that the runner retries, and logs the retry.
func (h *EmbeddingsHandler) report(ctx context.Context, a embedAttempt) retry.Report {
	return func(n int, latency time.Duration, err error) {
		a.n, a.latency = n, latency
		outcome, code := reportAttempt(ctx, h.logger, n, err,
			retry.Key{Provider: h.cfg.ProviderName, Model: h.cfg.Model}, a.requestID)
		h.record(ctx, a, outcome, code)
	}
}

func (h *EmbeddingsHandler) record(ctx context.Context, a embedAttempt, outcome, errorCode string) {
	ms := min(a.latency.Milliseconds(), math.MaxInt32)
	h.logger.InfoContext(ctx, "embedding attempt",
		"request_id", a.requestID, "operation", a.operation, "provider", h.cfg.ProviderName,
		"model", h.cfg.Model, "attempt", attemptNumber(a.n), "outcome", outcome, "error_code", errorCode,
		"latency_ms", ms)

	result := errorCode
	if outcome == store.OutcomeSuccess {
		result = metrics.ResultSuccess
	}
	if h.observer != nil {
		h.observer.ObserveAttempt(h.cfg.Model, h.cfg.ProviderName, result, a.latency)
	}

	storeAttempt(ctx, h.recorder, h.logger, store.UsageEvent{
		WorkspaceID: a.workspaceID,
		// ApplicationID is NULL for internal calls (gateway.llm_usage_events).
		RequestID:   a.requestID,
		Operation:   a.operation,
		Provider:    h.cfg.ProviderName,
		Model:       h.cfg.Model,
		Attempt:     attemptNumber(a.n),
		LatencyMs:   int32(ms), //nolint:gosec // clamped to MaxInt32 above
		Outcome:     outcome,
		ErrorCode:   errorCode,
		InputTokens: store.ClampTokens(a.inputTokens),
		UsageSource: a.usageSource,
	}, store.AuditEvent{
		WorkspaceID:  a.workspaceID,
		RequestID:    a.requestID,
		Operation:    a.operation,
		ModelAlias:   h.cfg.Model,
		Locality:     catalog.LocalityLocal,
		Provider:     h.cfg.ProviderName,
		Model:        h.cfg.Model,
		Attempt:      attemptNumber(a.n),
		PIIMode:      pii.ModeOff,
		Outcome:      outcome,
		ErrorCode:    errorCode,
		PromptSHA256: a.promptHash,
	})
}

func textsHash(texts []string) []byte {
	b, _ := json.Marshal(texts) //nolint:errchkjson // []string always marshals
	sum := sha256.Sum256(b)
	return sum[:]
}
