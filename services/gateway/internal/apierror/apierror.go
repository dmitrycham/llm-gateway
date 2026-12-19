// Package apierror writes the gateway error body (gateway.yaml ErrorResponse, ADR-013):
// {error: {message, type, code, param, retryable}, request_id}.
package apierror

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
)

// Error types of gateway.yaml (the OpenAI error class, derived from the status).
const (
	TypeInvalidRequest = "invalid_request_error"
	TypeAuthentication = "authentication_error"
	TypeRateLimit      = "rate_limit_error"
	TypeAPI            = "api_error"
	TypeTimeout        = "timeout_error"
	// TypeInsufficientQuota is the type of a budget refusal (402, gateway.yaml BudgetExceeded).
	TypeInsufficientQuota = "insufficient_quota"
)

// Error codes of gateway.yaml.
const (
	CodeInvalidRequest       = "invalid_request"
	CodeUnsupportedParameter = "unsupported_parameter"
	// CodePIIDetected refuses a request with personal data for a cloud model when the
	// application's pii_mode is block (ADR-016).
	CodePIIDetected           = "pii_detected"
	CodeUnauthenticated       = "unauthenticated"
	CodeModelNotFound         = "model_not_found"
	CodeValidationFailed      = "validation_failed"
	CodeRateLimited           = "rate_limited"
	CodeProviderError         = "provider_error"
	CodeProviderUnavailable   = "provider_unavailable"
	CodeDependencyUnavailable = "dependency_unavailable"
	CodeTimeout               = "timeout"
	// CodeBudgetExceeded refuses a request whose budget period cannot reserve the attempt
	// (spec §6.4); details.scope names the period.
	CodeBudgetExceeded = "budget_exceeded"
	// CodeRequestInProgress refuses a request whose idempotency key another request holds
	// with a live lease (ADR-009).
	CodeRequestInProgress = "request_in_progress"
	// CodeIdempotencyKeyReuse refuses an idempotency key that was used with another request.
	CodeIdempotencyKeyReuse = "idempotency_key_reuse"
	// CodeNotFound is the reply of the generation lookup without a usable record.
	CodeNotFound = "not_found"
)

// ShouldRetryHeader is read by the OpenAI SDKs instead of their status-code retry rules.
const ShouldRetryHeader = "x-should-retry"

// Error is the error object of the body. A nil Param is sent as null, as the contract
// requires the field.
type Error struct {
	Message   string         `json:"message"`
	Type      string         `json:"type"`
	Code      string         `json:"code"`
	Param     *string        `json:"param"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

type response struct {
	Error     Error  `json:"error"`
	RequestID string `json:"request_id"`
}

// Write sends e with status. The request ID comes from the context, so
// requestid.Middleware must run first.
func Write(w http.ResponseWriter, r *http.Request, status int, e Error) {
	reqID := requestid.FromContext(r.Context())
	body, err := json.Marshal(response{Error: e, RequestID: reqID})
	if err != nil {
		// Only Details can fail to encode (a programmer error: a func or NaN in the map).
		// Drop it and keep the rest of the contract's envelope.
		e.Details = nil
		body, _ = json.Marshal(response{Error: e, RequestID: reqID})
	}
	body = append(body, '\n')
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set(ShouldRetryHeader, strconv.FormatBool(e.Retryable))
	// With Content-Length the reply is complete as soon as it is flushed; a chunked one
	// would end only when the handler returns, after the usage insert.
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
