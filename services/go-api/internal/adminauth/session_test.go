package adminauth_test

import (
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
)

func TestSessionReturnsWhatTheLoginReturned(t *testing.T) {
	h := newHarness(t, "")
	login := h.login(testEmail, testPassword)
	c := login.cookie()
	if c == nil {
		t.Fatalf("got %d %s", login.code, login.raw)
	}
	for range 2 {
		rep := h.getSession(c.Value)
		if rep.code != http.StatusOK || !reflect.DeepEqual(rep.body, login.body) {
			t.Errorf("got %d %s, want %s", rep.code, rep.raw, login.raw)
		}
		if rep.header.Get("Cache-Control") != "no-store" || rep.header.Get("Set-Cookie") != "" {
			t.Errorf("headers = %v", rep.header)
		}
	}
}

func TestSessionRefused(t *testing.T) {
	h := newHarness(t, "")
	cookie, csrf := h.mustLogin()
	expired, expiredCSRF := h.mustLogin()
	sum := sha256.Sum256([]byte(expired))
	session := h.store.sessions[string(sum[:])]
	session.Expired = true
	h.store.sessions[string(sum[:])] = session

	cases := []struct {
		name    string
		cookies []string
		csrf    string
		code    string
	}{
		{"no cookie", nil, csrf, "unauthenticated"},
		{"empty", []string{"admin_session="}, csrf, "unauthenticated"},
		{"two cookies", []string{"admin_session=" + cookie + "; admin_session=" + cookie}, csrf, "unauthenticated"},
		{"two headers", []string{"admin_session=" + cookie, "admin_session=x"}, csrf, "unauthenticated"},
		{"unknown", []string{"admin_session=nope"}, csrf, "unauthenticated"},
		{"other name", []string{"session=" + cookie}, csrf, "unauthenticated"},
		{"expired", []string{"admin_session=" + expired}, expiredCSRF, "session_expired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{"X-Csrf-Token": {tc.csrf}}
			if tc.cookies != nil {
				header["Cookie"] = tc.cookies
			}
			// An expired session cannot log out either.
			for _, in := range []request{
				{method: http.MethodGet, path: sessionPath, header: header},
				{method: http.MethodPost, path: logoutPath, header: header},
			} {
				rep := h.serve(in)
				if rep.code != http.StatusUnauthorized || rep.errorCode() != tc.code {
					t.Errorf("%s: got %d %s, want 401 %s", in.path, rep.code, rep.raw, tc.code)
				}
				if rep.header.Get("WWW-Authenticate") != "" || rep.header.Get("Cache-Control") != "no-store" {
					t.Errorf("%s: headers = %v", in.path, rep.header)
				}
			}
		})
	}
	if h.store.called("DeleteAdminSession") != 0 {
		t.Error("a refused logout deleted a session")
	}
}

func TestLogout(t *testing.T) {
	h := newHarness(t, "")
	cookie, csrf := h.mustLogin()
	other, otherCSRF := h.mustLogin()

	for name, tokens := range map[string][]string{
		"no token":                nil,
		"empty token":             {""},
		"wrong token":             {"wrong"},
		"the cookie as the token": {cookie},
		"doubled token":           {csrf, csrf},
		"right and wrong":         {csrf, "wrong"},
		"token of another":        {otherCSRF},
	} {
		t.Run(name, func(t *testing.T) {
			rep := h.serve(logoutRequest(cookie, tokens...))
			if rep.code != http.StatusForbidden || rep.errorCode() != "csrf_failed" {
				t.Errorf("got %d %s, want 403 csrf_failed", rep.code, rep.raw)
			}
			if rep.header.Get("Set-Cookie") != "" {
				t.Errorf("the cookie was changed: %v", rep.header)
			}
			if got := h.getSession(cookie); got.code != http.StatusOK {
				t.Errorf("the session is gone: %d %s", got.code, got.raw)
			}
		})
	}
	t.Run("foreign origin with the right token", func(t *testing.T) {
		in := logoutRequest(cookie, csrf)
		in.header.Set("Origin", "https://evil.example")
		rep := h.serve(in)
		if rep.code != http.StatusForbidden || rep.errorCode() != "origin_not_allowed" || h.store.sessionCount() != 2 {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
	})
	t.Run("right token", func(t *testing.T) {
		rep := h.serve(logoutRequest(cookie, csrf))
		if rep.code != http.StatusNoContent || rep.raw != "" {
			t.Fatalf("got %d %q", rep.code, rep.raw)
		}
		set := rep.header.Get("Set-Cookie")
		for _, want := range []string{"admin_session=;", "Path=/", "Max-Age=0", "HttpOnly", "Secure", "SameSite=Lax"} {
			if !strings.Contains(set, want) {
				t.Errorf("Set-Cookie = %q, want %s", set, want)
			}
		}
		if strings.Contains(set, "Domain") || rep.header.Get("Cache-Control") != "no-store" {
			t.Errorf("headers = %v", rep.header)
		}
		if got := h.getSession(cookie); got.code != http.StatusUnauthorized || got.errorCode() != "unauthenticated" {
			t.Errorf("the old cookie: %d %s", got.code, got.raw)
		}
		if got := h.getSession(other); got.code != http.StatusOK {
			t.Errorf("the other session: %d %s", got.code, got.raw)
		}
		if logs := h.logs.String(); !strings.Contains(logs, `"msg":"admin logout"`) ||
			!strings.Contains(logs, h.user.id.String()) {
			t.Errorf("logs lack the logout line: %s", logs)
		}
	})
}

// A parallel logout may delete the session between the lookup and the delete.
func TestLogoutSessionAlreadyDeleted(t *testing.T) {
	h := newHarness(t, "")
	cookie, csrf := h.mustLogin()
	h.store.beforeDelete = func() { clear(h.store.sessions) }
	rep := h.serve(logoutRequest(cookie, csrf))
	if c := rep.cookie(); rep.code != http.StatusNoContent || c == nil || c.MaxAge >= 0 {
		t.Errorf("got %d %s %v", rep.code, rep.raw, rep.header)
	}
}

func TestRequireCSRF(t *testing.T) {
	h := newHarness(t, "")
	cookie, csrf := h.mustLogin()
	handled := func(w http.ResponseWriter, r *http.Request) {
		session, ok := adminauth.SessionFromContext(r.Context())
		if !ok || session.UserID != h.user.id {
			t.Errorf("session in context = %+v, %v", session, ok)
		}
		w.WriteHeader(http.StatusNoContent)
	}
	router := server.NewRouter(slog.New(slog.DiscardHandler), func(r chi.Router) {
		guarded := r.With(h.admin.RequireSession, h.admin.RequireCSRF)
		for _, method := range []string{"GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"} {
			guarded.Method(method, "/admin", http.HandlerFunc(handled))
		}
		r.With(h.admin.RequireCSRF).Post("/no-session", func(http.ResponseWriter, *http.Request) {
			t.Error("a change passed without a session")
		})
	})
	cases := []struct {
		method string
		passes bool
	}{
		{"GET", true},
		{"HEAD", true},
		{"OPTIONS", true},
		{"POST", false},
		{"PUT", false},
		{"PATCH", false},
		{"DELETE", false},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			header := cookieHeader(cookie)
			rep := serve(t.Context(), t, router, request{method: tc.method, path: "/admin", header: header})
			want := http.StatusNoContent
			if !tc.passes {
				want = http.StatusForbidden
			}
			if rep.code != want {
				t.Errorf("without the token: %d %s, want %d", rep.code, rep.raw, want)
			}
			header.Set("X-CSRF-Token", csrf)
			rep = serve(t.Context(), t, router, request{method: tc.method, path: "/admin", header: header})
			if rep.code != http.StatusNoContent {
				t.Errorf("with the token: %d %s", rep.code, rep.raw)
			}
		})
	}
	t.Run("without RequireSession", func(t *testing.T) {
		rep := serve(t.Context(), t, router, request{
			method: "POST", path: "/no-session", header: http.Header{"X-Csrf-Token": {csrf}},
		})
		if rep.code != http.StatusForbidden {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
	})
}

func TestNotConfigured(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	router := server.NewRouter(logger, adminauth.New(nil, adminauth.Config{SessionTTL: sessionTTL}, logger).Routes)
	for _, in := range []request{
		{method: http.MethodPost, path: loginPath, body: loginBody(testEmail, testPassword)},
		{method: http.MethodGet, path: sessionPath},
		{method: http.MethodGet, path: sessionPath, header: cookieHeader("x")},
		{method: http.MethodPost, path: logoutPath},
	} {
		rep := serve(t.Context(), t, router, in)
		if rep.code != http.StatusServiceUnavailable || rep.errorCode() != "dependency_unavailable" ||
			rep.details()["dependency"] != "postgres" || rep.header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s: %d %s", in.method, in.path, rep.code, rep.raw)
		}
	}
}

func TestNoSecretsInLogsOrErrors(t *testing.T) {
	h := newHarness(t, "")
	ok := h.login(testEmail, testPassword)
	c := ok.cookie()
	if c == nil {
		t.Fatalf("got %d %s", ok.code, ok.raw)
	}
	cookie := c.Value
	csrf, _ := ok.body["csrf_token"].(string)

	var errorBodies []string
	record := func(want int, rep reply) {
		t.Helper()
		if rep.code != want {
			t.Errorf("got %d %s, want %d", rep.code, rep.raw, want)
		}
		errorBodies = append(errorBodies, rep.raw)
	}
	record(401, h.login(testEmail, testPassword+"-wrong"))
	// A password typed into the email field.
	record(422, h.login(testPassword, testEmail))
	record(403, h.serve(logoutRequest(cookie, csrf+"x")))
	foreign := logoutRequest(cookie, csrf)
	foreign.header.Set("Origin", "https://evil.example")
	record(403, h.serve(foreign))
	h.store.fail["AdminByEmail"] = errors.New("boom")
	record(503, h.login(testEmail, testPassword))
	h.store.fail["DeleteAdminSession"] = errors.New("boom")
	record(503, h.serve(logoutRequest(cookie, csrf)))
	delete(h.store.fail, "AdminByEmail")
	// Use up the rest of the account limit.
	for range 5 {
		h.login(testEmail, testPassword+"-wrong")
	}
	record(429, h.login(testEmail, testPassword))

	logs := h.logs.String()
	for name, secret := range map[string]string{
		"password": testPassword, "email": testEmail, "cookie": cookie, "csrf token": csrf,
	} {
		if strings.Contains(logs, secret) {
			t.Errorf("the logs hold the %s", name)
		}
		for _, body := range errorBodies {
			if strings.Contains(body, secret) {
				t.Errorf("an error body holds the %s: %s", name, body)
			}
		}
	}
}
