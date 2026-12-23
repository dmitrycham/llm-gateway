package cors_test

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/cors"
)

const adminUI = "https://admin.example.org"

const (
	loginPath   = "/api/v1/auth/login"
	uploadPath  = "/api/v1/workspaces/0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a/documents"
	unknownPath = "/api/v1/workspaces/x/nothing"
)

// serve sends one request through the middleware of configured and counts the calls of next,
// which answers status.
func serve(t *testing.T, configured, method, path string, header http.Header, status int,
) (*httptest.ResponseRecorder, int) {
	t.Helper()
	calls := 0
	h := cors.Middleware(configured)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(status)
		_, _ = w.Write([]byte("next"))
	}))
	req := httptest.NewRequestWithContext(t.Context(), method, path, http.NoBody)
	maps.Copy(req.Header, header)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, calls
}

// noCORSHeader fails on any Access-Control-* header.
func noCORSHeader(t *testing.T, h http.Header) {
	t.Helper()
	for name := range h {
		if strings.HasPrefix(name, "Access-Control-") {
			t.Errorf("unexpected header %s: %v", name, h[name])
		}
	}
}

func wantHeader(t *testing.T, got, want http.Header) {
	t.Helper()
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("headers = %v, want %v", got, want)
	}
}

func TestPreflight(t *testing.T) {
	cases := []struct {
		name, path, method, requestHeaders string
	}{
		{"login", loginPath, "POST", "content-type"},
		{"upload", uploadPath, "POST", "idempotency-key,x-csrf-token"},
		{"unknown path below a prefix", unknownPath, "GET", ""},
		// The answer does not depend on what is asked for.
		{"method and header that are not allowed", loginPath, "PATCH", "x-other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{"Origin": {adminUI}, "Access-Control-Request-Method": {tc.method}}
			if tc.requestHeaders != "" {
				header.Set("Access-Control-Request-Headers", tc.requestHeaders)
			}
			rec, calls := serve(t, adminUI, http.MethodOptions, tc.path, header, http.StatusTeapot)
			if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 || calls != 0 {
				t.Errorf("status %d, body %q, next called %d times; want an empty 204 without next",
					rec.Code, rec.Body, calls)
			}
			wantHeader(t, rec.Result().Header, http.Header{
				"Vary":                             {"Origin"},
				"Access-Control-Allow-Origin":      {adminUI},
				"Access-Control-Allow-Credentials": {"true"},
				"Access-Control-Allow-Methods":     {"GET, POST, PUT, DELETE"},
				"Access-Control-Allow-Headers":     {"Content-Type, Idempotency-Key, X-CSRF-Token"},
				"Access-Control-Max-Age":           {"600"},
			})
		})
	}
}

func TestAllowedRequest(t *testing.T) {
	cases := []struct {
		name, method, path, requestMethod string
		status                            int
	}{
		{"get", "GET", "/api/v1/auth/session", "", http.StatusOK},
		{"post", "POST", loginPath, "", http.StatusOK},
		{"401", "GET", "/api/v1/auth/session", "", http.StatusUnauthorized},
		{"429", "POST", loginPath, "", http.StatusTooManyRequests},
		{"503", "POST", uploadPath, "", http.StatusServiceUnavailable},
		// Only OPTIONS is a preflight.
		{"get with a request method header", "GET", unknownPath, "GET", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{"Origin": {adminUI}}
			if tc.requestMethod != "" {
				header.Set("Access-Control-Request-Method", tc.requestMethod)
			}
			rec, calls := serve(t, adminUI, tc.method, tc.path, header, tc.status)
			if rec.Code != tc.status || calls != 1 || rec.Body.String() != "next" {
				t.Errorf("status %d, body %q, next called %d times", rec.Code, rec.Body, calls)
			}
			got := rec.Result().Header
			got.Del("Content-Type") // sniffed by the recorder
			wantHeader(t, got, http.Header{
				"Vary":                             {"Origin"},
				"Access-Control-Allow-Origin":      {adminUI},
				"Access-Control-Allow-Credentials": {"true"},
				"Access-Control-Expose-Headers":    {"Retry-After, X-Request-ID"},
			})
		})
	}
}

func TestOriginNotAllowed(t *testing.T) {
	cases := []struct {
		name    string
		origins []string
	}{
		{"another origin", []string{"https://evil.example"}},
		{"another port", []string{adminUI + ":8443"}},
		{"http", []string{"http://admin.example.org"}},
		{"upper case", []string{"https://ADMIN.example.org"}},
		{"slash at the end", []string{adminUI + "/"}},
		{"longer name", []string{adminUI + ".evil.example"}},
		{"null", []string{"null"}},
		{"wildcard", []string{"*"}},
		{"empty", []string{""}},
		{"two headers", []string{adminUI, "https://evil.example"}},
		{"the origin twice", []string{adminUI, adminUI}},
		{"none", nil},
	}
	for _, tc := range cases {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodOptions} {
			t.Run(tc.name+" "+method, func(t *testing.T) {
				header := http.Header{}
				if tc.origins != nil {
					header["Origin"] = tc.origins
				}
				if method == http.MethodOptions {
					header.Set("Access-Control-Request-Method", "POST")
				}
				rec, calls := serve(t, adminUI, method, loginPath, header, http.StatusTeapot)
				if rec.Code != http.StatusTeapot || calls != 1 {
					t.Errorf("status %d, next called %d times; want the answer of next", rec.Code, calls)
				}
				noCORSHeader(t, rec.Header())
				if got := rec.Header().Values("Vary"); !slices.Equal(got, []string{"Origin"}) {
					t.Errorf("Vary = %v, want [Origin]", got)
				}
			})
		}
	}
}

func TestOptionsWithoutRequestMethod(t *testing.T) {
	cases := []struct {
		name   string
		header http.Header
	}{
		{"no header", http.Header{"Origin": {adminUI}}},
		{"empty header", http.Header{"Origin": {adminUI}, "Access-Control-Request-Method": {""}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, calls := serve(t, adminUI, http.MethodOptions, loginPath, tc.header, http.StatusMethodNotAllowed)
			if rec.Code != http.StatusMethodNotAllowed || calls != 1 {
				t.Errorf("status %d, next called %d times; want the answer of next", rec.Code, calls)
			}
			for _, name := range []string{
				"Access-Control-Allow-Methods", "Access-Control-Allow-Headers", "Access-Control-Max-Age",
			} {
				if v := rec.Header().Get(name); v != "" {
					t.Errorf("%s = %q on a request that is not a preflight", name, v)
				}
			}
		})
	}
}

func TestOtherPaths(t *testing.T) {
	for _, path := range []string{
		"/api/v1/sites/x/sessions", "/api/v1/sessions/x/messages", "/embed/x", "/health/live",
		"/api/v1/auth", "/api/v1/authx/y", "/api/v1/workspaces", "/api/v1/workspacesx/y", "/x/api/v1/auth/login",
	} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			t.Run(method+" "+path, func(t *testing.T) {
				header := http.Header{"Origin": {adminUI}, "Access-Control-Request-Method": {"POST"}}
				rec, calls := serve(t, adminUI, method, path, header, http.StatusTeapot)
				if rec.Code != http.StatusTeapot || calls != 1 {
					t.Errorf("status %d, next called %d times; want the answer of next", rec.Code, calls)
				}
				noCORSHeader(t, rec.Header())
				if v := rec.Header().Values("Vary"); v != nil {
					t.Errorf("Vary = %v, want none", v)
				}
			})
		}
	}
}

func TestWithoutOrigin(t *testing.T) {
	cases := []struct {
		name, method string
		header       http.Header
	}{
		{"request with an empty origin", "GET", http.Header{"Origin": {""}}},
		{"request without an origin", "GET", http.Header{}},
		{"preflight", "OPTIONS", http.Header{"Origin": {adminUI}, "Access-Control-Request-Method": {"POST"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, calls := serve(t, "", tc.method, loginPath, tc.header, http.StatusTeapot)
			if rec.Code != http.StatusTeapot || calls != 1 {
				t.Errorf("status %d, next called %d times; want the answer of next", rec.Code, calls)
			}
			noCORSHeader(t, rec.Header())
			if v := rec.Header().Values("Vary"); v != nil {
				t.Errorf("Vary = %v, want none", v)
			}
		})
	}
}

// Next gets the writer of the server itself, so that flushing and the read deadline of an upload
// keep working, and a Vary that it adds stays next to ours.
func TestNextGetsTheSameWriter(t *testing.T) {
	rec := httptest.NewRecorder()
	h := cors.Middleware(adminUI)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if w != http.ResponseWriter(rec) {
			t.Errorf("next got the writer %T, want the original one", w)
		}
		w.Header().Add("Vary", "Accept-Encoding")
	}))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, loginPath, http.NoBody)
	req.Header.Set("Origin", adminUI)
	h.ServeHTTP(rec, req)
	if got := rec.Header().Values("Vary"); !slices.Equal(got, []string{"Origin", "Accept-Encoding"}) {
		t.Errorf("Vary = %v, want [Origin Accept-Encoding]", got)
	}
}
