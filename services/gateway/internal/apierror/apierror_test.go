package apierror_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
)

const reqID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"

func TestWrite(t *testing.T) {
	param := "model"
	cases := map[string]struct {
		status      int
		err         apierror.Error
		wantRetry   string
		wantParam   any
		wantDetails bool
	}{
		"not retryable, null param": {
			status: http.StatusUnauthorized,
			err: apierror.Error{
				Message: "API key is missing or invalid",
				Type:    apierror.TypeAuthentication,
				Code:    apierror.CodeUnauthenticated,
			},
			wantRetry: "false",
			wantParam: nil,
		},
		"retryable": {
			status: http.StatusServiceUnavailable,
			err: apierror.Error{
				Message:   "Authentication is temporarily unavailable",
				Type:      apierror.TypeAPI,
				Code:      apierror.CodeDependencyUnavailable,
				Retryable: true,
			},
			wantRetry: "true",
			wantParam: nil,
		},
		"param and details": {
			status: http.StatusBadRequest,
			err: apierror.Error{
				Message: "bad model",
				Type:    "invalid_request_error",
				Code:    "model_not_found",
				Param:   &param,
				Details: map[string]any{"alias": "x"},
			},
			wantRetry:   "false",
			wantParam:   "model",
			wantDetails: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(
				requestid.NewContext(t.Context(), reqID), http.MethodPost, "/v1/chat/completions", http.NoBody)
			rec := httptest.NewRecorder()
			apierror.Write(rec, req, tc.status, tc.err)

			if rec.Code != tc.status {
				t.Errorf("status = %d, want %d", rec.Code, tc.status)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			if got := rec.Header().Get(apierror.ShouldRetryHeader); got != tc.wantRetry {
				t.Errorf("%s = %q, want %q", apierror.ShouldRetryHeader, got, tc.wantRetry)
			}

			body := decodeBody(t, rec)
			if got := body["request_id"]; got != reqID {
				t.Errorf("request_id = %v, want %q", got, reqID)
			}
			e, ok := body["error"].(map[string]any)
			if !ok {
				t.Fatalf("error = %v, want an object", body["error"])
			}
			want := map[string]any{
				"message":   tc.err.Message,
				"type":      tc.err.Type,
				"code":      tc.err.Code,
				"retryable": tc.err.Retryable,
			}
			for k, v := range want {
				if e[k] != v {
					t.Errorf("error.%s = %v, want %v", k, e[k], v)
				}
			}
			p, present := e["param"]
			if !present {
				t.Error("error.param is missing, want it present (null when unset)")
			} else if p != tc.wantParam {
				t.Errorf("error.param = %v, want %v", p, tc.wantParam)
			}
			if _, has := e["details"]; has != tc.wantDetails {
				t.Errorf("error.details present = %v, want %v", has, tc.wantDetails)
			}
		})
	}
}

// Without requestid.Middleware the body still has the field, empty.
func TestWriteWithoutRequestID(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	rec := httptest.NewRecorder()
	apierror.Write(rec, req, http.StatusUnauthorized, apierror.Error{Message: "m", Type: "t", Code: "c"})
	body := decodeBody(t, rec)
	if got, ok := body["request_id"]; !ok || got != "" {
		t.Errorf("request_id = %v (present %v), want \"\"", got, ok)
	}
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	return body
}
