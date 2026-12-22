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
	idempotencyKeyHeader = "Idempotency-Key"
	// auditTimeout bounds the write of the audit event, the wait for a connection included.
	auditTimeout = 5 * time.Second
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

// AuditStore writes the audit log; *store.Store in production.
type AuditStore interface {
	WriteAudit(ctx context.Context, e store.AuditEvent) error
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
	audit  AuditStore
	cfg    Config
	logger *slog.Logger
}

// New returns the handler. A nil ai means that it is not configured: an upload then answers
// 503 dependency_unavailable. Pass a nil interface, not a nil pointer in one. audit can be nil
// only when auth has no database either: no request passes its checks then.
func New(ai Uploader, audit AuditStore, cfg Config, logger *slog.Logger) *Handler {
	return &Handler{ai: ai, audit: audit, cfg: cfg, logger: logger}
}

// Routes returns the function that registers the document routes behind the checks of auth.
func (h *Handler) Routes(auth *adminauth.Handler) func(chi.Router) {
	return func(r chi.Router) {
		r.With(auth.RequireSession, auth.RequireCSRF, auth.RequireWorkspace(permission.UploadDocuments)).
			Post("/api/v1/workspaces/{workspace_id}/documents", h.upload)
	}
}

// result is the end of one upload: uploaded on success, else apiErr. Both are set when ai-service
// has accepted the file and the audit event could not be written.
type result struct {
	uploaded aiservice.Uploaded
	apiErr   *apierror.Error
	// The rest is only for the log line. size is 0 before the form is read.
	size  int64
	cause error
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

// upload takes one file. Repeating it is safe without an idempotency key: ai-service recognizes the
// same content.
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
	if len(r.Header.Values(idempotencyKeyHeader)) > 0 {
		// Refused, not ignored: the contract promises more for a key than go-api can do yet.
		apierror.Write(w, r, apierror.New(http.StatusBadRequest, apierror.CodeInvalidRequest, false).
			With("header", idempotencyKeyHeader))
		return
	}

	res := h.process(w, r, session.UserID, workspaceID, started.Add(h.cfg.Deadline))
	h.logResult(r.Context(), session.UserID, workspaceID, res, time.Since(started))
	if res.apiErr != nil {
		apierror.Write(w, r, *res.apiErr)
		return
	}
	apierror.WriteJSON(w, http.StatusAccepted, acceptedBody{
		DocumentID:   res.uploaded.DocumentID,
		VersionID:    res.uploaded.VersionID,
		JobID:        res.uploaded.JobID,
		Deduplicated: res.uploaded.Deduplicated,
	})
}

// process reads the form, sends the file to ai-service and writes the audit event.
func (h *Handler) process(w http.ResponseWriter, r *http.Request, userID, workspaceID uuid.UUID, deadline time.Time,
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
	callCtx, cancelCall := context.WithDeadline(detached, deadline)
	defer cancelCall()
	uploaded, err := h.ai.Upload(callCtx, aiservice.UploadRequest{
		RequestID:   requestid.FromContext(detached),
		WorkspaceID: workspaceID,
		DocumentID:  fields.documentID,
		Title:       fields.title,
		File:        file,
		Size:        fields.file.Size,
	})
	if err != nil {
		res := failed(uploadError(err), err)
		res.size = fields.file.Size
		return res
	}

	res := result{uploaded: uploaded, size: fields.file.Size}
	auditCtx, cancelAudit := context.WithTimeout(detached, auditTimeout)
	defer cancelAudit()
	if err := h.audit.WriteAudit(auditCtx, store.AuditEvent{
		WorkspaceID: workspaceID,
		ActorUserID: uuid.NullUUID{UUID: userID, Valid: true},
		Action:      store.ActionDocumentUploaded,
		TargetType:  store.TargetDocument,
		TargetID:    uploaded.DocumentID,
		RequestID:   requestUUID(detached),
	}); err != nil {
		// Never 202 without an audit event. A retry gets the same IDs from ai-service and writes it.
		e := unavailable(dependencyPostgres, true)
		res.apiErr, res.cause = &e, err
	}
	return res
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
