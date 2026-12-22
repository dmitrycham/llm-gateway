package adminauth_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/password"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

func TestLoginSuccess(t *testing.T) {
	h := newHarness(t, "")
	workspace := uuid.New()
	h.user.memberships = []store.Membership{{WorkspaceID: workspace, Name: "Docs", Role: "owner"}}

	rep := h.login(testEmail, testPassword)
	if rep.code != http.StatusOK {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	c := rep.cookie()
	if c == nil {
		t.Fatalf("no cookie: %v", rep.header)
	}
	csrf, _ := rep.body["csrf_token"].(string)
	want := map[string]any{
		"csrf_token": csrf,
		"expires_at": "2030-01-02T02:04:05Z",
		"user":       map[string]any{"user_id": h.user.id.String(), "email": testEmail},
		"workspaces": []any{map[string]any{"workspace_id": workspace.String(), "name": "Docs", "role": "owner"}},
	}
	if !reflect.DeepEqual(rep.body, want) {
		t.Errorf("body = %s, want %v", rep.raw, want)
	}
	if len(csrf) != 43 || csrf == c.Value {
		t.Errorf("csrf_token = %q, want 43 characters that differ from the cookie", csrf)
	}
	if len(c.Value) != 43 {
		t.Errorf("cookie value has %d characters, want 43", len(c.Value))
	}
	if c.Path != "/" || c.MaxAge != int(sessionTTL.Seconds()) || !c.HttpOnly || !c.Secure ||
		c.SameSite != http.SameSiteLaxMode || c.Domain != "" {
		t.Errorf("cookie = %s", c.Raw)
	}
	if got := len(rep.header.Values("Set-Cookie")); got != 1 {
		t.Errorf("%d cookies set, want 1", got)
	}
	if got := rep.header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	sum := sha256.Sum256([]byte(c.Value))
	if _, ok := h.store.sessions[string(sum[:])]; !ok || h.store.sessionCount() != 1 {
		t.Error("the stored hash is not the SHA-256 of the cookie value")
	}
	if h.store.createdTTL != sessionTTL {
		t.Errorf("ttl = %s, want %s", h.store.createdTTL, sessionTTL)
	}
	if logs := h.logs.String(); !strings.Contains(logs, `"msg":"admin login"`) ||
		!strings.Contains(logs, `"outcome":"ok"`) || !strings.Contains(logs, h.user.id.String()) {
		t.Errorf("logs lack the login line: %s", logs)
	}
}

func TestLoginWithoutMembershipsAndUpperCaseEmail(t *testing.T) {
	h := newHarness(t, "")
	rep := h.login(strings.ToUpper(testEmail), testPassword)
	if rep.code != http.StatusOK || !strings.Contains(rep.raw, `"workspaces":[]`) {
		t.Errorf("got %d %s, want 200 with an empty list", rep.code, rep.raw)
	}
}

func TestLoginWrongCredentials(t *testing.T) {
	// The time of one real check: an answer without a user must pay for one too.
	dummy, err := password.Dummy()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := password.Verify("x", dummy); err != nil {
		t.Fatal(err)
	}
	oneCheck := time.Since(start)

	cases := []struct {
		name         string
		email, given string
		prepare      func(*harness)
		noUser       bool
	}{
		{name: "wrong password", email: testEmail, given: "wrong"},
		{name: "unknown email", email: "nobody@example.org", given: testPassword, noUser: true},
		{
			name: "disabled user", email: testEmail, given: testPassword, noUser: true,
			prepare: func(h *harness) { h.user.disabled = true },
		},
	}
	var first map[string]any
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			if tc.prepare != nil {
				tc.prepare(h)
			}
			began := time.Now()
			rep := h.login(tc.email, tc.given)
			took := time.Since(began)
			if rep.code != http.StatusUnauthorized || rep.errorCode() != "unauthenticated" {
				t.Fatalf("got %d %s", rep.code, rep.raw)
			}
			if rep.header.Get("WWW-Authenticate") != "" || rep.header.Get("Set-Cookie") != "" {
				t.Errorf("headers = %v, want no challenge and no cookie", rep.header)
			}
			if h.store.called("CreateAdminSession") != 0 {
				t.Error("a session was created")
			}
			if !strings.Contains(h.logs.String(), `"outcome":"wrong_credentials"`) ||
				strings.Contains(h.logs.String(), `"user_id"`) {
				t.Errorf("logs = %s", h.logs.String())
			}
			// A generous bound: only a skipped check is this much faster.
			if tc.noUser && took < oneCheck/4 {
				t.Errorf("answered in %s, one password check takes %s", took, oneCheck)
			}
			delete(rep.body, "request_id")
			if first == nil {
				first = rep.body
			} else if !reflect.DeepEqual(first, rep.body) {
				t.Errorf("body = %v, want %v", rep.body, first)
			}
		})
	}
}

func TestLoginBody(t *testing.T) {
	const marker = "VALUEMARKER"
	email := func(v string) string { return loginBody(v, marker) }
	long := strings.Repeat("a", 64) + "@" + strings.Repeat(strings.Repeat("b", 60)+".", 3)
	longest := long + strings.Repeat("c", 254-len(long))
	cases := []struct {
		name, body string
		status     int
		path       string // details.fields[0].path of a 422
	}{
		{"invalid JSON", `{"email":"` + marker, 400, ""},
		{"empty body", "", 400, ""},
		{"invalid UTF-8", `{"email":"a@b.org","password":"` + marker + "\xff\"}", 400, ""},
		{"not an object", `["` + marker + `"]`, 422, "$"},
		{"unknown field", `{"email":"a@b.org","password":"p","` + marker + `":1}`, 422, "$"},
		{"field in another case", `{"Email":"a@b.org","password":"p"}`, 422, "$"},
		{"no email", `{"password":"` + marker + `"}`, 422, "email"},
		{"no password", `{"email":"a@b.org"}`, 422, "password"},
		{"email number", `{"email":5,"password":"p"}`, 422, "email"},
		{"email null", `{"email":null,"password":"p"}`, 422, "email"},
		{"password array", `{"email":"a@b.org","password":["` + marker + `"]}`, 422, "password"},
		{"password null", `{"email":"a@b.org","password":null}`, 422, "password"},
		{"empty password", loginBody("a@b.org", ""), 422, "password"},
		{"password too long", loginBody("a@b.org", strings.Repeat("é", 1025)), 422, "password"},
		{"empty email", email(""), 422, "email"},
		{"email without at", email(marker), 422, "email"},
		{"display name", email("Name <" + marker + "@example.org>"), 422, "email"},
		{"angle brackets", email("<" + marker + "@example.org>"), 422, "email"},
		{"comment", email(marker + "@example.org(x)"), 422, "email"},
		{"space", email(marker + " @example.org"), 422, "email"},
		{"leading space", email(" " + marker + "@example.org"), 422, "email"},
		{"trailing newline", email(marker + "@example.org\n"), 422, "email"},
		{"non-ASCII", email(marker + "é@example.org"), 422, "email"},
		{"email of 255", email(longest + "c"), 422, "email"},
		{"body over 16 KiB", `{"email":"a@b.org","password":"p"}` + strings.Repeat(" ", 16<<10), 422, "$"},
		// Accepted bodies: the user is unknown, so the answer is 401.
		{"email of 3", loginBody("a@b", "p"), 401, ""},
		{"email of 254", loginBody(longest, "p"), 401, ""},
		{"password of 1024", loginBody("a@b.org", strings.Repeat("é", 1024)), 401, ""},
		{
			"1024 escaped code points", `{"email":"a@b.org","password":"` + strings.Repeat(`\ud83d\ude00`, 1024) + `"}`,
			401, "",
		},
	}
	codes := map[int]string{400: "invalid_request", 401: "unauthenticated", 422: "validation_failed"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			rep := h.serve(request{method: http.MethodPost, path: loginPath, body: tc.body})
			if rep.code != tc.status || rep.errorCode() != codes[tc.status] {
				t.Fatalf("got %d %.300s, want %d", rep.code, rep.raw, tc.status)
			}
			if strings.Contains(rep.raw, marker) || strings.Contains(h.logs.String(), marker) {
				t.Errorf("a value is quoted: %.300s", rep.raw)
			}
			if tc.status != 401 && h.store.called("AdminByEmail") != 0 {
				t.Error("an invalid body reached the store")
			}
			if tc.path != "" {
				fields, _ := rep.details()["fields"].([]any)
				if len(fields) != 1 {
					t.Fatalf("fields = %v", fields)
				}
				if field, _ := fields[0].(map[string]any); field["path"] != tc.path {
					t.Errorf("fields = %v, want path %q", fields, tc.path)
				}
			}
		})
	}
}

func TestOrigin(t *testing.T) {
	// httptest sends Host: example.com.
	cases := []struct {
		name    string
		ui      string
		origins []string
		allowed bool
	}{
		{"none", adminOrigin, nil, true},
		{"own host", adminOrigin, []string{"http://example.com"}, true},
		{"own host over TLS at a proxy", "", []string{"https://example.com"}, true},
		{"own host in another case", "", []string{"https://EXAMPLE.com"}, true},
		{"admin UI", adminOrigin, []string{adminOrigin}, true},
		{"admin UI without a setting", "", []string{adminOrigin}, false},
		{"admin UI other scheme", adminOrigin, []string{"http://admin.example.org"}, false},
		{"other host", adminOrigin, []string{"https://evil.example"}, false},
		{"other port", "", []string{"http://example.com:8443"}, false},
		{"subdomain", "", []string{"http://a.example.com"}, false},
		{"null", adminOrigin, []string{"null"}, false},
		{"with a path", "", []string{"http://example.com/"}, false},
		{"other scheme", "", []string{"ftp://example.com"}, false},
		{"no scheme", "", []string{"example.com"}, false},
		{"empty", "", []string{""}, false},
		{"two headers", "", []string{"http://example.com", "http://example.com"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.ui)
			cookie, csrf := h.mustLogin()

			login := request{
				method: http.MethodPost, path: loginPath, header: http.Header{},
				body: loginBody(testEmail, testPassword),
			}
			logout := logoutRequest(cookie, csrf)
			if tc.origins != nil {
				login.header["Origin"] = tc.origins
				logout.header["Origin"] = tc.origins
			}
			for _, in := range []request{login, logout} {
				rep := h.serve(in)
				switch {
				case tc.allowed && rep.code != http.StatusOK && rep.code != http.StatusNoContent:
					t.Errorf("%s: got %d %s, want success", in.path, rep.code, rep.raw)
				case !tc.allowed && (rep.code != http.StatusForbidden || rep.errorCode() != "origin_not_allowed"):
					t.Errorf("%s: got %d %s, want 403 origin_not_allowed", in.path, rep.code, rep.raw)
				}
			}
			if !tc.allowed && (h.store.sessionCount() != 1 || h.store.called("AdminByEmail") != 1) {
				t.Error("a refused request reached the store or changed the sessions")
			}
		})
	}
}

// wantRateLimited checks the 429 of the contract.
func wantRateLimited(t *testing.T, rep reply) {
	t.Helper()
	if rep.code != http.StatusTooManyRequests || rep.errorCode() != "rate_limited" ||
		rep.errorObject()["retryable"] != true {
		t.Fatalf("got %d %s, want a retryable 429 rate_limited", rep.code, rep.raw)
	}
	if n, err := strconv.Atoi(rep.header.Get("Retry-After")); err != nil || n < 1 || n > 60 {
		t.Errorf("Retry-After = %q, want 1 to 60 seconds", rep.header.Get("Retry-After"))
	}
}

func TestLoginAccountLimit(t *testing.T) {
	h := newHarness(t, "")
	other := *h.user
	other.id = uuid.New()
	h.store.users["other@example.org"] = &other
	for i := range 5 {
		// A success counts too, and it does not reset the limit.
		given, want := "wrong", http.StatusUnauthorized
		if i == 2 {
			given, want = testPassword, http.StatusOK
		}
		if rep := h.login(testEmail, given); rep.code != want {
			t.Fatalf("attempt %d: %d %s", i+1, rep.code, rep.raw)
		}
	}
	lookups, sessions := h.store.called("AdminByEmail"), h.store.sessionCount()
	wantRateLimited(t, h.login(testEmail, testPassword))
	// The letter case of the email does not open a new bucket.
	wantRateLimited(t, h.login(strings.ToUpper(testEmail), testPassword))
	if h.store.called("AdminByEmail") != lookups || h.store.sessionCount() != sessions {
		t.Error("a limited attempt reached the store")
	}
	if !strings.Contains(h.logs.String(), `"outcome":"rate_limited"`) {
		t.Errorf("logs = %s", h.logs.String())
	}
	if rep := h.login("other@example.org", testPassword); rep.code != http.StatusOK {
		t.Errorf("another email from the same IP: %d %s", rep.code, rep.raw)
	}
	elsewhere := h.serve(request{
		method: http.MethodPost, path: loginPath, remoteAddr: "198.51.100.7:1", body: loginBody(testEmail, testPassword),
	})
	if elsewhere.code != http.StatusOK {
		t.Errorf("the same email from another IP: %d %s", elsewhere.code, elsewhere.raw)
	}
}

func TestLoginIPLimit(t *testing.T) {
	same := func(addr string) func(int) string { return func(int) string { return addr } }
	cases := []struct {
		name  string
		addr  func(i int) string // of the first 20 attempts
		next  string
		limit bool // whether next shares their limit
	}{
		{"same IPv4, other ports", func(i int) string { return fmt.Sprintf("192.0.2.1:%d", 1000+i) }, "192.0.2.1:9", true},
		{"other IPv4", same("192.0.2.1:1"), "192.0.2.2:1", false},
		{
			"IPv6 of one /64", func(i int) string { return fmt.Sprintf("[2001:db8:1:2::%x]:1", i+1) },
			"[2001:db8:1:2:ffff:ffff:ffff:ffff]:1", true,
		},
		{"IPv6 of another /64", same("[2001:db8:1:2::1]:1"), "[2001:db8:1:3::1]:1", false},
		{"IPv4-mapped IPv6", same("192.0.2.1:1"), "[::ffff:192.0.2.1]:1", true},
		{"IPv4-mapped IPv6 is not one /64", same("[::ffff:192.0.2.1]:1"), "[::ffff:192.0.2.2]:1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, "")
			// An invalid body counts against the IP and costs no password check.
			attempt := func(addr, forwarded string) reply {
				return h.serve(request{
					method: http.MethodPost, path: loginPath, remoteAddr: addr, body: "{",
					header: http.Header{"X-Forwarded-For": {forwarded}},
				})
			}
			for i := range 20 {
				// A new X-Forwarded-For every time changes nothing.
				if rep := attempt(tc.addr(i), fmt.Sprintf("203.0.113.%d", i)); rep.code != http.StatusBadRequest {
					t.Fatalf("attempt %d: %d %s", i+1, rep.code, rep.raw)
				}
			}
			rep := attempt(tc.next, "203.0.113.200")
			if tc.limit {
				wantRateLimited(t, rep)
			} else if rep.code != http.StatusBadRequest {
				t.Errorf("got %d %s, want its own limit", rep.code, rep.raw)
			}
		})
	}
}

// A value that the client sends must never become the session (fixation).
func TestLoginIgnoresTheCookieOfTheClient(t *testing.T) {
	h := newHarness(t, "")
	const planted = "planted-value-0123456789012345678901234567"
	rep := h.serve(request{
		method: http.MethodPost, path: loginPath, header: cookieHeader(planted),
		body: loginBody(testEmail, testPassword),
	})
	c := rep.cookie()
	if rep.code != http.StatusOK || c == nil || c.Value == planted {
		t.Fatalf("got %d %s cookie %v", rep.code, rep.raw, c)
	}
	if got := h.getSession(planted); got.code != http.StatusUnauthorized {
		t.Errorf("the planted value is a session: %d %s", got.code, got.raw)
	}
	if next, _ := h.mustLogin(); next == c.Value {
		t.Error("two logins gave the same token")
	}
}

func TestLoginUserDisabledDuringTheCheck(t *testing.T) {
	h := newHarness(t, "")
	h.store.beforeCreate = func() {
		h.store.mu.Lock()
		defer h.store.mu.Unlock()
		h.user.disabled = true
	}
	rep := h.login(testEmail, testPassword)
	if rep.code != http.StatusUnauthorized || rep.errorCode() != "unauthenticated" || rep.cookie() != nil ||
		rep.header.Get("WWW-Authenticate") != "" {
		t.Errorf("got %d %s %v", rep.code, rep.raw, rep.header)
	}
}

func TestLoginMalformedStoredHash(t *testing.T) {
	h := newHarness(t, "")
	h.user.hash = "pbkdf2-sha256$0$STOREDMARKER$x"
	rep := h.login(testEmail, testPassword)
	if rep.code != http.StatusUnauthorized || rep.errorCode() != "unauthenticated" || rep.cookie() != nil {
		t.Errorf("got %d %s", rep.code, rep.raw)
	}
	var found bool
	for line := range bytes.SplitSeq([]byte(h.logs.String()), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) == nil && entry["level"] == "ERROR" && entry["user_id"] == h.user.id.String() {
			found = true
		}
	}
	if !found || strings.Contains(h.logs.String(), "STOREDMARKER") {
		t.Errorf("want an error log with the user_id and without the hash: %s", h.logs.String())
	}
}

func TestStoreErrors(t *testing.T) {
	for _, method := range []string{"AdminByEmail", "CreateAdminSession", "AdminSessionByTokenHash", "DeleteAdminSession"} {
		t.Run(method, func(t *testing.T) {
			h := newHarness(t, "")
			cookie, csrf := h.mustLogin()
			h.store.fail[method] = errors.New("boom")
			var rep reply
			switch method {
			case "AdminByEmail", "CreateAdminSession":
				rep = h.login(testEmail, testPassword)
			case "AdminSessionByTokenHash":
				rep = h.getSession(cookie)
			default:
				rep = h.serve(logoutRequest(cookie, csrf))
			}
			if rep.code != http.StatusServiceUnavailable || rep.errorCode() != "dependency_unavailable" ||
				rep.errorObject()["retryable"] != true || rep.details()["dependency"] != "postgres" {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if rep.header.Get("Set-Cookie") != "" {
				t.Errorf("a failed request set a cookie: %v", rep.header)
			}
		})
	}
}
