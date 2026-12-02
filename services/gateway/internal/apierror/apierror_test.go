package apierror_test

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
			if got := sent(rec).Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			if got := sent(rec).Get(apierror.ShouldRetryHeader); got != tc.wantRetry {
				t.Errorf("%s = %q, want %q", apierror.ShouldRetryHeader, got, tc.wantRetry)
			}
			wantSized(t, rec)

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
	wantSized(t, rec)
	body := decodeBody(t, rec)
	if got, ok := body["request_id"]; !ok || got != "" {
		t.Errorf("request_id = %v (present %v), want \"\"", got, ok)
	}
}

// The body is one JSON line, sent with its exact length, in the shape that
// json.Encoder produced before Write set Content-Length.
func TestWriteBodyBytes(t *testing.T) {
	param := "messages[0].\"\""
	req := httptest.NewRequestWithContext(
		requestid.NewContext(t.Context(), reqID), http.MethodPost, "/v1/chat/completions", http.NoBody)
	rec := httptest.NewRecorder()
	apierror.Write(rec, req, http.StatusBadRequest, apierror.Error{
		Message: "Unsupported parameter: <x> & é", Type: apierror.TypeInvalidRequest,
		Code: apierror.CodeUnsupportedParameter, Param: &param,
	})
	want := `{"error":{"message":"Unsupported parameter: \u003cx\u003e \u0026 é","type":"invalid_request_error",` +
		`"code":"unsupported_parameter","param":"messages[0].\"\"","retryable":false},` +
		`"request_id":"` + reqID + `"}` + "\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}
	wantSized(t, rec)
}

// Details that cannot be encoded are dropped; the rest of the envelope is still sent
// with its status, headers and exact length.
func TestWriteUnmarshalableDetails(t *testing.T) {
	param := "seed"
	cases := map[string]struct {
		details   map[string]any
		param     *string
		retryable bool
		wantParam any
	}{
		"func, with param":      {details: map[string]any{"bad": func() {}}, param: &param, wantParam: "seed"},
		"channel, null param":   {details: map[string]any{"bad": make(chan int)}, retryable: true, wantParam: nil},
		"NaN next to good keys": {details: map[string]any{"ok": "x", "bad": math.NaN()}, wantParam: nil},
		"nested +Inf":           {details: map[string]any{"n": map[string]any{"v": math.Inf(1)}}, param: &param, wantParam: "seed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(
				requestid.NewContext(t.Context(), reqID), http.MethodPost, "/v1/chat/completions", http.NoBody)
			rec := httptest.NewRecorder()
			apierror.Write(rec, req, http.StatusBadGateway, apierror.Error{
				Message: "upstream failed", Type: apierror.TypeAPI, Code: apierror.CodeProviderError,
				Param: tc.param, Retryable: tc.retryable, Details: tc.details,
			})
			if rec.Code != http.StatusBadGateway {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusBadGateway)
			}
			if got, want := sent(rec).Get(apierror.ShouldRetryHeader), strconv.FormatBool(tc.retryable); got != want {
				t.Errorf("%s = %q, want %q", apierror.ShouldRetryHeader, got, want)
			}
			if got := sent(rec).Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			wantSized(t, rec)

			body := decodeBody(t, rec)
			if len(body) != 2 || body["request_id"] != reqID {
				t.Errorf("body = %v, want only error and request_id %q", body, reqID)
			}
			e, ok := body["error"].(map[string]any)
			if !ok {
				t.Fatalf("error = %v, want an object", body["error"])
			}
			want := map[string]any{
				"message": "upstream failed", "type": apierror.TypeAPI, "code": apierror.CodeProviderError,
				"param": tc.wantParam, "retryable": tc.retryable,
			}
			if len(e) != len(want) {
				t.Errorf("error = %v, want exactly the keys of %v (no details)", e, want)
			}
			for k, v := range want {
				if got, present := e[k]; !present || got != v {
					t.Errorf("error.%s = %v (present %v), want %v", k, got, present, v)
				}
			}
			if _, has := e["details"]; has {
				t.Errorf("error.details = %v, want it dropped", e["details"])
			}
		})
	}
}

// sent returns the headers as they were when the reply started; rec.Header() would
// also show headers set after WriteHeader, which never reach the client.
func sent(rec *httptest.ResponseRecorder) http.Header {
	res := rec.Result()
	defer res.Body.Close()
	return res.Header
}

// wantSized checks that Content-Length is the body length and the body is one line.
func wantSized(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	body := rec.Body.String()
	if got, want := sent(rec).Get("Content-Length"), strconv.Itoa(len(body)); got != want {
		t.Errorf("Content-Length = %q, want %q (the body length)", got, want)
	}
	if !strings.HasSuffix(body, "\n") || strings.Count(body, "\n") != 1 {
		t.Errorf("body %q, want one line ending in a newline", body)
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
