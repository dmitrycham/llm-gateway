// Package apierror writes the unified error body of public.yaml (spec §7.4):
// {"error": {"code", "message", "retryable", "details"?}, "request_id"}.
package apierror

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/requestid"
)

// Error codes of public.yaml that go-api sends.
const (
	CodeInvalidRequest        = "invalid_request"
	CodeUnauthenticated       = "unauthenticated"
	CodeSessionExpired        = "session_expired"
	CodeCSRFFailed            = "csrf_failed"
	CodeOriginNotAllowed      = "origin_not_allowed"
	CodeForbidden             = "forbidden"
	CodeNotFound              = "not_found"
	CodeRequestInProgress     = "request_in_progress"
	CodeMessageTooLong        = "message_too_long"
	CodeFileTooLarge          = "file_too_large"
	CodeValidationFailed      = "validation_failed"
	CodeUnsupportedFileType   = "unsupported_file_type"
	CodeIdempotencyKeyReuse   = "idempotency_key_reuse"
	CodeRateLimited           = "rate_limited"
	CodeTooManyJobs           = "too_many_jobs"
	CodeBudgetExceeded        = "budget_exceeded"
	CodeInternalError         = "internal_error"
	CodeProviderError         = "provider_error"
	CodeProviderUnavailable   = "provider_unavailable"
	CodeDependencyUnavailable = "dependency_unavailable"
	CodeTimeout               = "timeout"
)

// messages are the fixed texts: never user text, and never the text of another service.
var messages = map[string]string{
	CodeInvalidRequest:        "The request is malformed",
	CodeUnauthenticated:       "Session token is missing or invalid",
	CodeSessionExpired:        "The session has expired",
	CodeCSRFFailed:            "CSRF token is missing or invalid",
	CodeOriginNotAllowed:      "Requests from this origin are not allowed",
	CodeForbidden:             "Your role does not allow this operation",
	CodeNotFound:              "Resource not found",
	CodeRequestInProgress:     "A request with this idempotency key is still being processed",
	CodeMessageTooLong:        "The message exceeds the maximum length",
	CodeFileTooLarge:          "The file exceeds the maximum size",
	CodeValidationFailed:      "Request body failed validation",
	CodeUnsupportedFileType:   "This file type is not supported",
	CodeIdempotencyKeyReuse:   "This idempotency key was already used with a different request",
	CodeRateLimited:           "Too many requests, retry later",
	CodeTooManyJobs:           "The workspace has too many active indexing jobs",
	CodeBudgetExceeded:        "The question limit or the budget is exhausted",
	CodeInternalError:         "Internal server error",
	CodeProviderError:         "The model provider returned an error",
	CodeProviderUnavailable:   "The answer service is temporarily unavailable",
	CodeDependencyUnavailable: "A required dependency is unavailable",
	CodeTimeout:               "The answer was not ready in time",
}

// Error is the error object of the body, with the status and Retry-After of its response.
type Error struct {
	Status int `json:"-"`
	// RetryAfter is the Retry-After header in seconds; nil sends none.
	RetryAfter *int           `json:"-"`
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	Retryable  bool           `json:"retryable"`
	Details    map[string]any `json:"details,omitempty"`
	// noChallenge leaves WWW-Authenticate out of a 401.
	noChallenge bool
}

// New returns the error of the code with its fixed message.
func New(status int, code string, retryable bool) Error {
	message, ok := messages[code]
	if !ok {
		message = messages[CodeInternalError]
	}
	return Error{Status: status, Code: code, Message: message, Retryable: retryable}
}

// AdminUnauthenticated is the 401 of the admin API; code is CodeUnauthenticated or
// CodeSessionExpired. It sends no challenge: a cookie session has no HTTP authentication scheme
// (AdminUnauthenticated of public.yaml).
func AdminUnauthenticated(code string) Error {
	e := New(http.StatusUnauthorized, code, false)
	if code == CodeUnauthenticated {
		// The fixed text of the code names the session token of the widget.
		e.Message = "Authentication required"
	}
	e.noChallenge = true
	return e
}

// With returns a copy of e with one more detail.
func (e Error) With(key string, value any) Error {
	details := make(map[string]any, len(e.Details)+1)
	for k, v := range e.Details {
		details[k] = v
	}
	details[key] = value
	e.Details = details
	return e
}

// WithRetryAfter returns a copy of e that sends Retry-After.
func (e Error) WithRetryAfter(seconds int) Error {
	e.RetryAfter = &seconds
	return e
}

type response struct {
	Error     Error  `json:"error"`
	RequestID string `json:"request_id"`
}

// Write sends e. The request ID comes from the context, so requestid.Middleware must run
// first.
func Write(w http.ResponseWriter, r *http.Request, e Error) {
	h := w.Header()
	if e.Status == http.StatusUnauthorized && !e.noChallenge {
		// RFC 9110 15.5.2: a 401 must carry a challenge.
		h.Set("WWW-Authenticate", "Bearer")
	}
	if e.RetryAfter != nil {
		h.Set("Retry-After", strconv.Itoa(*e.RetryAfter))
	}
	WriteJSON(w, e.Status, response{Error: e, RequestID: requestid.FromContext(r.Context())})
}

// WriteJSON sends body as a private response: no cache may store it.
func WriteJSON(w http.ResponseWriter, status int, body any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	// An error here means that the client is gone; the types of the bodies always encode.
	_ = json.NewEncoder(w).Encode(body)
}
