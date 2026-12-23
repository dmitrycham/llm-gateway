package documents_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// postKey is post with an Idempotency-Key; an empty key sends none.
func (h *harness) postKey(key string, parts ...part) reply {
	h.t.Helper()
	body, contentType := form(h.t, parts...)
	req := h.request(h.t.Context(), bytes.NewReader(body), contentType)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	return h.serve(req)
}

// logged counts the log records of the level with the message.
func (h *harness) logged(level, message string) int {
	h.t.Helper()
	n := 0
	for _, line := range strings.Split(h.logs.String(), "\n") {
		if strings.Contains(line, `"level":"`+level+`"`) && strings.Contains(line, `"msg":"`+message+`"`) {
			n++
		}
	}
	return n
}

func TestUploadWithoutKeyUsesNoKeyStore(t *testing.T) {
	h := newHarness(t, options{})
	rep := h.post(file("file", "a", "x"))
	if rep.code != http.StatusAccepted || len(h.audit.events) != 1 {
		t.Fatalf("got %d %s, %d events", rep.code, rep.raw, len(h.audit.events))
	}
	if got := h.audit.names(); got != nil {
		t.Errorf("key methods = %v, want none", got)
	}
}

func TestUploadWithKeyRuns(t *testing.T) {
	for name, content := range map[string]string{
		"a file in memory":           "content",
		"a file in a temporary file": strings.Repeat("0123456789abcdef", (2<<20)/16),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			h := newHarness(t, options{deadline: 2 * time.Minute})
			key := uuid.New()
			rep := h.postKey(key.String(), file("file", "a.txt", content), value("title", "Title"))

			if rep.code != http.StatusAccepted {
				t.Fatalf("got %d %.300s", rep.code, rep.raw)
			}
			// The whole file, after it was read for the hash.
			if len(h.ai.files) != 1 || h.ai.files[0] != content || h.ai.calls[0].Size != int64(len(content)) {
				t.Fatalf("%d calls of ai-service, want one with the whole file", len(h.ai.files))
			}
			if got := h.audit.names(); !slices.Equal(got, []string{"claim", "complete", "sweep"}) {
				t.Fatalf("calls = %v", got)
			}
			for _, call := range h.audit.calls {
				if call.ctxErr != nil || call.timeout <= 0 || call.timeout > 5*time.Second {
					t.Errorf("%s: context %v, timeout %s; want at most 5s", call.name, call.ctxErr, call.timeout)
				}
			}
			claim := h.audit.claims[0]
			keySum := sha256.Sum256([]byte(h.workspace.String() + key.String()))
			if claim.WorkspaceID != h.workspace || !bytes.Equal(claim.KeyHash, keySum[:]) || len(claim.RequestHash) != 32 {
				t.Errorf("claim = %+v", claim)
			}
			if claim.LockFor != 2*time.Minute+30*time.Second || claim.Lifetime != 24*time.Hour {
				t.Errorf("lease %s, lifetime %s", claim.LockFor, claim.Lifetime)
			}
			done := h.audit.completed[0]
			wantEvent := store.AuditEvent{
				WorkspaceID: h.workspace, ActorUserID: uuid.NullUUID{UUID: h.user, Valid: true},
				Action: "document.uploaded", TargetType: "document", TargetID: h.ai.result.DocumentID,
				RequestID: uuid.NullUUID{UUID: uuid.MustParse(rep.header.Get("X-Request-ID")), Valid: true},
			}
			if !reflect.DeepEqual(done.run, h.audit.runs[0]) || done.event != wantEvent {
				t.Errorf("completion = %+v, want event %+v", done, wantEvent)
			}
			if done.response.Status != http.StatusAccepted ||
				strings.TrimSpace(rep.raw) != strings.TrimSpace(string(done.response.Body)) {
				t.Errorf("stored %d %s, answered %s", done.response.Status, done.response.Body, rep.raw)
			}
			if len(h.audit.events) != 0 {
				t.Errorf("WriteAudit was called: %+v", h.audit.events)
			}
			lines := h.uploadLines()
			if len(lines) != 1 || lines[0]["replayed"] != nil || lines[0]["outcome"] != "accepted" {
				t.Errorf("log = %v", lines)
			}
			if n := entries(t, dir); n != 0 {
				t.Errorf("%d temporary files left", n)
			}
		})
	}
}

// A retry gets the bytes of the first answer, although jsonb does not keep the order of the fields.
func TestUploadReplaysAccepted(t *testing.T) {
	h := newHarness(t, options{})
	key := uuid.NewString()
	first := h.postKey(key, file("file", "a", "content"))
	if first.code != http.StatusAccepted {
		t.Fatalf("got %d %s", first.code, first.raw)
	}
	reordered := fmt.Sprintf(`{"job_id": "%s", "version_id": "%s", "document_id": "%s", "deduplicated": false}`,
		h.ai.result.JobID, h.ai.result.VersionID, h.ai.result.DocumentID)
	h.audit.claim = store.Claim{
		State:    store.ClaimStored,
		Response: store.StoredResponse{Status: http.StatusAccepted, Body: []byte(reordered)},
	}
	again := h.postKey(key, file("file", "a", "content"))

	if again.code != http.StatusAccepted || again.raw != first.raw {
		t.Errorf("retry = %d %q, want 202 %q", again.code, again.raw, first.raw)
	}
	if id := again.header.Get("X-Request-ID"); id == "" || id == first.header.Get("X-Request-ID") {
		t.Errorf("X-Request-ID = %q, want a new one", id)
	}
	if len(h.ai.calls) != 1 || len(h.audit.events) != 0 {
		t.Errorf("calls = %d, events = %d", len(h.ai.calls), len(h.audit.events))
	}
	// The retry only claims: no outcome and no removal of expired keys.
	if got := h.audit.names(); !slices.Equal(got, []string{"claim", "complete", "sweep", "claim"}) {
		t.Errorf("calls = %v", got)
	}
	lines := h.uploadLines()
	if len(lines) != 2 {
		t.Fatalf("log = %v", lines)
	}
	for field, want := range map[string]any{
		"level": "INFO", "outcome": "accepted", "replayed": true, "size_bytes": float64(7),
		"document_id": h.ai.result.DocumentID.String(), "version_id": h.ai.result.VersionID.String(),
		"job_id": h.ai.result.JobID.String(),
	} {
		if lines[1][field] != want {
			t.Errorf("log %s = %v, want %v", field, lines[1][field], want)
		}
	}
}

// The stored errors with details, as the database gives them back.
func TestUploadReplaysStoredError(t *testing.T) {
	cases := map[string]struct {
		status  int
		body    string
		code    string
		details map[string]any
	}{
		"413 with a limit": {
			413, `{"code": "file_too_large", "details": {"limit": "file"}}`,
			"file_too_large", map[string]any{"limit": "file"},
		},
		"422 with fields": {
			422, `{"code": "validation_failed", "details": {"fields": [{"path": "file", "reason": "r"}]}}`,
			"validation_failed", map[string]any{"fields": []any{map[string]any{"path": "file", "reason": "r"}}},
		},
		"500 without details": {500, `{"code": "internal_error"}`, "internal_error", nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			h.audit.claim = store.Claim{
				State:    store.ClaimStored,
				Response: store.StoredResponse{Status: tc.status, Body: []byte(tc.body)},
			}
			rep := h.postKey(uuid.NewString(), file("file", "a", "x"))
			if rep.code != tc.status || rep.errorCode() != tc.code || rep.errorObject()["retryable"] != false ||
				!reflect.DeepEqual(rep.details(), tc.details) {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if len(h.ai.calls) != 0 || len(h.audit.events) != 0 || !slices.Equal(h.audit.names(), []string{"claim"}) {
				t.Errorf("calls = %d, events = %d, key calls %v", len(h.ai.calls), len(h.audit.events), h.audit.names())
			}
			lines := h.uploadLines()
			if len(lines) != 1 || lines[0]["level"] != "INFO" || lines[0]["replayed"] != true {
				t.Errorf("log = %v", lines)
			}
		})
	}
}

func TestUploadUnreadableStoredAnswer(t *testing.T) {
	for name, status := range map[string]int{"accepted": http.StatusAccepted, "error": http.StatusNotFound} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			h.audit.claim = store.Claim{
				State:    store.ClaimStored,
				Response: store.StoredResponse{Status: status, Body: []byte(`STORED-MARKER`)},
			}
			rep := h.postKey(uuid.NewString(), file("file", "a", "x"))
			if rep.code != http.StatusInternalServerError || rep.errorCode() != "internal_error" || len(h.ai.calls) != 0 {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if strings.Contains(h.logs.String()+rep.raw, "STORED-MARKER") {
				t.Errorf("the stored answer is quoted: %s", h.logs.String())
			}
		})
	}
}

func TestUploadKeyInProgressOrReused(t *testing.T) {
	inProgress := func(left time.Duration) store.Claim {
		return store.Claim{State: store.ClaimInProgress, LockLeft: left}
	}
	cases := map[string]struct {
		claim      store.Claim
		status     int
		code       string
		retryable  bool
		retryAfter string
	}{
		"no time left":    {inProgress(0), 409, "request_in_progress", true, "1"},
		"200 ms left":     {inProgress(200 * time.Millisecond), 409, "request_in_progress", true, "1"},
		"2.1 s left":      {inProgress(2100 * time.Millisecond), 409, "request_in_progress", true, "3"},
		"exactly 5 s":     {inProgress(5 * time.Second), 409, "request_in_progress", true, "5"},
		"80 s left":       {inProgress(80 * time.Second), 409, "request_in_progress", true, "5"},
		"another request": {store.Claim{State: store.ClaimReused}, 422, "idempotency_key_reuse", false, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			h.audit.claim = tc.claim
			rep := h.postKey(uuid.NewString(), file("file", "a", "x"))
			if rep.code != tc.status || rep.errorCode() != tc.code || rep.errorObject()["retryable"] != tc.retryable {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if got := rep.header.Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			if len(h.ai.calls) != 0 || len(h.audit.events) != 0 || !slices.Equal(h.audit.names(), []string{"claim"}) {
				t.Errorf("calls = %d, events = %d, key calls %v", len(h.ai.calls), len(h.audit.events), h.audit.names())
			}
		})
	}
}

// hashes are the key hash and the request hash that one upload claims with.
func hashes(t *testing.T, h *harness, key string, parts ...part) (keyHash, requestHash string) {
	t.Helper()
	n := len(h.audit.claims)
	if rep := h.postKey(key, parts...); rep.code != http.StatusAccepted || len(h.audit.claims) != n+1 {
		t.Fatalf("got %d %s, %d claims", rep.code, rep.raw, len(h.audit.claims))
	}
	c := h.audit.claims[n]
	return hex.EncodeToString(c.KeyHash), hex.EncodeToString(c.RequestHash)
}

func TestUploadHashes(t *testing.T) {
	h := newHarness(t, options{})
	key, id := uuid.NewString(), uuid.NewString()
	f := file("file", "a.txt", "content")
	title, document := value("title", "T"), value("document_id", id)
	baseKey, base := hashes(t, h, key, f, title, document)

	cases := map[string]struct {
		parts []part
		same  bool
	}{
		"the same again":                {[]part{f, title, document}, true},
		"the fields in another order":   {[]part{document, title, f}, true},
		"another file name, same title": {[]part{file("file", "b.txt", "content"), title, document}, true},
		"document_id in upper case":     {[]part{f, title, value("document_id", strings.ToUpper(id))}, true},
		"another content":               {[]part{file("file", "a.txt", "content!"), title, document}, false},
		"another title":                 {[]part{f, value("title", "Other"), document}, false},
		"the file name as title":        {[]part{f, document}, false},
		"another document_id":           {[]part{f, title, value("document_id", uuid.NewString())}, false},
		"no document_id":                {[]part{f, title}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			keySum, got := hashes(t, h, key, tc.parts...)
			if keySum != baseKey {
				t.Error("the key hash depends on the request")
			}
			if (got == base) != tc.same {
				t.Errorf("request hash equal = %v, want %v", got == base, tc.same)
			}
		})
	}
	t.Run("a title and the same file name", func(t *testing.T) {
		_, sent := hashes(t, h, key, file("file", "other", "content"), value("title", "a.txt"))
		_, named := hashes(t, h, key, f)
		if sent != named {
			t.Error("the effective title does not count the same")
		}
	})
	t.Run("the case of the key", func(t *testing.T) {
		got, _ := hashes(t, h, strings.ToUpper(key), f)
		if got != baseKey {
			t.Error("the letter case of the key changes its hash")
		}
	})
	t.Run("another workspace", func(t *testing.T) {
		got, request := hashes(t, newHarness(t, options{}), key, f, title, document)
		if got == baseKey || request != base {
			t.Errorf("key hash equal %v, request hash equal %v", got == baseKey, request == base)
		}
	})
}

// The canonical form, written out: compact, the fields in this order, no HTML escaping and no
// newline at the end.
func TestUploadCanonicalRequest(t *testing.T) {
	const title, content = "a<b> & é", "content"
	id := uuid.New()
	contentSum := sha256.Sum256([]byte(content))
	cases := map[string]struct {
		extra      []part
		documentID string
	}{
		"without document_id": {nil, `null`},
		"with document_id":    {[]part{value("document_id", strings.ToUpper(id.String()))}, `"` + id.String() + `"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			canonical := `{"file_sha256":"` + hex.EncodeToString(contentSum[:]) + `","title":"` + title +
				`","document_id":` + tc.documentID + `}`
			want := sha256.Sum256([]byte(canonical))
			parts := append([]part{file("file", "a", content), value("title", title)}, tc.extra...)
			_, got := hashes(t, newHarness(t, options{}), uuid.NewString(), parts...)
			if got != hex.EncodeToString(want[:]) {
				t.Errorf("request hash = %s, want the hash of %s", got, canonical)
			}
		})
	}
}

// An error that is found before the claim is not stored.
func TestUploadWithKeyRefusedForm(t *testing.T) {
	for name, tc := range map[string]struct {
		parts  []part
		status int
	}{
		"invalid form":       {[]part{file("file", "a", "x"), value("other", "y")}, 422},
		"blank title":        {[]part{file("file", "a", "x"), value("title", " ")}, 422},
		"file over our size": {[]part{file("file", "a", strings.Repeat("x", maxBytes+1))}, 413},
		"body over our size": {[]part{file("file", "a", strings.Repeat("x", maxBytes+200<<10))}, 413},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			rep := h.postKey(uuid.NewString(), tc.parts...)
			if rep.code != tc.status || h.audit.names() != nil || len(h.ai.calls) != 0 {
				t.Errorf("got %d %.300s, key calls %v", rep.code, rep.raw, h.audit.names())
			}
		})
	}
}

func TestUploadKeyStoreFails(t *testing.T) {
	down := errors.New("store: down")
	postgres := map[string]any{"dependency": "postgres"}
	const notStored = "could not store the failure of an upload"
	cases := map[string]struct {
		claimErr, completeErr, failErr, aiErr error

		status     int
		code       string
		details    map[string]any
		retryAfter string
		level      string
		calls      []string
		notStored  int
	}{
		"claim": {
			claimErr: down, status: 503, code: "dependency_unavailable", details: postgres,
			level: "WARN", calls: []string{"claim"},
		},
		"complete": {
			completeErr: down, status: 503, code: "dependency_unavailable", details: postgres,
			level: "ERROR", calls: []string{"claim", "complete", "fail", "sweep"},
		},
		"complete and fail": {
			completeErr: down, failErr: down, status: 503, code: "dependency_unavailable", details: postgres,
			level: "ERROR", calls: []string{"claim", "complete", "fail", "sweep"}, notStored: 1,
		},
		"lease lost": {
			completeErr: store.ErrLeaseLost, status: 409, code: "request_in_progress", retryAfter: "1",
			level: "WARN", calls: []string{"claim", "complete", "sweep"},
		},
		"fail after a retryable error": {
			aiErr: aiservice.ErrUnavailable, failErr: down, status: 503, code: "dependency_unavailable",
			details: map[string]any{"dependency": "ai-service"},
			level:   "WARN", calls: []string{"claim", "fail", "sweep"}, notStored: 1,
		},
		"fail after a final error": {
			aiErr: &aiservice.Error{Status: 404, Code: "not_found"}, failErr: down, status: 404, code: "not_found",
			level: "INFO", calls: []string{"claim", "fail", "sweep"}, notStored: 1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			h.ai.err = tc.aiErr
			h.audit.claimErr, h.audit.completeErr, h.audit.failErr = tc.claimErr, tc.completeErr, tc.failErr
			rep := h.postKey(uuid.NewString(), file("file", "a", "x"))

			retryable := tc.status != http.StatusNotFound
			if rep.code != tc.status || rep.errorCode() != tc.code || rep.errorObject()["retryable"] != retryable ||
				!reflect.DeepEqual(rep.details(), tc.details) || rep.header.Get("Retry-After") != tc.retryAfter {
				t.Errorf("got %d %s, Retry-After %q", rep.code, rep.raw, rep.header.Get("Retry-After"))
			}
			if got := h.audit.names(); !slices.Equal(got, tc.calls) {
				t.Errorf("calls = %v, want %v", got, tc.calls)
			}
			if tc.claimErr != nil && len(h.ai.calls) != 0 {
				t.Error("ai-service was called without a claim")
			}
			if tc.completeErr != nil && len(h.audit.failed) > 0 && h.audit.failed[0].final != nil {
				t.Errorf("the key was not given back: %+v", h.audit.failed[0].final)
			}
			lines := h.uploadLines()
			if len(lines) != 1 || lines[0]["level"] != tc.level {
				t.Errorf("log = %v, want one %s line", lines, tc.level)
			}
			if n := h.logged("ERROR", notStored); n != tc.notStored {
				t.Errorf("%d lines %q, want %d", n, notStored, tc.notStored)
			}
			if len(h.audit.events) != 0 {
				t.Errorf("WriteAudit was called: %+v", h.audit.events)
			}
		})
	}
}

// The file is complete, so the outcome is stored also when the client has left.
func TestUploadWithKeyClientLeaves(t *testing.T) {
	for name, tc := range map[string]struct {
		aiErr error
		calls []string
	}{
		"success": {nil, []string{"claim", "complete", "sweep"}},
		"failure": {aiservice.ErrCanceled, []string{"claim", "fail", "sweep"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			h.ai.during, h.ai.err = leave, tc.aiErr
			body, contentType := form(t, file("file", "a", "x"))
			req := h.request(ctx, bytes.NewReader(body), contentType)
			req.Header.Set("Idempotency-Key", uuid.NewString())
			h.serve(req)
			if got := h.audit.names(); !slices.Equal(got, tc.calls) || h.ai.ctxErr != nil {
				t.Fatalf("calls = %v, context of ai-service %v", got, h.ai.ctxErr)
			}
			for _, call := range h.audit.calls {
				if call.ctxErr != nil || call.timeout <= 0 || call.timeout > 5*time.Second {
					t.Errorf("%s: context %v, timeout %s", call.name, call.ctxErr, call.timeout)
				}
			}
		})
	}
}

// The removal of expired keys changes no answer.
func TestUploadSweepFails(t *testing.T) {
	for name, tc := range map[string]struct {
		aiErr  error
		status int
	}{
		"success": {nil, http.StatusAccepted},
		"failure": {aiservice.ErrUnavailable, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			h.ai.err, h.audit.sweepErr = tc.aiErr, errors.New("store: down")
			rep := h.postKey(uuid.NewString(), file("file", "a", "x"))
			if rep.code != tc.status {
				t.Errorf("got %d %s, want %d", rep.code, rep.raw, tc.status)
			}
			if n := h.logged("WARN", "could not delete expired idempotency keys"); n != 1 {
				t.Errorf("%d warnings, want 1", n)
			}
		})
	}
}
