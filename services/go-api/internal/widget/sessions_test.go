package widget_test

import (
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/widget"
)

const sessionsPath = "/api/v1/sites/demo/sessions"

func TestCreateSession(t *testing.T) {
	h := newHarness(t, defaultConfig)
	h.store.max = 7
	rep := do(t.Context(), t, h.handler, http.MethodPost, sessionsPath, nil, "")
	if rep.code != http.StatusCreated {
		t.Fatalf("status = %d: %s", rep.code, rep.raw)
	}
	if rep.header.Get("Cache-Control") != "no-store" || rep.header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", rep.header)
	}
	token, _ := rep.body["session_token"].(string)
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(token) {
		t.Errorf("session_token is not 43 characters of base64url")
	}
	if len(h.store.created) != 1 {
		t.Fatalf("created = %d sessions", len(h.store.created))
	}
	created := h.store.created[0]
	if want := sha256.Sum256([]byte(token)); string(created.hash) != string(want[:]) {
		t.Error("the stored hash is not sha256 of the token")
	}
	if created.siteKey != "demo" || created.ttl != defaultConfig.SessionTTL {
		t.Errorf("created with site %q, ttl %s", created.siteKey, created.ttl)
	}
	if rep.body["expires_at"] != "2030-01-02T02:04:05Z" {
		t.Errorf("expires_at = %v, want UTC", rep.body["expires_at"])
	}
	limits, _ := rep.body["limits"].(map[string]any)
	if limits["max_messages"] != float64(7) || limits["max_message_length"] != float64(2000) {
		t.Errorf("limits = %v", limits)
	}
	if strings.Contains(h.logs.String(), token) {
		t.Error("the token is in the log")
	}

	// The token works, and every session gets another one.
	again := do(t.Context(), t, h.handler, http.MethodPost, sessionsPath, nil, "")
	if again.body["session_token"] == token {
		t.Error("two sessions got the same token")
	}
	id, _ := rep.body["session_id"].(string)
	list := do(t.Context(), t, h.handler, http.MethodGet, "/api/v1/sessions/"+id+"/messages", bearer(token), "")
	if list.code != http.StatusOK {
		t.Errorf("the new token got %d: %s", list.code, list.raw)
	}
}

func TestCreateSessionBodies(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		code       string
	}{
		{"empty", "", 201, ""},
		{"white space", " \n ", 201, ""},
		{"empty object", "{}", 201, ""},
		{"human check token", `{"human_check_token":"x"}`, 201, ""},
		{"longest token", `{"human_check_token":"` + strings.Repeat("x", 4096) + `"}`, 201, ""},
		{"invalid JSON", `{"a":`, 400, "invalid_request"},
		{"invalid UTF-8", "{\"human_check_token\":\"\xff\"}", 400, "invalid_request"},
		{"array", `[]`, 422, "validation_failed"},
		{"null", `null`, 422, "validation_failed"},
		{"unknown field", `{"FIELD-MARKER":1}`, 422, "validation_failed"},
		{"field in another case", `{"Human_Check_Token":"x"}`, 422, "validation_failed"},
		{"token too long", `{"human_check_token":"` + strings.Repeat("x", 4097) + `"}`, 422, "validation_failed"},
		{"token empty", `{"human_check_token":""}`, 422, "validation_failed"},
		{"token not a string", `{"human_check_token":1}`, 422, "validation_failed"},
		{"oversized", `{"human_check_token":"x"}` + strings.Repeat(" ", 8<<10), 422, "validation_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			rep := do(t.Context(), t, h.handler, http.MethodPost, sessionsPath, nil, tc.body)
			if rep.code != tc.status || rep.errorCode() != tc.code {
				t.Errorf("got %d %s, want %d %q", rep.code, rep.raw, tc.status, tc.code)
			}
			if tc.status != 201 && len(h.store.created) != 0 {
				t.Error("a refused request created a session")
			}
			if strings.Contains(rep.raw, "FIELD-MARKER") {
				t.Error("the answer echoes a field name of the client")
			}
		})
	}
}

func TestCreateSessionErrors(t *testing.T) {
	cases := []struct {
		name, path string
		err        error
		status     int
		code       string
		retryable  bool
	}{
		{"unknown site", sessionsPath, store.ErrSiteNotFound, 404, "not_found", false},
		{"database error", sessionsPath, errors.New("boom"), 503, "dependency_unavailable", true},
		{"site key in upper case", "/api/v1/sites/Demo/sessions", nil, 400, "invalid_request", false},
		{"site key too short", "/api/v1/sites/ab/sessions", nil, 400, "invalid_request", false},
		{"site key starts with a dash", "/api/v1/sites/-demo/sessions", nil, 400, "invalid_request", false},
		{"site key too long", "/api/v1/sites/" + strings.Repeat("a", 64) + "/sessions", nil, 400, "invalid_request", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.fail["CreateSession"] = tc.err
			rep := do(t.Context(), t, h.handler, http.MethodPost, tc.path, nil, "")
			if rep.code != tc.status || rep.errorCode() != tc.code || rep.errorObject()["retryable"] != tc.retryable {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if rep.header.Get("Cache-Control") != "no-store" || rep.body["request_id"] == "" {
				t.Errorf("headers %v, body %s", rep.header, rep.raw)
			}
			if tc.status == 503 && rep.details()["dependency"] != "postgres" {
				t.Errorf("details = %v", rep.details())
			}
		})
	}
}

func TestWithoutConfiguration(t *testing.T) {
	db := newFakeStore()
	session := db.addSession(testToken, false)
	ai := startAI(t, &fakeAI{})
	logger := slog.New(slog.DiscardHandler)
	messages := "/api/v1/sessions/" + session.ID.String() + "/messages"
	routes := []struct{ method, path string }{
		{http.MethodPost, sessionsPath},
		{http.MethodPost, messages},
		{http.MethodGet, messages},
		{http.MethodGet, messages + "/" + session.ID.String()},
		{http.MethodGet, "/embed/demo"},
	}
	cases := []struct {
		name       string
		handler    *widget.Handler
		dependency string
	}{
		{"no database", widget.New(nil, ai, defaultConfig, logger), "postgres"},
		{"nothing", widget.New(nil, nil, defaultConfig, logger), "postgres"},
		{"no ai-service", widget.New(db, nil, defaultConfig, logger), "ai-service"},
	}
	for _, tc := range cases {
		router := server.NewRouter(logger, tc.handler.Routes)
		for _, route := range routes {
			t.Run(tc.name+" "+route.method+" "+route.path, func(t *testing.T) {
				rep := do(t.Context(), t, router, route.method, route.path, askHeader(session.ID.String()), "")
				if rep.code != 503 || rep.errorCode() != "dependency_unavailable" ||
					rep.details()["dependency"] != tc.dependency || rep.errorObject()["retryable"] != false {
					t.Errorf("got %d %s", rep.code, rep.raw)
				}
			})
		}
	}
	t.Run("the token is checked before the ai-service", func(t *testing.T) {
		router := server.NewRouter(logger, widget.New(db, nil, defaultConfig, logger).Routes)
		rep := do(t.Context(), t, router, http.MethodGet, messages, nil, "")
		if rep.code != 401 {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
	})
}

func TestAuthorization(t *testing.T) {
	h := newHarness(t, defaultConfig)
	h.store.addSession("expired-token", true)
	other := h.store.addSession("other-token", false)
	own := h.messagesPath()
	theirs := "/api/v1/sessions/" + other.ID.String() + "/messages"
	const badPath = "/api/v1/sessions/nope/messages"
	cases := []struct {
		name   string
		path   string
		header http.Header
		status int
		code   string
	}{
		{"no header", own, nil, 401, "unauthenticated"},
		{"another scheme", own, http.Header{"Authorization": {"Basic " + testToken}}, 401, "unauthenticated"},
		{"scheme only", own, http.Header{"Authorization": {"Bearer"}}, 401, "unauthenticated"},
		{"empty token", own, http.Header{"Authorization": {"Bearer "}}, 401, "unauthenticated"},
		{
			"two headers", own, http.Header{"Authorization": {"Bearer " + testToken, "Bearer " + testToken}},
			401, "unauthenticated",
		},
		{"unknown token", own, bearer("nope"), 401, "unauthenticated"},
		{"expired", own, bearer("expired-token"), 401, "session_expired"},
		{"scheme in lower case", own, http.Header{"Authorization": {"bearer " + testToken}}, 200, ""},
		{"session of another token", theirs, bearer(testToken), 404, "not_found"},
		{"invalid session ID", badPath, bearer(testToken), 400, "invalid_request"},
		{
			"session ID without dashes", "/api/v1/sessions/" + strings.ReplaceAll(h.session.ID.String(), "-", "") +
				"/messages", bearer(testToken), 400, "invalid_request",
		},
		{
			"session ID in upper case", "/api/v1/sessions/" + strings.ToUpper(h.session.ID.String()) + "/messages",
			bearer(testToken), 200, "",
		},
		{"invalid message ID", own + "/nope", bearer(testToken), 400, "invalid_request"},
		{"missing token and bad path", badPath, nil, 401, "unauthenticated"},
		{"expired and bad path", badPath, bearer("expired-token"), 401, "session_expired"},
		{"bad message ID and other session", theirs + "/nope", bearer(testToken), 400, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := do(t.Context(), t, h.handler, http.MethodGet, tc.path, tc.header, "")
			if rep.code != tc.status || rep.errorCode() != tc.code {
				t.Errorf("got %d %s, want %d %q", rep.code, rep.raw, tc.status, tc.code)
			}
			challenge := rep.header.Get("WWW-Authenticate")
			if (tc.status == 401) != (challenge == "Bearer") {
				t.Errorf("WWW-Authenticate = %q with status %d", challenge, rep.code)
			}
		})
	}
	t.Run("missing token wins over a bad body", func(t *testing.T) {
		rep := do(t.Context(), t, h.handler, http.MethodPost, own, nil, "{")
		if rep.code != 401 {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
	})
	t.Run("another session wins over a bad body", func(t *testing.T) {
		rep := do(t.Context(), t, h.handler, http.MethodPost, theirs, askHeader("bad"), "{")
		if rep.code != 404 {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
	})
	t.Run("database error", func(t *testing.T) {
		h.store.fail["SessionByTokenHash"] = errors.New("boom")
		rep := h.get(own)
		if rep.code != 503 || rep.details()["dependency"] != "postgres" || rep.errorObject()["retryable"] != true {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
	})
}
