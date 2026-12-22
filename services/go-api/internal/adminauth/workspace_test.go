package adminauth_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/permission"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// readTracker records whether anything read the body.
type readTracker struct{ read bool }

func (r *readTracker) Read([]byte) (int, error) {
	r.read = true
	return 0, io.EOF
}

type workspaceHarness struct {
	*harness
	owned, edited uuid.UUID
	cookie, csrf  string
	// reached are the workspaces that the handler read from the context.
	reached []uuid.UUID
}

func newWorkspaceHarness(t *testing.T) *workspaceHarness {
	t.Helper()
	h := &workspaceHarness{harness: newHarness(t, ""), owned: uuid.New(), edited: uuid.New()}
	h.user.memberships = []store.Membership{
		{WorkspaceID: h.owned, Name: "a", Role: "owner"},
		{WorkspaceID: h.edited, Name: "b", Role: "editor"},
	}
	next := func(w http.ResponseWriter, r *http.Request) {
		id, ok := adminauth.WorkspaceFromContext(r.Context())
		if !ok {
			t.Error("the handler has no workspace in its context")
		}
		h.reached = append(h.reached, id)
		w.WriteHeader(http.StatusNoContent)
	}
	routes := func(r chi.Router) {
		for name, p := range map[string]permission.Permission{
			"upload": permission.UploadDocuments, "delete": permission.DeleteDocuments,
		} {
			r.With(h.admin.RequireSession, h.admin.RequireCSRF, h.admin.RequireWorkspace(p)).
				Post("/w/{workspace_id}/"+name, next)
		}
	}
	h.handler = server.NewRouter(slog.New(slog.DiscardHandler), h.admin.Routes, routes)
	h.cookie, h.csrf = h.mustLogin()
	return h
}

// post returns the answer and whether the body was read.
func (h *workspaceHarness) post(path, cookie, csrf string) (reply, bool) {
	h.t.Helper()
	body := &readTracker{}
	req := httptest.NewRequestWithContext(h.t.Context(), http.MethodPost, path, body)
	if cookie != "" {
		req.Header.Set("Cookie", "admin_session="+cookie)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	out := reply{code: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if out.raw != "" {
		if err := json.Unmarshal(rec.Body.Bytes(), &out.body); err != nil {
			h.t.Errorf("body %q is not JSON: %v", out.raw, err)
		}
	}
	return out, body.read
}

func TestRequireWorkspace(t *testing.T) {
	owned := func(h *workspaceHarness) string { return h.owned.String() }
	edited := func(h *workspaceHarness) string { return h.edited.String() }
	cases := []struct {
		name   string
		id     func(h *workspaceHarness) string
		route  string
		status int
		code   string
	}{
		{"owner", owned, "upload", 204, ""},
		{"editor", edited, "upload", 204, ""},
		{"upper-case ID", func(h *workspaceHarness) string { return strings.ToUpper(owned(h)) }, "upload", 204, ""},
		{"owner on an owner permission", owned, "delete", 204, ""},
		{"editor on an owner permission", edited, "delete", 403, "forbidden"},
		{"unknown workspace", func(*workspaceHarness) string { return uuid.NewString() }, "upload", 404, "not_found"},
		{"nil UUID", func(*workspaceHarness) string { return uuid.Nil.String() }, "upload", 404, "not_found"},
		{"not a UUID", func(*workspaceHarness) string { return "nope" }, "upload", 400, "invalid_request"},
		{
			"without hyphens",
			func(h *workspaceHarness) string { return strings.ReplaceAll(owned(h), "-", "") }, "upload",
			400, "invalid_request",
		},
		{"in braces", func(h *workspaceHarness) string { return "{" + owned(h) + "}" }, "upload", 400, "invalid_request"},
		{"URN", func(h *workspaceHarness) string { return "urn:uuid:" + owned(h) }, "upload", 400, "invalid_request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newWorkspaceHarness(t)
			id := tc.id(h)
			rep, read := h.post("/w/"+id+"/"+tc.route, h.cookie, h.csrf)
			if rep.code != tc.status || rep.errorCode() != tc.code {
				t.Fatalf("got %d %s, want %d %q", rep.code, rep.raw, tc.status, tc.code)
			}
			if read {
				t.Error("the body was read")
			}
			if tc.status == http.StatusNoContent {
				if len(h.reached) != 1 || h.reached[0] != uuid.MustParse(id) {
					t.Errorf("handler saw %v, want %s", h.reached, id)
				}
				return
			}
			if len(h.reached) != 0 {
				t.Error("the handler was reached")
			}
			if tc.status == http.StatusBadRequest && rep.details()["parameter"] != "workspace_id" {
				t.Errorf("details = %v", rep.details())
			}
			if tc.status == http.StatusForbidden && rep.errorObject()["message"] != "Your role does not allow this operation" {
				t.Errorf("message = %v", rep.errorObject()["message"])
			}
		})
	}
}

// A removed member loses access with the next request: the memberships are not cached.
func TestRequireWorkspaceAfterTheMembershipEnds(t *testing.T) {
	h := newWorkspaceHarness(t)
	for hash, session := range h.store.sessions {
		session.Memberships = []store.Membership{}
		h.store.sessions[hash] = session
	}
	if rep, _ := h.post("/w/"+h.owned.String()+"/upload", h.cookie, h.csrf); rep.code != http.StatusNotFound {
		t.Errorf("got %d %s, want 404", rep.code, rep.raw)
	}
}

// Without the earlier middleware there is no session, and the check refuses.
func TestRequireWorkspaceWithoutSession(t *testing.T) {
	h := newHarness(t, "")
	guarded := h.admin.RequireWorkspace(permission.ViewDocuments)(http.HandlerFunc(
		func(http.ResponseWriter, *http.Request) { t.Error("reached") }))
	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
}

// Session, then CSRF, then the form of the ID, then the membership.
func TestRequireWorkspaceOrder(t *testing.T) {
	h := newWorkspaceHarness(t)
	foreign := uuid.NewString()
	cases := []struct {
		name, id, cookie, csrf string
		status                 int
		code                   string
	}{
		{"no session over no token", "nope", "", "", 401, "unauthenticated"},
		{"no session with a foreign workspace", foreign, "", h.csrf, 401, "unauthenticated"},
		{"no token over a bad ID", "nope", h.cookie, "", 403, "csrf_failed"},
		{"wrong token over a foreign workspace", foreign, h.cookie, "wrong", 403, "csrf_failed"},
		{"bad ID", "nope", h.cookie, h.csrf, 400, "invalid_request"},
		{"foreign workspace", foreign, h.cookie, h.csrf, 404, "not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, read := h.post("/w/"+tc.id+"/delete", tc.cookie, tc.csrf)
			if rep.code != tc.status || rep.errorCode() != tc.code || read {
				t.Errorf("got %d %s (body read: %v), want %d %s", rep.code, rep.raw, read, tc.status, tc.code)
			}
		})
	}
	if len(h.reached) != 0 {
		t.Error("the handler was reached")
	}
}
