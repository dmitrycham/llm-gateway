package documents_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

func TestUploadAccepted(t *testing.T) {
	cases := []struct {
		role         string
		deduplicated bool
	}{
		{store.RoleOwner, false},
		{store.RoleOwner, true},
		{store.RoleEditor, false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s deduplicated %v", tc.role, tc.deduplicated), func(t *testing.T) {
			h := newHarness(t, options{role: tc.role})
			h.ai.result.Deduplicated = tc.deduplicated
			started := time.Now()
			rep := h.post(file("file", "a.txt", "content"), value("title", "Title"))

			want := map[string]any{
				"document_id": h.ai.result.DocumentID.String(), "version_id": h.ai.result.VersionID.String(),
				"job_id": h.ai.result.JobID.String(), "deduplicated": tc.deduplicated,
			}
			if rep.code != http.StatusAccepted || !reflect.DeepEqual(rep.body, want) {
				t.Fatalf("got %d %s, want 202 %v", rep.code, rep.raw, want)
			}
			if rep.header.Get("Cache-Control") != "no-store" || rep.header.Get("Content-Type") != "application/json" {
				t.Errorf("headers = %v", rep.header)
			}
			requestID := rep.header.Get("X-Request-ID")
			if len(h.ai.calls) != 1 {
				t.Fatalf("%d calls", len(h.ai.calls))
			}
			call := h.ai.calls[0]
			if call.WorkspaceID != h.workspace || call.RequestID != requestID || call.Title != "Title" ||
				call.DocumentID.Valid || call.Size != 7 || h.ai.files[0] != "content" {
				t.Errorf("call = %+v, file %q", call, h.ai.files[0])
			}
			if d := h.ai.deadline.Sub(started); d < 55*time.Second || d > 65*time.Second {
				t.Errorf("deadline after %s, want the upload deadline", d)
			}
			wantEvent := store.AuditEvent{
				WorkspaceID: h.workspace, ActorUserID: uuid.NullUUID{UUID: h.user, Valid: true},
				Action: "document.uploaded", TargetType: "document", TargetID: h.ai.result.DocumentID,
				RequestID: uuid.NullUUID{UUID: uuid.MustParse(requestID), Valid: true},
			}
			if len(h.audit.events) != 1 || h.audit.events[0] != wantEvent {
				t.Errorf("audit = %+v, want %+v", h.audit.events, wantEvent)
			}
			if h.audit.timeout <= 0 || h.audit.timeout > 5*time.Second {
				t.Errorf("audit timeout = %s, want at most 5s", h.audit.timeout)
			}
			lines := h.uploadLines()
			if len(lines) != 1 {
				t.Fatalf("%d upload lines", len(lines))
			}
			for key, wantValue := range map[string]any{
				"level": "INFO", "outcome": "accepted", "user_id": h.user.String(), "request_id": requestID,
				"workspace_id": h.workspace.String(), "document_id": h.ai.result.DocumentID.String(),
				"version_id": h.ai.result.VersionID.String(), "job_id": h.ai.result.JobID.String(),
				"size_bytes": float64(7), "deduplicated": tc.deduplicated,
			} {
				if lines[0][key] != wantValue {
					t.Errorf("log %s = %v, want %v", key, lines[0][key], wantValue)
				}
			}
			if _, ok := lines[0]["latency_ms"]; !ok {
				t.Error("log lacks latency_ms")
			}
		})
	}
}

func TestUploadTitleAndFields(t *testing.T) {
	long := strings.Repeat("é", 200)
	id := uuid.NewString()
	f := func(name string) part { return file("file", name, "x") }
	cases := []struct {
		name  string
		parts []part
		title string // of an accepted upload
		field string // else the path of the 422
	}{
		{"given", []part{f("a.txt"), value("title", "Given")}, "Given", ""},
		{"given before the file", []part{value("title", "Given"), f("a.txt")}, "Given", ""},
		{"200 code points", []part{f("a.txt"), value("title", long)}, long, ""},
		{"201 code points", []part{f("a.txt"), value("title", long+"é")}, "", "title"},
		{"the file name", []part{f("notes.md")}, "notes.md", ""},
		{"a path with slashes", []part{f("/home/u/notes.md")}, "notes.md", ""},
		{"a Windows path", []part{f(`C:\Users\u\notes.md`)}, "notes.md", ""},
		{"a long file name is cut", []part{f(long + "tail")}, long, ""},
		{"a title wins over a blank file name", []part{f("   "), value("title", "T")}, "T", ""},
		{"blank file name", []part{f("   ")}, "", "title"},
		{"file name ending in a backslash", []part{f(`dir\`)}, "", "title"},
		{"empty title", []part{f("a.txt"), value("title", "")}, "", "title"},
		{"blank title", []part{f("a.txt"), value("title", " \t\u00a0\u3000")}, "", "title"},
		{"blank for Python only", []part{f("a.txt"), value("title", "\x1c\x1f")}, "", "title"},
		{"NUL", []part{f("a.txt"), value("title", "a\x00b")}, "", "title"},
		{"invalid UTF-8", []part{f("a.txt"), value("title", "a\xffb")}, "", "title"},
		{"two titles", []part{f("a.txt"), value("title", "a"), value("title", "b")}, "", "title"},
		{"title as a file", []part{f("a.txt"), file("title", "t.txt", "T")}, "", "title"},
		{"no file", []part{value("title", "T")}, "", "file"},
		{"two files", []part{f("a.txt"), f("b.txt")}, "", "file"},
		{"file as a value", []part{value("file", "x")}, "", "file"},
		{"a file and a file value", []part{f("a.txt"), value("file", "x")}, "", "file"},
		{"a file in another field", []part{file("attachment", "a.txt", "x")}, "", "file"},
		{"an extra file in another field", []part{f("a.txt"), file("SECRETFIELD", "a.txt", "x")}, "", "$"},
		{"an unknown value", []part{f("a.txt"), value("SECRETFIELD", "v")}, "", "$"},
		{"a field name in upper case", []part{f("a.txt"), value("Title", "v")}, "", "$"},
		{"document_id not a UUID", []part{f("a.txt"), value("document_id", "nope")}, "", "document_id"},
		{
			"document_id without hyphens",
			[]part{f("a.txt"), value("document_id", strings.ReplaceAll(id, "-", ""))}, "", "document_id",
		},
		{"document_id empty", []part{f("a.txt"), value("document_id", "")}, "", "document_id"},
		{"document_id twice", []part{f("a.txt"), value("document_id", id), value("document_id", id)}, "", "document_id"},
		{"document_id as a file", []part{f("a.txt"), file("document_id", "d", id)}, "", "document_id"},
		{
			"document_id as value and file",
			[]part{f("a.txt"), value("document_id", id), file("document_id", "d", "x")}, "", "document_id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, options{})
			rep := h.post(tc.parts...)
			if tc.field == "" {
				if rep.code != http.StatusAccepted || len(h.ai.calls) != 1 || h.ai.calls[0].Title != tc.title {
					t.Fatalf("got %d %s, calls %+v; want title %q", rep.code, rep.raw, h.ai.calls, tc.title)
				}
				return
			}
			if rep.code != http.StatusUnprocessableEntity || rep.errorCode() != "validation_failed" ||
				!slices.Contains(rep.fieldPaths(), tc.field) {
				t.Fatalf("got %d %s, want 422 on %q", rep.code, rep.raw, tc.field)
			}
			if strings.Contains(rep.raw, "SECRETFIELD") {
				t.Errorf("the answer repeats the unknown name: %s", rep.raw)
			}
			if len(h.ai.calls) != 0 || len(h.audit.events) != 0 {
				t.Errorf("calls = %d, audit = %d; want none", len(h.ai.calls), len(h.audit.events))
			}
		})
	}
}

// All broken fields are reported together.
func TestUploadReportsAllFields(t *testing.T) {
	h := newHarness(t, options{})
	rep := h.post(value("title", " "), value("document_id", "x"), value("other", "y"))
	if want := []string{"file", "title", "document_id", "$"}; !slices.Equal(rep.fieldPaths(), want) {
		t.Errorf("fields = %v in %s, want %v", rep.fieldPaths(), rep.raw, want)
	}
}

func TestUploadDocumentID(t *testing.T) {
	id := uuid.New()
	for name, given := range map[string]string{"lower case": id.String(), "upper case": strings.ToUpper(id.String())} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			rep := h.post(value("document_id", given), file("file", "a", "x"))
			if rep.code != http.StatusAccepted || h.ai.calls[0].DocumentID != (uuid.NullUUID{UUID: id, Valid: true}) {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
		})
	}
}

func TestUploadBody(t *testing.T) {
	whole, contentType := form(t, file("file", "a.txt", "content"))
	over := strings.Repeat("x", maxBytes+200<<10)
	bigHeader, bigHeaderType := form(t, file("file", over, "x"))
	bigValue, bigValueType := form(t, file("file", "a", "x"), value("title", over))
	bigFile, bigFileType := form(t, file("file", "a", over))
	manyParts := make([]part, 1100)
	for i := range manyParts {
		manyParts[i] = value("title", "t")
	}
	many, manyType := form(t, manyParts...)
	preamble := append(bytes.Repeat([]byte("preamble\r\n"), len(over)/10), whole...)

	cases := []struct {
		name        string
		contentType string
		body        []byte
		status      int
	}{
		{"no content type", "", whole, 400},
		{"JSON", "application/json", []byte(`{}`), 400},
		{"urlencoded", "application/x-www-form-urlencoded", []byte(`title=a`), 400},
		{"multipart/mixed", strings.Replace(contentType, "form-data", "mixed", 1), whole, 400},
		{"no boundary", "multipart/form-data", whole, 400},
		{"empty boundary", "multipart/form-data; boundary=", whole, 400},
		{"empty body", contentType, nil, 400},
		{"cut in the file", contentType, whole[:len(whole)-50], 400},
		{"without the closing boundary", contentType, whole[:len(whole)-4], 400},
		{"not the boundary", contentType, []byte("garbage"), 400},
		{"a file over the body limit", bigFileType, bigFile, 413},
		{"a value over the body limit", bigValueType, bigValue, 413},
		{"a preamble over the body limit", contentType, preamble, 413},
		{"a part header over the limit", bigHeaderType, bigHeader, 413},
		{"too many parts", manyType, many, 413},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, options{})
			rep := h.serve(h.request(t.Context(), bytes.NewReader(tc.body), tc.contentType))
			if rep.code != tc.status {
				t.Fatalf("got %d %.300s, want %d", rep.code, rep.raw, tc.status)
			}
			switch tc.status {
			case http.StatusBadRequest:
				if rep.errorCode() != "invalid_request" || rep.details()["parameter"] != "body" {
					t.Errorf("got %s", rep.raw)
				}
			case http.StatusRequestEntityTooLarge:
				want := map[string]any{"limit": "file", "max_bytes": float64(maxBytes)}
				if rep.errorCode() != "file_too_large" || !reflect.DeepEqual(rep.details(), want) {
					t.Errorf("got %s", rep.raw)
				}
			}
			if len(h.ai.calls) != 0 || len(h.audit.events) != 0 {
				t.Error("ai-service was called or an event written")
			}
		})
	}
}

// failingBody gives the start of a form and then the error of a stalled or gone client.
type failingBody struct{ start io.Reader }

func (f failingBody) Read(p []byte) (int, error) {
	n, err := f.start.Read(p)
	if errors.Is(err, io.EOF) {
		return n, os.ErrDeadlineExceeded
	}
	return n, err //nolint:wrapcheck // a test
}

func TestUploadStalledClient(t *testing.T) {
	h := newHarness(t, options{})
	body, contentType := form(t, file("file", "a", "content"))
	rep := h.serve(h.request(t.Context(), failingBody{bytes.NewReader(body[:len(body)-20])}, contentType))
	if rep.code != http.StatusBadRequest || rep.errorCode() != "invalid_request" || len(h.ai.calls) != 0 {
		t.Errorf("got %d %s", rep.code, rep.raw)
	}
}

func TestUploadFileSizeLimit(t *testing.T) {
	for name, tc := range map[string]struct{ size, status int }{
		"empty, for ai-service to refuse": {0, 202},
		"exactly the maximum":             {maxBytes, 202},
		"one byte more":                   {maxBytes + 1, 413},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{})
			rep := h.post(file("file", "a", strings.Repeat("x", tc.size)))
			if rep.code != tc.status {
				t.Fatalf("got %d %.300s, want %d", rep.code, rep.raw, tc.status)
			}
			if tc.status == http.StatusAccepted {
				if len(h.ai.files[0]) != tc.size || h.ai.calls[0].Size != int64(tc.size) {
					t.Errorf("sent %d bytes, size %d", len(h.ai.files[0]), h.ai.calls[0].Size)
				}
				return
			}
			if rep.details()["max_bytes"] != float64(maxBytes) || len(h.ai.calls) != 0 {
				t.Errorf("got %s, %d calls", rep.raw, len(h.ai.calls))
			}
		})
	}
}

func entries(t *testing.T, dir string) int {
	t.Helper()
	found, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(found)
}

// A file over 1 MiB goes through a temporary file, which is removed after every outcome.
func TestUploadRemovesTemporaryFiles(t *testing.T) {
	large := strings.Repeat("0123456789abcdef", (2<<20)/16)
	cases := map[string]struct {
		aiErr, auditErr error
		extra           []part
		status          int
	}{
		"success":          {status: 202},
		"ai-service fails": {aiErr: aiservice.ErrUnavailable, status: 503},
		"audit fails":      {auditErr: errors.New("down"), status: 503},
		"invalid form":     {extra: []part{value("other", "x")}, status: 422},
		"body too large":   {extra: []part{value("title", strings.Repeat("t", 4<<20))}, status: 413},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			h := newHarness(t, options{})
			h.ai.err, h.audit.err = tc.aiErr, tc.auditErr
			during := 0
			h.ai.during = func() { during = entries(t, dir) }
			rep := h.post(append([]part{file("file", "a", large)}, tc.extra...)...)
			if rep.code != tc.status {
				t.Fatalf("got %d %.300s, want %d", rep.code, rep.raw, tc.status)
			}
			if len(h.ai.calls) > 0 && (during == 0 || h.ai.files[0] != large) {
				t.Errorf("%d temporary files during the call; file of %d bytes", during, len(h.ai.files[0]))
			}
			if n := entries(t, dir); n != 0 {
				t.Errorf("%d temporary files left", n)
			}
		})
	}
}

func TestUploadWithoutTemporaryDirectory(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir()+"/SECRETPATH")
	h := newHarness(t, options{})
	rep := h.post(file("file", "a", strings.Repeat("x", 2<<20)))
	if rep.code != http.StatusInternalServerError || rep.errorCode() != "internal_error" || len(h.ai.calls) != 0 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	lines := h.uploadLines()
	if len(lines) != 1 || lines[0]["level"] != "ERROR" || lines[0]["error"] == nil {
		t.Fatalf("log = %v", lines)
	}
	if strings.Contains(h.logs.String(), "SECRETPATH") {
		t.Errorf("the log holds the path: %s", h.logs.String())
	}
}

func TestUploadAIServiceErrors(t *testing.T) {
	seven := 7
	aiErr := func(status int, code string) error { return &aiservice.Error{Status: status, Code: code} }
	unavailable := map[string]any{"dependency": "ai-service"}
	cases := map[string]struct {
		err        error
		status     int
		code       string
		retryable  bool
		details    map[string]any
		retryAfter string
		level      string
	}{
		"unknown document": {aiErr(404, "not_found"), 404, "not_found", false, nil, "", "INFO"},
		"too large": {
			aiErr(413, "file_too_large"), 413, "file_too_large", false, map[string]any{"limit": "file"}, "", "INFO",
		},
		"file type": {aiErr(422, "unsupported_file_type"), 422, "unsupported_file_type", false, nil, "", "INFO"},
		"too many jobs": {
			&aiservice.Error{Status: 429, Code: "too_many_jobs", RetryAfter: &seven},
			429, "too_many_jobs", true, nil, "7", "INFO",
		},
		"jobs without Retry-After": {aiErr(429, "too_many_jobs"), 429, "too_many_jobs", true, nil, "", "INFO"},
		"503":                      {aiErr(503, "dependency_unavailable"), 503, "dependency_unavailable", true, unavailable, "", "WARN"},
		"503 without a code":       {aiErr(503, ""), 503, "dependency_unavailable", true, unavailable, "", "WARN"},
		"504":                      {aiErr(504, "timeout"), 503, "dependency_unavailable", true, unavailable, "", "WARN"},
		"deadline":                 {aiservice.ErrDeadline, 503, "dependency_unavailable", true, unavailable, "", "WARN"},
		"canceled":                 {aiservice.ErrCanceled, 503, "dependency_unavailable", true, unavailable, "", "WARN"},
		"no connection": {
			fmt.Errorf("%w: refused", aiservice.ErrUnavailable),
			503, "dependency_unavailable", true, unavailable, "", "WARN",
		},
		"wrong token":        {aiErr(401, "unauthenticated"), 500, "internal_error", false, nil, "", "ERROR"},
		"bad request":        {aiErr(400, "invalid_request"), 500, "internal_error", false, nil, "", "ERROR"},
		"500":                {aiErr(500, "internal_error"), 500, "internal_error", false, nil, "", "ERROR"},
		"502 with a code":    {aiErr(502, "provider_error"), 500, "internal_error", false, nil, "", "ERROR"},
		"404 without a code": {aiErr(404, ""), 500, "internal_error", false, nil, "", "ERROR"},
		"other 429":          {aiErr(429, "rate_limited"), 500, "internal_error", false, nil, "", "ERROR"},
		"other error":        {errors.New("boom"), 500, "internal_error", false, nil, "", "ERROR"},
	}
	for name, tc := range cases {
		for _, keyed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s keyed %v", name, keyed), func(t *testing.T) {
				h := newHarness(t, options{})
				h.ai.err = tc.err
				key := ""
				if keyed {
					key = uuid.NewString()
				}
				rep := h.postKey(key, file("file", "a", "x"))
				if rep.code != tc.status || rep.errorCode() != tc.code || rep.errorObject()["retryable"] != tc.retryable {
					t.Fatalf("got %d %s, want %d %s retryable %v", rep.code, rep.raw, tc.status, tc.code, tc.retryable)
				}
				if !reflect.DeepEqual(rep.details(), tc.details) {
					t.Errorf("details = %v, want %v", rep.details(), tc.details)
				}
				if got := rep.header.Get("Retry-After"); got != tc.retryAfter {
					t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
				}
				if len(h.ai.calls) != 1 || len(h.audit.events) != 0 {
					t.Errorf("calls = %d, events = %d; want 1, 0", len(h.ai.calls), len(h.audit.events))
				}
				lines := h.uploadLines()
				if len(lines) != 1 || lines[0]["level"] != tc.level || lines[0]["outcome"] != tc.code ||
					lines[0]["size_bytes"] != float64(1) || lines[0]["document_id"] != nil {
					t.Errorf("log = %v, want one %s line", lines, tc.level)
				}
				if !keyed {
					if got := h.audit.names(); got != nil {
						t.Errorf("key methods without a key: %v", got)
					}
					return
				}
				checkStoredFailure(t, h, key, rep, tc.retryable)
			})
		}
	}
}

// checkStoredFailure checks what a failed run stored under its key. A final error is then replayed,
// which has to give the same status, code and details.
func checkStoredFailure(t *testing.T, h *harness, key string, first reply, retryable bool) {
	t.Helper()
	if got := h.audit.names(); !slices.Equal(got, []string{"claim", "fail", "sweep"}) {
		t.Fatalf("calls = %v", got)
	}
	stored := h.audit.failed[0]
	if !reflect.DeepEqual(stored.run, h.audit.runs[0]) {
		t.Errorf("run = %+v, want %+v", stored.run, h.audit.runs[0])
	}
	if retryable {
		if stored.final != nil {
			t.Errorf("a retryable error was stored as final: %d %s", stored.final.Status, stored.final.Body)
		}
		return
	}
	if stored.final == nil || stored.final.Status != first.code {
		t.Fatalf("final = %+v, want status %d", stored.final, first.code)
	}
	var body map[string]any
	if err := json.Unmarshal(stored.final.Body, &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"code": first.errorCode()}
	if first.details() != nil {
		want["details"] = first.details()
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("stored %s, want %v", stored.final.Body, want)
	}

	h.audit.claim = store.Claim{State: store.ClaimStored, Response: *stored.final}
	again := h.postKey(key, file("file", "a", "x"))
	if again.code != first.code || again.errorCode() != first.errorCode() ||
		again.errorObject()["retryable"] != false || !reflect.DeepEqual(again.details(), first.details()) {
		t.Errorf("replay = %d %s, want %d %s", again.code, again.raw, first.code, first.raw)
	}
	if len(h.ai.calls) != 1 || len(h.audit.failed) != 1 {
		t.Errorf("the replay ran: %d calls, %d failures", len(h.ai.calls), len(h.audit.failed))
	}
	lines := h.uploadLines()
	if len(lines) != 2 || lines[1]["level"] != "INFO" || lines[1]["replayed"] != true ||
		lines[1]["outcome"] != first.errorCode() || lines[0]["replayed"] != nil {
		t.Errorf("log = %v, want an INFO line with replayed", lines)
	}
}

// ai-service says validation_failed for a file without text, the one case that is left.
func TestUploadFileWithoutText(t *testing.T) {
	h := newHarness(t, options{})
	h.ai.err = &aiservice.Error{Status: 422, Code: "validation_failed"}
	rep := h.post(file("file", "a", " "))
	want := map[string]any{"fields": []any{
		map[string]any{"path": "file", "reason": "must be a text file that is not empty"},
	}}
	if rep.code != 422 || rep.errorCode() != "validation_failed" || !reflect.DeepEqual(rep.details(), want) {
		t.Errorf("got %d %s", rep.code, rep.raw)
	}
}

// The real client against an ai-service that does not answer: the upload deadline ends the call,
// which is made once.
func TestUploadSlowAIService(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	client := aiClient(t, func(_ http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		<-release
	})
	t.Cleanup(func() { close(release) })
	h := newHarness(t, options{ai: client, deadline: 300 * time.Millisecond})
	rep := h.post(file("file", "a", "x"))
	if rep.code != 503 || rep.errorCode() != "dependency_unavailable" || rep.details()["dependency"] != "ai-service" {
		t.Errorf("got %d %s", rep.code, rep.raw)
	}
	if calls.Load() != 1 || len(h.audit.events) != 0 {
		t.Errorf("calls = %d, events = %d", calls.Load(), len(h.audit.events))
	}
}

func TestUploadClientLeaves(t *testing.T) {
	h := newHarness(t, options{})
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	h.ai.during = leave
	body, contentType := form(t, file("file", "a", "x"))
	rep := h.serve(h.request(ctx, bytes.NewReader(body), contentType))
	if rep.code != http.StatusAccepted || h.ai.ctxErr != nil || h.ai.deadline.IsZero() {
		t.Errorf("got %d %s, context of the call: %v, deadline %v", rep.code, rep.raw, h.ai.ctxErr, h.ai.deadline)
	}
	if len(h.audit.events) != 1 || h.audit.ctxErr != nil || h.audit.timeout <= 0 {
		t.Errorf("events = %d, context of the write: %v", len(h.audit.events), h.audit.ctxErr)
	}
}

func TestUploadAuditFails(t *testing.T) {
	h := newHarness(t, options{})
	h.audit.err = errors.New("store: down")
	rep := h.post(file("file", "a", "x"))
	if rep.code != 503 || rep.errorCode() != "dependency_unavailable" || rep.errorObject()["retryable"] != true ||
		!reflect.DeepEqual(rep.details(), map[string]any{"dependency": "postgres"}) {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	lines := h.uploadLines()
	if len(lines) != 1 || lines[0]["level"] != "ERROR" || lines[0]["document_id"] != h.ai.result.DocumentID.String() ||
		lines[0]["job_id"] != h.ai.result.JobID.String() || lines[0]["user_id"] != h.user.String() {
		t.Errorf("log = %v", lines)
	}

	// The retry gets the same IDs from ai-service and writes the row.
	h.audit.err = nil
	h.ai.result.Deduplicated = true
	if rep := h.post(file("file", "a", "x")); rep.code != http.StatusAccepted || len(h.audit.events) != 1 {
		t.Errorf("retry: %d %s, %d events", rep.code, rep.raw, len(h.audit.events))
	}
}

type readTracker struct{ read bool }

func (r *readTracker) Read([]byte) (int, error) {
	r.read = true
	return 0, io.EOF
}

func TestUploadRefusedBeforeTheBody(t *testing.T) {
	setKey := func(key string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Idempotency-Key", key) }
	}
	setPath := func(workspace string) func(*http.Request) {
		return func(r *http.Request) { r.URL.Path = "/api/v1/workspaces/" + workspace + "/documents" }
	}
	keyDetails := map[string]any{"header": "Idempotency-Key"}
	cases := map[string]struct {
		noAI      bool
		change    func(r *http.Request)
		status    int
		code      string
		retryable bool
		details   map[string]any
	}{
		"empty idempotency key": {
			change: setKey(""), status: 400, code: "invalid_request", details: keyDetails,
		},
		"key that is not a UUID": {
			change: setKey("not-a-uuid"), status: 400, code: "invalid_request", details: keyDetails,
		},
		"key of 36 characters that is not a UUID": {
			change: setKey(strings.Repeat("z", 36)), status: 400, code: "invalid_request", details: keyDetails,
		},
		"key in braces": {
			change: setKey("{" + uuid.NewString() + "}"), status: 400, code: "invalid_request", details: keyDetails,
		},
		"key without hyphens": {
			change: setKey(strings.ReplaceAll(uuid.NewString(), "-", "")),
			status: 400, code: "invalid_request", details: keyDetails,
		},
		"key as a URN": {
			change: setKey("urn:uuid:" + uuid.NewString()), status: 400, code: "invalid_request", details: keyDetails,
		},
		"two keys": {
			change: func(r *http.Request) {
				r.Header.Add("Idempotency-Key", uuid.NewString())
				r.Header.Add("Idempotency-Key", uuid.NewString())
			},
			status: 400, code: "invalid_request", details: keyDetails,
		},
		"valid key without ai-service": {
			noAI: true, change: setKey(uuid.NewString()), status: 503, code: "dependency_unavailable",
			details: map[string]any{"dependency": "ai-service"},
		},
		"no ai-service": {
			noAI: true, status: 503, code: "dependency_unavailable", details: map[string]any{"dependency": "ai-service"},
		},
		"no session": {
			noAI: true, change: func(r *http.Request) { r.Header.Del("Cookie") }, status: 401, code: "unauthenticated",
		},
		"no token": {
			noAI: true, change: func(r *http.Request) { r.Header.Del("X-CSRF-Token") }, status: 403, code: "csrf_failed",
		},
		"foreign origin": {
			change: func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
			status: 403, code: "origin_not_allowed",
		},
		"foreign workspace": {noAI: true, change: setPath(uuid.NewString()), status: 404, code: "not_found"},
		"malformed workspace": {
			change: setPath("nope"), status: 400, code: "invalid_request",
			details: map[string]any{"parameter": "workspace_id"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, options{noAI: tc.noAI})
			body := &readTracker{}
			req := h.request(t.Context(), body, "multipart/form-data; boundary=b")
			if tc.change != nil {
				tc.change(req)
			}
			rep := h.serve(req)
			if rep.code != tc.status || rep.errorCode() != tc.code || !reflect.DeepEqual(rep.details(), tc.details) ||
				rep.errorObject()["retryable"] != tc.retryable {
				t.Errorf("got %d %s, want %d %s %v", rep.code, rep.raw, tc.status, tc.code, tc.details)
			}
			if body.read || len(h.ai.calls) != 0 || len(h.audit.events) != 0 || h.audit.names() != nil {
				t.Errorf("body read %v, calls %d, events %d, key calls %v",
					body.read, len(h.ai.calls), len(h.audit.events), h.audit.names())
			}
		})
	}
}

// No email, title, file name, content or text of ai-service gets into a log record, an error body
// or an audit event.
func TestUploadKeepsMarkersPrivate(t *testing.T) {
	const title, name, content = "TITLE-MARKER", "NAME-MARKER.txt", "CONTENT-MARKER"
	f := file("file", name, content)
	titled := []part{f, value("title", title)}
	cases := map[string]struct {
		parts    []part
		aiStatus int
		auditErr error
	}{
		"accepted":        {parts: titled},
		"title from name": {parts: []part{f}},
		"invalid form":    {parts: []part{f, value("title", title), value(name, content)}},
		"too long title":  {parts: []part{f, value("title", strings.Repeat(title, 30))}},
		"audit fails":     {parts: titled, auditErr: errors.New("down")},
		"ai 422":          {parts: titled, aiStatus: 422},
		"ai 500":          {parts: titled, aiStatus: 500},
	}
	// Every case runs without a key, with one, and with a key that another request holds or has used.
	keyed := map[string]struct {
		key         bool
		claim       store.ClaimState
		completeErr error
		failErr     error
	}{
		"without a key":  {},
		"with a key":     {key: true},
		"complete fails": {key: true, completeErr: errors.New("down"), failErr: errors.New("down")},
		"lease lost":     {key: true, completeErr: store.ErrLeaseLost},
		"in progress":    {key: true, claim: store.ClaimInProgress},
		"reused":         {key: true, claim: store.ClaimReused},
	}
	type run struct {
		parts    []part
		aiStatus int
		auditErr error

		key         bool
		claim       store.ClaimState
		completeErr error
		failErr     error
	}
	all := map[string]run{}
	for name, c := range cases {
		for how, k := range keyed {
			all[name+", "+how] = run{c.parts, c.aiStatus, c.auditErr, k.key, k.claim, k.completeErr, k.failErr}
		}
	}
	for caseName, tc := range all {
		t.Run(caseName, func(t *testing.T) {
			client := aiClient(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				if tc.aiStatus != 0 {
					w.WriteHeader(tc.aiStatus)
					_, _ = io.WriteString(w, `{"error":{"code":"validation_failed","message":"AI-MARKER",`+
						`"retryable":false,"details":{"x":"AI-MARKER"}},"request_id":"r"}`)
					return
				}
				w.WriteHeader(http.StatusAccepted)
				id := uuid.NewString()
				_, _ = io.WriteString(w, `{"document_id":"`+id+`","version_id":"`+id+`","job_id":"`+id+
					`","deduplicated":false}`)
			})
			h := newHarness(t, options{ai: client})
			h.audit.err = tc.auditErr
			h.audit.claim.State, h.audit.completeErr, h.audit.failErr = tc.claim, tc.completeErr, tc.failErr
			key := ""
			if tc.key {
				key = uuid.NewString()
			}
			rep := h.postKey(key, tc.parts...)
			everything := h.logs.String() + rep.raw + fmt.Sprintf("%+v", h.audit.events)
			for _, c := range h.audit.completed {
				everything += string(c.response.Body) + fmt.Sprintf("%+v", c.event)
			}
			for _, f := range h.audit.failed {
				if f.final != nil {
					everything += string(f.final.Body)
				}
			}
			markers := []string{
				"TITLE-MARKER", "NAME-MARKER", "CONTENT-MARKER", "AI-MARKER", "TOKEN-MARKER", userEmail,
			}
			if tc.key {
				markers = append(markers, key, strings.ReplaceAll(key, "-", ""))
			}
			for _, claim := range h.audit.claims {
				for _, hash := range [][]byte{claim.KeyHash, claim.RequestHash} {
					markers = append(markers, hex.EncodeToString(hash), base64.StdEncoding.EncodeToString(hash))
				}
			}
			for _, marker := range markers {
				if strings.Contains(everything, marker) {
					t.Errorf("%s leaked: %s", marker, everything)
				}
			}
		})
	}
}

// deadlineRecorder records the read deadline that the handler sets.
type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(at time.Time) error {
	d.deadlines = append(d.deadlines, at)
	return nil
}

func TestUploadExtendsTheReadDeadline(t *testing.T) {
	h := newHarness(t, options{deadline: 3 * time.Minute})
	body, contentType := form(t, file("file", "a", "x"))
	rec := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	before := time.Now()
	h.handler.ServeHTTP(rec, h.request(t.Context(), bytes.NewReader(body), contentType))
	after := time.Now()
	if rec.Code != http.StatusAccepted {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if len(rec.deadlines) != 1 || rec.deadlines[0].Before(before.Add(3*time.Minute)) ||
		rec.deadlines[0].After(after.Add(3*time.Minute)) {
		t.Errorf("read deadlines = %v, want one in 3 minutes", rec.deadlines)
	}
}

// On the production server, a body that arrives for longer than its read timeout of 15 s is
// accepted until the upload deadline, and not after it. The clock is the fake one of synctest.
func TestUploadSlowBody(t *testing.T) {
	for name, tc := range map[string]struct {
		pause  time.Duration
		status int
	}{
		"within the upload deadline": {40 * time.Second, http.StatusAccepted},
		"past the upload deadline":   {70 * time.Second, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, options{})
				ln := newPipeListener()
				srv := server.New(h.handler, h.logger)
				go func() { _ = srv.Serve(ln) }()
				defer func() { _ = srv.Close() }()

				body, contentType := form(t, file("file", "a", "slow content"))
				reader, writer := io.Pipe()
				written := make(chan struct{})
				go func() {
					defer close(written)
					_, _ = writer.Write(body[:len(body)/2])
					<-time.After(tc.pause)
					_, _ = writer.Write(body[len(body)/2:])
					_ = writer.Close()
				}()
				transport := &http.Transport{DialContext: ln.dial, DisableKeepAlives: true}
				req := h.request(t.Context(), reader, contentType)
				req.RequestURI = ""
				req.URL.Scheme, req.URL.Host, req.Host = "http", "go-api", "go-api"
				req.ContentLength = int64(len(body))
				resp, err := transport.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != tc.status {
					t.Errorf("status = %d, want %d; log %s", resp.StatusCode, tc.status, h.logs.String())
				}
				<-written
			})
		})
	}
}
