package apierror_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
)

func TestWrite(t *testing.T) {
	cases := []struct {
		name          string
		err           apierror.Error
		status        int
		code, message string
		challenge     string
	}{
		{
			"widget 401", apierror.New(401, apierror.CodeUnauthenticated, false),
			401, "unauthenticated", "Session token is missing or invalid", "Bearer",
		},
		{
			"widget expired", apierror.New(401, apierror.CodeSessionExpired, false),
			401, "session_expired", "The session has expired", "Bearer",
		},
		{
			"admin 401", apierror.AdminUnauthenticated(apierror.CodeUnauthenticated),
			401, "unauthenticated", "Authentication required", "",
		},
		{
			"admin expired", apierror.AdminUnauthenticated(apierror.CodeSessionExpired),
			401, "session_expired", "The session has expired", "",
		},
		{
			"admin 401 with a detail", apierror.AdminUnauthenticated(apierror.CodeUnauthenticated).With("k", "v"),
			401, "unauthenticated", "Authentication required", "",
		},
		{
			"csrf", apierror.New(403, apierror.CodeCSRFFailed, false),
			403, "csrf_failed", "CSRF token is missing or invalid", "",
		},
		{
			"origin", apierror.New(403, apierror.CodeOriginNotAllowed, false),
			403, "origin_not_allowed", "Requests from this origin are not allowed", "",
		},
		{
			"forbidden", apierror.New(403, apierror.CodeForbidden, false),
			403, "forbidden", "Your role does not allow this operation", "",
		},
		{
			"file too large", apierror.New(413, apierror.CodeFileTooLarge, false),
			413, "file_too_large", "The file exceeds the maximum size", "",
		},
		{
			"file type", apierror.New(422, apierror.CodeUnsupportedFileType, false),
			422, "unsupported_file_type", "This file type is not supported", "",
		},
		{
			"jobs", apierror.New(429, apierror.CodeTooManyJobs, true),
			429, "too_many_jobs", "The workspace has too many active indexing jobs", "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			apierror.Write(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody), tc.err)
			var body struct {
				Error struct{ Code, Message string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || body.Error.Code != tc.code || body.Error.Message != tc.message {
				t.Errorf("got %d %s, want %d %s %q", rec.Code, rec.Body, tc.status, tc.code, tc.message)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != tc.challenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tc.challenge)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q", got)
			}
		})
	}
}
