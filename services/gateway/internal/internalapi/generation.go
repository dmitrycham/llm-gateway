package internalapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// Idempotency headers (ADR-009): optional on generate, required on the lookup.
const (
	IdempotencyKeyHashHeader     = "X-Idempotency-Key-Hash"
	IdempotencyRequestHashHeader = "X-Idempotency-Request-Hash"
)

const (
	// sha256HexLen is the length of a SHA-256 in hex (gateway.yaml Sha256Hex).
	sha256HexLen = 64
	// generationTimeout bounds each claim, lookup and finish of a generation record. For a
	// keyed request the finish takes the place of the usage write (usageWriteTimeout).
	generationTimeout = 2 * time.Second
	// leaseGrace is the part of a lease beyond the request deadline (spec §10): time for the
	// finish, so a live holder never loses its lease.
	leaseGrace = 30 * time.Second
	// Retry-After of a 409 is the time left of the lease between these bounds: a running call
	// usually ends long before its lease does.
	minLeaseRetryAfter = time.Second
	maxLeaseRetryAfter = 5 * time.Second
)

// GenerationStore keeps the generation records of keyed requests (*store.Store, ADR-009).
type GenerationStore interface {
	ClaimGeneration(ctx context.Context, key store.GenerationKey, lease time.Duration,
	) (*store.GenerationLease, *store.Generation, error)
	LookupGeneration(ctx context.Context, key store.GenerationKey) (store.Generation, error)
	FinishGeneration(ctx context.Context, l store.GenerationLease, o store.GenerationOutcome,
		attempt *store.AttemptRecord) (committed bool, err error)
}

// generationResult is the part of a chat reply that a replay repeats, and the stored result
// of a generation record. request_id, latency_ms and replayed belong to each request, so
// they are never stored.
type generationResult struct {
	Content      string            `json:"content"`
	FinishReason string            `json:"finish_reason"`
	Provider     string            `json:"provider"`
	Model        string            `json:"model"`
	Usage        chatUsageResponse `json:"usage"`
	UsageSource  string            `json:"usage_source"`
}

// idempotencyHashes are the decoded hash headers of a request.
type idempotencyHashes struct {
	key, request []byte
}

// generationKey is the record key of the hashes in a workspace.
func (i idempotencyHashes) generationKey(workspaceID uuid.UUID) store.GenerationKey {
	return store.GenerationKey{WorkspaceID: workspaceID, IdemHash: i.key, RequestHash: i.request}
}

// checkIdempotencyHeaders applies the rules of the optional pair that do not depend on the
// body, and returns the decoded hashes, nil when neither header was sent. It reads Values,
// not Get, so an empty or repeated header does not pass as absent. Errors never repeat a
// value.
func checkIdempotencyHeaders(header http.Header) (*idempotencyHashes, *apierror.Error) {
	key, request := header.Values(IdempotencyKeyHashHeader), header.Values(IdempotencyRequestHashHeader)
	if len(key) == 0 && len(request) == 0 {
		return nil, nil
	}
	const pairMsg = IdempotencyKeyHashHeader + " and " + IdempotencyRequestHashHeader + " must be sent together"
	if len(request) == 0 {
		return nil, invalid(IdempotencyRequestHashHeader, pairMsg)
	}
	if len(key) == 0 {
		return nil, invalid(IdempotencyKeyHashHeader, pairMsg)
	}
	return requireIdempotencyHeaders(header)
}

// requireIdempotencyHeaders checks and decodes both hash headers, the key first.
func requireIdempotencyHeaders(header http.Header) (*idempotencyHashes, *apierror.Error) {
	var (
		h idempotencyHashes
		e *apierror.Error
	)
	if h.key, e = hashHeader(header, IdempotencyKeyHashHeader); e != nil {
		return nil, e
	}
	if h.request, e = hashHeader(header, IdempotencyRequestHashHeader); e != nil {
		return nil, e
	}
	return &h, nil
}

func hashHeader(header http.Header, name string) ([]byte, *apierror.Error) {
	values := header.Values(name)
	if len(values) == 0 {
		return nil, invalid(name, "Header "+name+" is required")
	}
	if len(values) > 1 {
		return nil, invalid(name, "Header "+name+" must be sent once")
	}
	// hex accepts upper case, the contract does not.
	sum, err := hex.DecodeString(values[0])
	if err != nil || len(values[0]) != sha256HexLen || strings.ToLower(values[0]) != values[0] {
		return nil, invalid(name, "Header "+name+" must be a SHA-256 as 64 lowercase hex characters")
	}
	return sum, nil
}

// generationCaller is the request that a generation record answers.
type generationCaller struct {
	workspaceID uuid.UUID
	// arrived is the start of latency_ms, deadline the end of the request's time budget.
	arrived, deadline time.Time
	logger            *slog.Logger
}

// replay answers with an existing record, on generate and on the lookup: a completed one as
// the stored result, a final failure as its 502, and one still processing as a 409. A
// client that left gets no reply.
func (c generationCaller) replay(w http.ResponseWriter, r *http.Request, g store.Generation) {
	ctx := r.Context()
	reqID := requestid.FromContext(ctx)
	if ctx.Err() != nil {
		c.logGone(r)
		return
	}
	switch g.State {
	case store.GenerationProcessing:
		writeInProgress(w, r, g.LeaseLeft)
	case store.GenerationFailed:
		// provider_error is the only final failure (failureOutcome).
		writeFailure(w, r, mapError(&provider.Error{Class: provider.ClassProviderError}, false))
	default:
		var result generationResult
		if err := json.Unmarshal(g.Result, &result); err != nil {
			// The gateway wrote it, so this is a bug. err may quote the content: not logged.
			c.logger.ErrorContext(ctx, "stored generation is not readable", "request_id", reqID)
			writeStoreUnavailable(w, r)
			return
		}
		c.logger.InfoContext(ctx, "generation replayed", "request_id", reqID, "workspace_id", c.workspaceID.String())
		limitWrite(w)
		writeJSON(w, http.StatusOK, chatResponse{
			generationResult: result,
			LatencyMs:        time.Since(c.arrived).Milliseconds(),
			Replayed:         true,
			ClientMetadata:   g.ClientMetadata,
			RequestID:        reqID,
		})
		flush(w)
	}
}

// storeFailed answers a claim or a lookup that failed with err: 422 for a reused key, 504
// when the request's time ran out meanwhile, otherwise 503. Nothing was sent to a provider
// for it, so the last two are retryable. A client that left gets no reply. msg is the log
// message of the 503.
func (c generationCaller) storeFailed(w http.ResponseWriter, r *http.Request, msg string, err error) {
	ctx := r.Context()
	switch {
	case ctx.Err() != nil:
		c.logGone(r)
	case errors.Is(err, store.ErrIdempotencyKeyReuse):
		apierror.Write(w, r, http.StatusUnprocessableEntity, apierror.Error{
			Message: "This idempotency key was already used with a different request",
			Type:    apierror.TypeInvalidRequest, Code: apierror.CodeIdempotencyKeyReuse,
			Param: paramPtr(IdempotencyRequestHashHeader),
		})
	case !time.Now().Before(c.deadline):
		writeExpired(w, r)
	default:
		c.logger.ErrorContext(ctx, msg, "request_id", requestid.FromContext(ctx), "error", err)
		writeStoreUnavailable(w, r)
	}
}

func (c generationCaller) logGone(r *http.Request) {
	c.logger.DebugContext(r.Context(), "client gone before the stored generation reply",
		"request_id", requestid.FromContext(r.Context()))
}

// writeInProgress answers a request whose key another request holds for leaseLeft more.
func writeInProgress(w http.ResponseWriter, r *http.Request, leaseLeft time.Duration) {
	writeFailure(w, r, mapped{
		status:     http.StatusConflict,
		retryAfter: min(max(leaseLeft, minLeaseRetryAfter), maxLeaseRetryAfter),
		body: apierror.Error{
			Message: "A request with this idempotency key is still being processed",
			Type:    apierror.TypeInvalidRequest, Code: apierror.CodeRequestInProgress, Retryable: true,
		},
	})
}

// writeStoreUnavailable answers a request whose generation record could not be read or
// claimed. It made no provider call for it, so it is retryable.
func writeStoreUnavailable(w http.ResponseWriter, r *http.Request) {
	writeFailure(w, r, postgresUnavailable(true))
}

// successOutcome is what a keyed request stores when it succeeds. metadata is canonical
// JSON, nil when the caller sent none.
func successOutcome(result generationResult, metadata json.RawMessage) store.GenerationOutcome {
	// Only strings and integers, so Marshal cannot fail.
	stored, _ := json.Marshal(result)
	return store.GenerationOutcome{Result: stored, ClientMetadata: metadata}
}

// failureOutcome is what a keyed request stores when it fails with reply m. Only
// provider_error is final (gateway.yaml): any other failure may pass, so a retry runs again.
func failureOutcome(m mapped) store.GenerationOutcome {
	return store.GenerationOutcome{ErrorCode: m.body.Code, Retryable: m.body.Code != apierror.CodeProviderError}
}

// LookupHandler serves GET /internal/v1/generations/lookup: the stored outcome of a key,
// before the caller's first paid step. It has no budgeter, router or recorder, so it
// answers with an exhausted budget and with a provider down.
type LookupHandler struct {
	generations GenerationStore
	maxDeadline time.Duration
	logger      *slog.Logger
}

// NewLookup returns the handler for GET /internal/v1/generations/lookup.
func NewLookup(generations GenerationStore, maxDeadline time.Duration, logger *slog.Logger) *LookupHandler {
	return &LookupHandler{generations: generations, maxDeadline: maxDeadline, logger: logger}
}

func (h *LookupHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	arrived := arrivalFromContext(ctx, r)
	hdr, e := checkHeaders(r, arrived, h.maxDeadline)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	hashes, e := requireIdempotencyHeaders(r.Header)
	if e != nil {
		apierror.Write(w, r, http.StatusBadRequest, *e)
		return
	}
	if hdr.zeroBudget {
		writeExpired(w, r)
		return
	}

	caller := generationCaller{
		workspaceID: hdr.workspaceID, arrived: arrived.at, deadline: arrived.at.Add(hdr.budget), logger: h.logger,
	}
	deadlineCtx, cancel := context.WithDeadline(ctx, caller.deadline)
	defer cancel()
	if deadlineCtx.Err() != nil {
		beforeCall(w, r, h.logger, "client gone before the generation lookup")
		return
	}
	lookupCtx, cancelLookup := context.WithTimeout(deadlineCtx, generationTimeout)
	defer cancelLookup()
	g, err := h.generations.LookupGeneration(lookupCtx, hashes.generationKey(hdr.workspaceID))
	switch {
	case err == nil:
		caller.replay(w, r, g)
	case errors.Is(err, store.ErrGenerationNotFound) && ctx.Err() == nil:
		apierror.Write(w, r, http.StatusNotFound, apierror.Error{
			Message: "No stored generation for this key", Type: apierror.TypeInvalidRequest, Code: apierror.CodeNotFound,
		})
	default:
		caller.storeFailed(w, r, "generation lookup failed", err)
	}
}
