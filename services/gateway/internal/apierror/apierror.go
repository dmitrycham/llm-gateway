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
)

// Error codes of gateway.yaml.
const (
	CodeInvalidRequest        = "invalid_request"
	CodeUnsupportedParameter  = "unsupported_parameter"
	CodeUnauthenticated       = "unauthenticated"
	CodeModelNotFound         = "model_not_found"
	CodeRateLimited           = "rate_limited"
	CodeProviderError         = "provider_error"
	CodeProviderUnavailable   = "provider_unavailable"
	CodeDependencyUnavailable = "dependency_unavailable"
	CodeTimeout               = "timeout"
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
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set(ShouldRetryHeader, strconv.FormatBool(e.Retryable))
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(response{Error: e, RequestID: requestid.FromContext(r.Context())})
}
