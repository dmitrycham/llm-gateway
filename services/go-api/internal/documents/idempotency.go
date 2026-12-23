package documents

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	idempotencyKeyHeader = "Idempotency-Key"
	// leaseMargin is how much longer than the upload deadline a run holds its key: the deadline
	// starts before the claim, and the outcome is stored after it.
	leaseMargin = 30 * time.Second
	// keyLifetime is how long a key is known after its last run started (spec §7.5).
	keyLifetime = 24 * time.Hour
	// maxRetryAfter bounds Retry-After of a key that another run holds: the lease ends long after
	// most runs do.
	maxRetryAfter = 5
)

// idempotencyKey reads the optional header. ok is false when it is there but is not one UUID.
func idempotencyKey(header http.Header) (key uuid.NullUUID, ok bool) {
	values := header.Values(idempotencyKeyHeader)
	if len(values) == 0 {
		return uuid.NullUUID{}, true
	}
	return parseUUID(values)
}

// keyHash is sha256(workspace_id || key). Both parts are UUIDs in lowercase, so they have a fixed
// length and need no separator, and the letter case of a key does not matter.
func keyHash(workspaceID, key uuid.UUID) []byte {
	sum := sha256.Sum256([]byte(workspaceID.String() + key.String()))
	return sum[:]
}

// requestHash is the SHA-256 of the canonical JSON of an upload (uploadDocument in public.yaml):
// compact, without HTML escaping, the fields in this order. It leaves the file at its start.
func requestHash(up upload) ([]byte, error) {
	content := sha256.New()
	if _, err := io.Copy(content, up.file); err != nil {
		return nil, withoutPath(err)
	}
	if _, err := up.file.Seek(0, io.SeekStart); err != nil {
		return nil, withoutPath(err)
	}
	var canonical bytes.Buffer
	enc := json.NewEncoder(&canonical)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(struct {
		FileSHA256 string        `json:"file_sha256"`
		Title      string        `json:"title"`
		DocumentID uuid.NullUUID `json:"document_id"`
	}{hex.EncodeToString(content.Sum(nil)), up.fields.title, up.fields.documentID}); err != nil {
		return nil, fmt.Errorf("canonical request: %w", err)
	}
	// The encoder ends with a newline, which is not part of the canonical form.
	sum := sha256.Sum256(bytes.TrimSuffix(canonical.Bytes(), []byte("\n")))
	return sum[:], nil
}

// storedError is the stored answer of a final error. The details hold only fixed words and numbers.
type storedError struct {
	Code    string         `json:"code"`
	Details map[string]any `json:"details,omitempty"`
}

// uploadWithKey runs the upload unless the key has an answer already, belongs to another request or
// is in use. ctx is not the one of the client: the file is complete.
func (h *Handler) uploadWithKey(ctx context.Context, up upload, key uuid.UUID) result {
	res := h.claimAndRun(ctx, up, key)
	res.size = up.fields.file.Size
	return res
}

func (h *Handler) claimAndRun(ctx context.Context, up upload, key uuid.UUID) result {
	hash, err := requestHash(up)
	if err != nil {
		return failed(internalError(), err)
	}
	claimCtx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	claim, err := h.store.ClaimKey(claimCtx, store.NewClaim{
		WorkspaceID: up.workspaceID,
		KeyHash:     keyHash(up.workspaceID, key),
		RequestHash: hash,
		LockFor:     h.cfg.Deadline + leaseMargin,
		Lifetime:    keyLifetime,
	})
	if err != nil {
		return failed(unavailable(dependencyPostgres, true), err)
	}
	switch claim.State {
	case store.ClaimRun:
		res := h.run(ctx, up, claim.Run)
		h.deleteExpiredKeys(ctx)
		return res
	case store.ClaimStored:
		return replay(claim.Response)
	case store.ClaimInProgress:
		wait := min(max(int(math.Ceil(claim.LockLeft.Seconds())), 1), maxRetryAfter)
		return failed(inProgress(wait), nil)
	case store.ClaimReused:
		return failed(apierror.New(http.StatusUnprocessableEntity, apierror.CodeIdempotencyKeyReuse, false), nil)
	}
	return failed(internalError(), errors.New("unknown claim state"))
}

// run sends the file to ai-service and stores the outcome for the retries of the key. Running an
// upload twice is safe: ai-service recognizes the same content.
func (h *Handler) run(ctx context.Context, up upload, run store.KeyRun) result {
	res := h.send(ctx, up)
	if res.apiErr != nil {
		h.failKey(ctx, run, *res.apiErr)
		return res
	}
	err := h.completeKey(ctx, up, run, res)
	switch {
	case errors.Is(err, store.ErrLeaseLost):
		// The run that took the key over writes the audit event, and a retry gets its answer.
		e := inProgress(1)
		res.apiErr, res.cause = &e, err
	case err != nil:
		// Never 202 without an audit event. The key is given back, so a retry does not have to wait
		// for the end of the lease.
		e := unavailable(dependencyPostgres, true)
		res.apiErr, res.cause = &e, err
		h.failKey(ctx, run, e)
	}
	return res
}

// completeKey stores the 202 and the audit event together.
func (h *Handler) completeKey(ctx context.Context, up upload, run store.KeyRun, res result) error {
	body, err := json.Marshal(newAcceptedBody(res.uploaded))
	if err != nil {
		return fmt.Errorf("encode the answer: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return h.store.CompleteKey(ctx, run, //nolint:wrapcheck // the store has wrapped it
		store.StoredResponse{Status: http.StatusAccepted, Body: body}, auditEvent(ctx, up, res.uploaded.DocumentID))
}

// failKey stores the failure of a run: a final error is the answer of every retry, and after a
// retryable one the same key runs again.
func (h *Handler) failKey(ctx context.Context, run store.KeyRun, e apierror.Error) {
	err := func() error {
		var final *store.StoredResponse
		if !e.Retryable {
			body, err := json.Marshal(storedError{Code: e.Code, Details: e.Details})
			if err != nil {
				return fmt.Errorf("encode the error: %w", err)
			}
			final = &store.StoredResponse{Status: e.Status, Body: body}
		}
		ctx, cancel := context.WithTimeout(ctx, storeTimeout)
		defer cancel()
		return h.store.FailKey(ctx, run, final) //nolint:wrapcheck // the store has wrapped it
	}()
	if err != nil {
		// The lease ends the run instead. The client still gets the first error.
		h.logger.ErrorContext(ctx, "could not store the failure of an upload",
			"workspace_id", run.WorkspaceID.String(), "error", err)
	}
}

// deleteExpiredKeys makes room for the row that the run added. The answer does not depend on it.
func (h *Handler) deleteExpiredKeys(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	if err := h.store.DeleteExpiredKeys(ctx); err != nil {
		h.logger.WarnContext(ctx, "could not delete expired idempotency keys", "error", err)
	}
}

// replay is the stored answer of an earlier run. The errors do not quote what was stored.
func replay(stored store.StoredResponse) result {
	if stored.Status == http.StatusAccepted {
		var body acceptedBody
		if err := json.Unmarshal(stored.Body, &body); err != nil {
			return failed(internalError(), errors.New("the stored answer is not readable"))
		}
		return result{uploaded: body.uploaded(), replayed: true}
	}
	var body storedError
	if err := json.Unmarshal(stored.Body, &body); err != nil {
		return failed(internalError(), errors.New("the stored error is not readable"))
	}
	e := apierror.New(stored.Status, body.Code, false)
	e.Details = body.Details
	return result{apiErr: &e, replayed: true}
}

func inProgress(retryAfter int) apierror.Error {
	return apierror.New(http.StatusConflict, apierror.CodeRequestInProgress, true).WithRetryAfter(retryAfter)
}
