// Package documents serves the document upload of the admin API (public.yaml, tag documents). It
// checks the form, passes the file on to ai-service and records the upload in the audit log
// (spec §4.5, FR-02).
//
// Nothing here logs a title, a file name or the content of a file, and no error holds one.
package documents

import (
	"context"
	"errors"
	"log/slog"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/jsonbody"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/permission"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	// storeTimeout bounds each call of the store, the wait for a connection included.
	storeTimeout = 5 * time.Second
	// outcomeAccepted is in the log line of an upload; an error is logged with its code instead.
	outcomeAccepted = "accepted"
)

// Values of details.dependency.
const (
	dependencyPostgres  = "postgres"
	dependencyAIService = "ai-service"
)

// Uploader stores a file and queues its indexing; *aiservice.Client in production.
type Uploader interface {
	Upload(ctx context.Context, u aiservice.UploadRequest) (aiservice.Uploaded, error)
}

// Store writes the audit log and keeps the idempotency keys; *store.Store in production.
type Store interface {
	WriteAudit(ctx context.Context, e store.AuditEvent) error
	ClaimKey(ctx context.Context, c store.NewClaim) (store.Claim, error)
	CompleteKey(ctx context.Context, run store.KeyRun, response store.StoredResponse, e store.AuditEvent) error
	FailKey(ctx context.Context, run store.KeyRun, final *store.StoredResponse) error
	DeleteExpiredKeys(ctx context.Context) error
}

// Config holds the limits of an upload.
type Config struct {
	// MaxBytes is the size of the largest file.
	MaxBytes int64
	// Deadline is the handler deadline of an upload, reading the file included.
	Deadline time.Duration
}

// Handler serves the document routes.
type Handler struct {
	ai     Uploader
	store  Store
	cfg    Config
	logger *slog.Logger
}

// New returns the handler. A nil ai means that it is not configured: an upload then answers
// 503 dependency_unavailable. Pass a nil interface, not a nil pointer in one. db can be nil
// only when auth has no database either: no request passes its checks then.
func New(ai Uploader, db Store, cfg Config, logger *slog.Logger) *Handler {
	return &Handler{ai: ai, store: db, cfg: cfg, logger: logger}
}

// Routes returns the function that registers the document routes behind the checks of auth.
func (h *Handler) Routes(auth *adminauth.Handler) func(chi.Router) {
	return func(r chi.Router) {
		r.With(auth.RequireSession, auth.RequireCSRF, auth.RequireWorkspace(permission.UploadDocuments)).
			Post("/api/v1/workspaces/{workspace_id}/documents", h.upload)
	}
}

// result is the end of one upload: uploaded on success, else apiErr. Both are set when ai-service
// has accepted the file and the outcome could not be stored.
type result struct {
	uploaded aiservice.Uploaded
	apiErr   *apierror.Error
	// The rest is only for the log line. size is 0 before the form is read, and replayed means that
	// the answer is the stored one of an earlier request with the same key.
	size     int64
	replayed bool
	cause    error
}

func failed(e apierror.Error, cause error) result {
	return result{apiErr: &e, cause: cause}
}

// acceptedBody is IngestionAccepted of public.yaml.
type acceptedBody struct {
	DocumentID   uuid.UUID `json:"document_id"`
	VersionID    uuid.UUID `json:"version_id"`
	JobID        uuid.UUID `json:"job_id"`
	Deduplicated bool      `json:"deduplicated"`
}

func newAcceptedBody(u aiservice.Uploaded) acceptedBody {
	return acceptedBody{
		DocumentID:   u.DocumentID,
		VersionID:    u.VersionID,
		JobID:        u.JobID,
		Deduplicated: u.Deduplicated,
	}
}

// uploaded is the reverse of newAcceptedBody.
func (b acceptedBody) uploaded() aiservice.Uploaded {
	return aiservice.Uploaded{
		DocumentID:   b.DocumentID,
		VersionID:    b.VersionID,
		JobID:        b.JobID,
		Deduplicated: b.Deduplicated,
	}
}

// upload is a checked form with its opened file.
type upload struct {
	userID, workspaceID uuid.UUID
	fields              formFields
	file                multipart.File
	// deadline is the one of the handler, counted from the start of the request.
	deadline time.Time
}

// upload takes one file. Repeating it is safe without an idempotency key too: ai-service recognizes
// the same content.
func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	session, hasSession := adminauth.SessionFromContext(r.Context())
	workspaceID, hasWorkspace := adminauth.WorkspaceFromContext(r.Context())
	if !hasSession || !hasWorkspace {
		// Not reachable behind the middleware.
		apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeUnauthenticated))
		return
	}
	if h.ai == nil {
		// Retrying cannot help: somebody has to set the token.
		apierror.Write(w, r, unavailable(dependencyAIService, false))
		return
	}
	key, ok := idempotencyKey(r.Header)
	if !ok {
		apierror.Write(w, r, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, false).
			With("header", idempotencyKeyHeader))
		return
	}

	res := h.process(w, r, session.UserID, workspaceID, key, started.Add(h.cfg.Deadline))
	h.logResult(r.Context(), session.UserID, workspaceID, res, time.Since(started))
	if res.apiErr != nil {
		apierror.Write(w, r, *res.apiErr)
		return
	}
	apierror.WriteJSON(w, http.StatusAccepted, newAcceptedBody(res.uploaded))
}

// process reads the form, sends the file to ai-service and writes the audit event. A key that is
// not valid means an upload without one.
func (h *Handler) process(w http.ResponseWriter, r *http.Request, userID, workspaceID uuid.UUID, key uuid.NullUUID,
	deadline time.Time,
) result {
	// The server's own limit for reading a request is too short for a large file on a slow line.
	// Test recorders do not support it.
	if err := http.NewResponseController(w).SetReadDeadline(deadline); err != nil &&
		!errors.Is(err, http.ErrNotSupported) {
		h.logger.WarnContext(r.Context(), "could not extend the read deadline", "error", err)
	}
	form, apiErr, cause := readForm(w, r, h.cfg.MaxBytes)
	if apiErr != nil {
		return failed(*apiErr, cause)
	}
	defer func() {
		if err := form.RemoveAll(); err != nil {
			h.logger.WarnContext(r.Context(), "could not remove a temporary file", "error", withoutPath(err))
		}
	}()
	fields, apiErr := checkForm(form, h.cfg.MaxBytes)
	if apiErr != nil {
		return failed(*apiErr, nil)
	}
	file, err := fields.file.Open()
	if err != nil {
		return failed(internalError(), withoutPath(err))
	}
	defer func() { _ = file.Close() }()

	// The file is complete, so a client that leaves now does not stop the upload: ai-service may
	// have stored it already, and then it needs its audit event.
	detached := context.WithoutCancel(r.Context())
	up := upload{userID: userID, workspaceID: workspaceID, fields: fields, file: file, deadline: deadline}
	if key.Valid {
		return h.uploadWithKey(detached, up, key.UUID)
	}
	res := h.send(detached, up)
	if res.apiErr != nil {
		return res
	}
	auditCtx, cancel := context.WithTimeout(detached, storeTimeout)
	defer cancel()
	if err := h.store.WriteAudit(auditCtx, auditEvent(detached, up, res.uploaded.DocumentID)); err != nil {
		// Never 202 without an audit event. A retry gets the same IDs from ai-service and writes it.
		e := unavailable(dependencyPostgres, true)
		res.apiErr, res.cause = &e, err
	}
	return res
}

// send makes the one call of ai-service.
func (h *Handler) send(ctx context.Context, up upload) result {
	callCtx, cancel := context.WithDeadline(ctx, up.deadline)
	defer cancel()
	uploaded, err := h.ai.Upload(callCtx, aiservice.UploadRequest{
		RequestID:   requestid.FromContext(ctx),
		WorkspaceID: up.workspaceID,
		DocumentID:  up.fields.documentID,
		Title:       up.fields.title,
		File:        up.file,
		Size:        up.fields.file.Size,
	})
	if err != nil {
		res := failed(uploadError(err), err)
		res.size = up.fields.file.Size
		return res
	}
	return result{uploaded: uploaded, size: up.fields.file.Size}
}

// auditEvent is the audit event of an accepted upload.
func auditEvent(ctx context.Context, up upload, documentID uuid.UUID) store.AuditEvent {
	return store.AuditEvent{
		WorkspaceID: up.workspaceID,
		ActorUserID: uuid.NullUUID{UUID: up.userID, Valid: true},
		Action:      store.ActionDocumentUploaded,
		TargetType:  store.TargetDocument,
		TargetID:    documentID,
		RequestID:   requestUUID(ctx),
	}
}

// requestUUID is the request ID for the audit log. requestid makes only UUIDs.
func requestUUID(ctx context.Context) uuid.NullUUID {
	id, err := uuid.Parse(requestid.FromContext(ctx))
	return uuid.NullUUID{UUID: id, Valid: err == nil}
}

// logResult writes the one log line of an upload. The handler of the logger adds request_id.
func (h *Handler) logResult(ctx context.Context, userID, workspaceID uuid.UUID, res result, latency time.Duration) {
	accepted := res.uploaded.DocumentID != uuid.Nil
	outcome, level := outcomeAccepted, slog.LevelInfo
	if res.apiErr != nil {
		outcome = res.apiErr.Code
		switch {
		case res.replayed:
			// Nothing failed now: the first answer had the level of its error.
		case errors.Is(res.cause, store.ErrLeaseLost):
			// The run that took the key over writes the audit event.
			level = slog.LevelWarn
		case res.apiErr.Status == http.StatusInternalServerError, accepted:
			// accepted: the file is stored, but its audit event is missing.
			level = slog.LevelError
		case res.apiErr.Status > http.StatusInternalServerError:
			level = slog.LevelWarn
		}
	}
	attrs := []slog.Attr{
		slog.String("outcome", outcome),
		slog.String("user_id", userID.String()),
		slog.String("workspace_id", workspaceID.String()),
		slog.Int64("size_bytes", res.size),
		slog.Int64("latency_ms", latency.Milliseconds()),
	}
	if res.replayed {
		attrs = append(attrs, slog.Bool("replayed", true))
	}
	if accepted {
		attrs = append(attrs,
			slog.String("document_id", res.uploaded.DocumentID.String()),
			slog.String("version_id", res.uploaded.VersionID.String()),
			slog.String("job_id", res.uploaded.JobID.String()),
			slog.Bool("deduplicated", res.uploaded.Deduplicated))
	}
	if res.cause != nil {
		attrs = append(attrs, slog.Any("error", res.cause))
	}
	h.logger.LogAttrs(ctx, level, "document upload", attrs...)
}

// uploadError maps a failed call of ai-service to the public answer. The texts of ai-service are
// never passed on.
func uploadError(err error) apierror.Error {
	var aiErr *aiservice.Error
	switch {
	case errors.Is(err, aiservice.ErrDeadline), errors.Is(err, aiservice.ErrCanceled),
		errors.Is(err, aiservice.ErrUnavailable):
		return unavailable(dependencyAIService, true)
	case !errors.As(err, &aiErr):
		return internalError()
	case aiErr.Status == http.StatusServiceUnavailable, aiErr.Status == http.StatusGatewayTimeout:
		// public.yaml has no 504 for an upload.
		return unavailable(dependencyAIService, true)
	}

	type answer struct {
		status int
		code   string
	}
	switch (answer{aiErr.Status, aiErr.Code}) {
	case answer{http.StatusNotFound, apierror.CodeNotFound}:
		// The document_id of the form.
		return apierror.New(http.StatusNotFound, apierror.CodeNotFound, false)
	case answer{http.StatusRequestEntityTooLarge, apierror.CodeFileTooLarge}:
		// Without max_bytes: the limit of ai-service is lower than ours.
		return apierror.New(http.StatusRequestEntityTooLarge, apierror.CodeFileTooLarge, false).
			With("limit", limitFile)
	case answer{http.StatusUnprocessableEntity, apierror.CodeUnsupportedFileType}:
		return apierror.New(http.StatusUnprocessableEntity, apierror.CodeUnsupportedFileType, false)
	case answer{http.StatusUnprocessableEntity, apierror.CodeValidationFailed}:
		// checkForm leaves only a file without text.
		return *jsonbody.ValidationFailed(fileField, "must be a text file that is not empty")
	case answer{http.StatusTooManyRequests, apierror.CodeTooManyJobs}:
		e := apierror.New(http.StatusTooManyRequests, apierror.CodeTooManyJobs, true)
		e.RetryAfter = aiErr.RetryAfter
		return e
	}
	// A wrong token, or a request that ai-service refuses: a bug or a setting, not the client.
	return internalError()
}

func unavailable(dependency string, retryable bool) apierror.Error {
	return apierror.New(http.StatusServiceUnavailable, apierror.CodeDependencyUnavailable, retryable).
		With("dependency", dependency)
}

func internalError() apierror.Error {
	return apierror.New(http.StatusInternalServerError, apierror.CodeInternalError, false)
}
