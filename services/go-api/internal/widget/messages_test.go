package widget_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/widget"
)

const (
	key      = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	question = "QUESTION-MARKER <b> & é"
)

func hexSHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (h *harness) only() fakeQuestion {
	h.t.Helper()
	all := h.store.snapshot()
	if len(all) != 1 {
		h.t.Fatalf("%d questions stored, want 1", len(all))
	}
	return all[0]
}

func TestAskRequestToAIService(t *testing.T) {
	h := newHarness(t, defaultConfig)
	rep := h.ask(strings.ToUpper(key), question)
	if rep.code != 200 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	calls := h.ai.requests()
	if len(calls) != 1 {
		t.Fatalf("%d calls", len(calls))
	}
	call := calls[0]
	if call.method != http.MethodPost || call.path != "/internal/v1/chat/generate" {
		t.Errorf("%s %s", call.method, call.path)
	}
	want := map[string]string{
		"Authorization":          "Bearer ai-token",
		"X-Request-ID":           rep.header.Get(requestid.Header),
		"X-Idempotency-Key-Hash": hexSHA(h.session.ID.String() + key),
		// Canonical JSON: compact, no HTML escaping, the message as received.
		"X-Idempotency-Request-Hash": hexSHA(`{"message":"` + question + `"}`),
	}
	for name, value := range want {
		if got := call.header.Get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
	// One minute minus the margin of 50 ms.
	ms, err := strconv.Atoi(call.header.Get("X-Request-Deadline-Ms"))
	if err != nil || ms > 59950 || ms < 50000 {
		t.Errorf("X-Request-Deadline-Ms = %q", call.header.Get("X-Request-Deadline-Ms"))
	}
	wantBody := map[string]any{
		"workspace_id": h.session.WorkspaceID.String(), "site_id": h.session.SiteID.String(),
		"session_id": h.session.ID.String(), "message": question, "history": []any{},
	}
	if !reflect.DeepEqual(call.body, wantBody) {
		t.Errorf("body = %v, want %v", call.body, wantBody)
	}
}

func assertNoMarkers(t *testing.T, text string) {
	t.Helper()
	for _, marker := range []string{"QUESTION-MARKER", answerMarker, titleMarker, testToken, key, "ai-token", "AI-TEXT"} {
		if strings.Contains(text, marker) {
			t.Errorf("%q is in: %s", marker, text)
		}
	}
}

func TestAskSuccess(t *testing.T) {
	h := newHarness(t, defaultConfig)
	rep := h.ask(key, question)
	if rep.code != 200 || rep.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("got %d %v %s", rep.code, rep.header, rep.raw)
	}
	q := h.only()
	want := map[string]any{
		"message_id": q.q.ID.String(), "status": "completed", "answer": answerMarker + " [S1]",
		"grounding": "cited",
		"sources": []any{map[string]any{
			"label": "S1", "document_id": documentID, "chunk_id": chunkID, "title": titleMarker,
			"section": nil, "url": nil, "available": true,
		}},
		"model":      map[string]any{"provider": "mock", "name": "mock-1"},
		"request_id": rep.header.Get(requestid.Header),
		"created_at": "2026-01-01T00:00:00Z",
	}
	if !reflect.DeepEqual(rep.body, want) {
		t.Errorf("body = %s", rep.raw)
	}
	if q.q.Status != store.StatusCompleted || q.content != question || h.store.count(h.session.ID) != 1 {
		t.Errorf("stored %+v, count %d", q.q, h.store.count(h.session.ID))
	}
	if got := q.q.Answer.Sources[0].VersionID.String(); got != versionID {
		t.Errorf("version_id in the snapshot = %s", got)
	}
	logs := h.logs.String()
	if n := strings.Count(logs, `"msg":"question"`); n != 1 {
		t.Errorf("%d question log lines: %s", n, logs)
	}
	for _, want := range []string{
		`"outcome":"completed"`, `"grounding":"cited"`, `"ai_status":200`, `"ai_replayed":false`,
		`"message_id":"` + q.q.ID.String() + `"`, `"session_id":"` + h.session.ID.String() + `"`,
		`"latency_ms"`, `"request_id"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("log lacks %s: %s", want, logs)
		}
	}
	assertNoMarkers(t, logs)
}

func TestAskReplay(t *testing.T) {
	h := newHarness(t, defaultConfig)
	first := h.ask(key, question)
	// Another letter case of the same key is the same key.
	second := h.ask(strings.ToUpper(key), question)
	if second.code != 200 {
		t.Fatalf("got %d %s", second.code, second.raw)
	}
	if !reflect.DeepEqual(first.body, second.body) {
		t.Errorf("replay = %s, want %s", second.raw, first.raw)
	}
	if n := len(h.ai.requests()); n != 1 {
		t.Errorf("%d ai-service calls, want 1", n)
	}
	if h.store.count(h.session.ID) != 1 {
		t.Errorf("count = %d", h.store.count(h.session.ID))
	}
	if !strings.Contains(h.logs.String(), `"outcome":"replayed"`) {
		t.Error("no replayed log line")
	}

	other := h.ask(key, "another question")
	if other.code != 422 || other.errorCode() != "idempotency_key_reuse" || other.errorObject()["retryable"] != false {
		t.Errorf("got %d %s", other.code, other.raw)
	}
	if len(h.ai.requests()) != 1 || len(h.store.snapshot()) != 1 {
		t.Error("a reused key changed something")
	}
}

// leave stores a question of the key as an earlier request would have.
func (h *harness) leave(status string, failure *store.Failure, lock time.Duration) *fakeQuestion {
	h.t.Helper()
	k, err := hex.DecodeString(hexSHA(h.session.ID.String() + key))
	if err != nil {
		h.t.Fatal(err)
	}
	body, err := hex.DecodeString(hexSHA(`{"message":"again"}`))
	if err != nil {
		h.t.Fatal(err)
	}
	return h.store.add(&fakeQuestion{
		session: h.session.ID, key: k, body: body, content: "again", lockedUntil: time.Now().Add(lock),
		q: store.Question{ID: uuid.New(), Status: status, Failure: failure, RequestID: uuid.New()},
	})
}

func TestAskLiveLock(t *testing.T) {
	cases := []struct {
		name  string
		lock  time.Duration
		after string
	}{
		{"long lock", 80 * time.Second, "5"},
		{"a few seconds", 2900 * time.Millisecond, "3"},
		{"almost over", 900 * time.Millisecond, "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.leave(store.StatusAccepted, nil, tc.lock)
			rep := h.ask(key, "again")
			if rep.code != 409 || rep.errorCode() != "request_in_progress" || rep.header.Get("Retry-After") != tc.after {
				t.Errorf("got %d Retry-After=%q %s", rep.code, rep.header.Get("Retry-After"), rep.raw)
			}
			if len(h.ai.requests()) != 0 || h.only().q.Status != store.StatusAccepted {
				t.Error("a live lock was not respected")
			}
		})
	}
}

func TestAskTakeover(t *testing.T) {
	cases := []struct {
		name    string
		status  string
		failure *store.Failure
	}{
		{"expired lock", store.StatusAccepted, nil},
		{"retryable failure", store.StatusFailed, &store.Failure{Code: "timeout", Retryable: true, Status: 504}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.max = 1 // a takeover works at the limit: it is not counted again
			id := h.leave(tc.status, tc.failure, -time.Second).q.ID
			rep := h.ask(key, "again")
			if rep.code != 200 || rep.body["message_id"] != id.String() {
				t.Fatalf("got %d %s", rep.code, rep.raw)
			}
			if h.store.count(h.session.ID) != 1 || len(h.ai.requests()) != 1 {
				t.Errorf("count %d, calls %d", h.store.count(h.session.ID), len(h.ai.requests()))
			}
		})
	}
}

func TestAskReplaysFinalFailure(t *testing.T) {
	cases := []struct {
		failure    store.Failure
		dependency any
	}{
		{store.Failure{Code: "internal_error", Status: 500}, nil},
		{store.Failure{Code: "idempotency_key_reuse", Status: 422}, nil},
		{store.Failure{Code: "budget_exceeded", Status: 429}, nil},
		{store.Failure{Code: "provider_error", Status: 502}, nil},
		{store.Failure{Code: "dependency_unavailable", Status: 503}, "ai-service"},
	}
	for _, tc := range cases {
		t.Run(tc.failure.Code, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.leave(store.StatusFailed, &tc.failure, 0)
			rep := h.ask(key, "again")
			if rep.code != tc.failure.Status || rep.errorCode() != tc.failure.Code ||
				rep.errorObject()["retryable"] != false {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if rep.details()["dependency"] != tc.dependency {
				t.Errorf("details = %v", rep.details())
			}
			if len(h.ai.requests()) != 0 {
				t.Error("ai-service was called")
			}
		})
	}
}

func TestAskQuestionLimit(t *testing.T) {
	h := newHarness(t, defaultConfig)
	h.store.max = 1
	if rep := h.ask(uuid.NewString(), question); rep.code != 200 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	rep := h.ask(uuid.NewString(), question)
	if rep.code != 429 || rep.errorCode() != "budget_exceeded" || rep.details()["scope"] != "session" ||
		rep.errorObject()["retryable"] != false {
		t.Errorf("got %d %s", rep.code, rep.raw)
	}
	if len(h.store.snapshot()) != 1 || len(h.ai.requests()) != 1 {
		t.Error("the refused question was stored or sent")
	}
}

func TestAskValidation(t *testing.T) {
	long := strings.Repeat("é", 2000)
	// padded is a short valid message followed by white space, size bytes in all.
	padded := func(size int) string {
		body := `{"message":"a"}`
		return body + strings.Repeat(" ", size-len(body))
	}
	cases := []struct {
		name, body string
		status     int
		code       string
		path       string
	}{
		{"bad JSON", `{"message":`, 400, "invalid_request", ""},
		{"empty body", ``, 400, "invalid_request", ""},
		{"bad UTF-8", "{\"message\":\"\xff\"}", 400, "invalid_request", ""},
		{"not an object", `"hi"`, 422, "validation_failed", "$"},
		{"missing message", `{}`, 422, "validation_failed", "message"},
		{"null message", `{"message":null}`, 422, "validation_failed", "message"},
		{"number", `{"message":1}`, 422, "validation_failed", "message"},
		{"empty", `{"message":""}`, 422, "validation_failed", "message"},
		{"blank", `{"message":" \t\n\u00a0\u001c"}`, 422, "validation_failed", "message"},
		{"NUL", `{"message":"a\u0000"}`, 422, "validation_failed", "message"},
		{"unknown field", `{"message":"a","FIELD-MARKER":1}`, 422, "validation_failed", "$"},
		{"field in another case", `{"Message":"a"}`, 422, "validation_failed", "$"},
		{"2000 multi-byte characters", `{"message":"` + long + `"}`, 200, "", ""},
		{"2000 four-byte characters", `{"message":"` + strings.Repeat("\U0001F600", 2000) + `"}`, 200, "", ""},
		{"2001 characters", `{"message":"` + long + `a"}`, 413, "message_too_long", ""},
		{"2000 escaped surrogate pairs", `{"message":"` + escapedEmoji(2000) + `"}`, 200, "", ""},
		{"2001 escaped surrogate pairs", `{"message":"` + escapedEmoji(2001) + `"}`, 413, "message_too_long", ""},
		{"body of 32 KiB", padded(32 << 10), 200, "", ""},
		{"body over 32 KiB", padded(32<<10 + 1), 413, "message_too_long", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			rep := do(t.Context(), t, h.handler, http.MethodPost, h.messagesPath(), askHeader(key), tc.body)
			if rep.code != tc.status || rep.errorCode() != tc.code {
				t.Fatalf("got %d %s, want %d %q", rep.code, rep.raw, tc.status, tc.code)
			}
			if tc.code == "message_too_long" && rep.details()["max_length"] != float64(2000) {
				t.Errorf("details = %v, want max_length 2000", rep.details())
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
			if tc.status != 200 && (len(h.store.snapshot()) != 0 || len(h.ai.requests()) != 0) {
				t.Error("a refused message was stored or sent")
			}
			if strings.Contains(rep.raw, "FIELD-MARKER") {
				t.Error("the answer echoes a field name of the client")
			}
		})
	}
}

// escapedEmoji is n emoji as a client that escapes non-ASCII text sends them: 12 bytes each.
func escapedEmoji(n int) string {
	return strings.Repeat(`\ud83d\ude00`, n)
}

// The longest message of the contract in its longest encoding reaches ai-service decoded.
func TestAskAcceptsAFullyEscapedMessage(t *testing.T) {
	body := `{"message":"` + escapedEmoji(2000) + `"}`
	if len(body) != 24014 {
		t.Fatalf("body has %d bytes, want 24014", len(body))
	}
	h := newHarness(t, defaultConfig)
	rep := do(t.Context(), t, h.handler, http.MethodPost, h.messagesPath(), askHeader(key), body)
	if rep.code != 200 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	want := strings.Repeat("\U0001F600", 2000)
	calls := h.ai.requests()
	if len(calls) != 1 || calls[0].body["message"] != want {
		t.Fatalf("ai-service did not get the 2000 decoded emoji in one call: %d calls", len(calls))
	}
	if h.only().content != want {
		t.Error("the stored message is not the decoded one")
	}
}

func TestAskIdempotencyKey(t *testing.T) {
	cases := map[string][]string{
		"missing":     nil,
		"empty":       {""},
		"not a UUID":  {"abc"},
		"no dashes":   {strings.ReplaceAll(key, "-", "")},
		"in braces":   {"{" + key + "}"},
		"two headers": {key, key},
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			header := bearer(testToken)
			if values != nil {
				header["Idempotency-Key"] = values
			}
			rep := do(t.Context(), t, h.handler, http.MethodPost, h.messagesPath(), header, messageBody("q"))
			if rep.code != 400 || rep.errorCode() != "invalid_request" {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if len(h.store.snapshot()) != 0 {
				t.Error("stored")
			}
		})
	}
}

// The message is neither trimmed nor rewritten: ai-service and the request hash get it as
// received.
func TestAskKeepsTheMessageAsReceived(t *testing.T) {
	const message = "  padded\n"
	h := newHarness(t, defaultConfig)
	if rep := h.ask(key, message); rep.code != 200 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	call := h.ai.requests()[0]
	if call.body["message"] != message {
		t.Errorf("message = %q, want %q", call.body["message"], message)
	}
	if got, want := call.header.Get("X-Idempotency-Request-Hash"), hexSHA(`{"message":"  padded\n"}`); got != want {
		t.Errorf("request hash = %s, want %s", got, want)
	}
	// So the trimmed text is another body for the same key.
	if rep := h.ask(key, "padded"); rep.code != 422 || rep.errorCode() != "idempotency_key_reuse" {
		t.Errorf("got %d %s", rep.code, rep.raw)
	}
}

// The contract requires sources on every completed question: an empty list, not an absent one.
func TestAskAnswerWithoutSources(t *testing.T) {
	h := newHarness(t, defaultConfig)
	h.ai.setReply(rawReply(200, `{"answer":"none","grounding":"no_answer","citations":[],`+
		`"provider":"mock","model":"mock-1","replayed":false}`))
	first := h.ask(key, question)
	replay := h.ask(key, question)
	one := h.get(h.messagesPath() + "/" + h.only().q.ID.String())
	list := h.get(h.messagesPath())
	messages, _ := list.body["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("history = %s", list.raw)
	}
	assistant, _ := messages[1].(map[string]any)
	for name, body := range map[string]map[string]any{
		"answer": first.body, "replay": replay.body, "one question": one.body, "history": assistant,
	} {
		if sources, ok := body["sources"].([]any); !ok || len(sources) != 0 || body["grounding"] != "no_answer" {
			t.Errorf("%s: %v, want no_answer with an empty list of sources", name, body)
		}
	}
}

func turn(role, content string) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func TestAskHistory(t *testing.T) {
	const answer = answerMarker + " [S1]"
	cases := []struct {
		name  string
		limit int
		want  []any
	}{
		{"all completed", 6, []any{
			turn("user", "first"), turn("assistant", answer), turn("user", "third"), turn("assistant", answer),
		}},
		{"the last ones", 2, []any{turn("user", "third"), turn("assistant", answer)}},
		{"none", 0, []any{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig
			cfg.HistoryMaxMessages = tc.limit
			h := newHarness(t, cfg)
			h.ask(uuid.NewString(), "first")
			h.ai.setReply(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 500, `{}`) })
			h.ask(uuid.NewString(), "failed one")
			h.ai.setReply(nil)
			h.ask(uuid.NewString(), "third")
			if rep := h.ask(uuid.NewString(), "current"); rep.code != 200 {
				t.Fatalf("got %d %s", rep.code, rep.raw)
			}
			calls := h.ai.requests()
			if got := calls[len(calls)-1].body["history"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("history = %v, want %v", got, tc.want)
			}
		})
	}
}

func aiError(status int, code string, retryable bool, retryAfter string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		body, err := json.Marshal(map[string]any{
			"error": map[string]any{
				"code": code, "message": "AI-TEXT", "retryable": retryable,
				"details": map[string]any{"secret": "AI-TEXT"},
			},
			"request_id": uuid.NewString(),
		})
		if err != nil {
			panic(err)
		}
		writeJSON(w, status, string(body))
	}
}

func rawReply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status, body) }
}

// Every row of the error table of the ticket, with the state of the question.
func TestAskAIServiceErrors(t *testing.T) {
	const failed, accepted = store.StatusFailed, store.StatusAccepted
	const dep, unavailable = "dependency_unavailable", "ai-service"
	dropped := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	// What a crashed server sends: no JSON, and no claim to be JSON.
	crashed := func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "AI-TEXT", http.StatusInternalServerError) }
	rows := []struct {
		name       string
		reply      http.HandlerFunc
		status     int
		code       string
		retryable  bool
		retryAfter string
		dependency any
		stored     string // the status of the question afterwards
	}{
		{"409", aiError(409, "request_in_progress", true, "17"), 409, "request_in_progress", true, "17", nil, accepted},
		{
			"409 without Retry-After", aiError(409, "request_in_progress", true, ""),
			409, "request_in_progress", true, "5", nil, accepted,
		},
		{"422 key reuse", aiError(422, "idempotency_key_reuse", true, ""), 422, "idempotency_key_reuse", false, "", nil, failed},
		{"429 budget", aiError(429, "budget_exceeded", false, "60"), 429, "budget_exceeded", false, "60", nil, failed},
		{"429 budget retryable", aiError(429, "budget_exceeded", true, ""), 429, "budget_exceeded", true, "", nil, failed},
		{"429 rate", aiError(429, "rate_limited", true, "9"), 429, "rate_limited", true, "9", nil, failed},
		// The contract always sends Retry-After with rate_limited.
		{"429 rate without Retry-After", aiError(429, "rate_limited", true, ""), 429, "rate_limited", true, "5", nil, failed},
		{"502", aiError(502, "provider_error", true, ""), 502, "provider_error", true, "", nil, failed},
		{"502 final", aiError(502, "provider_error", false, ""), 502, "provider_error", false, "", nil, failed},
		{"503 provider", aiError(503, "provider_unavailable", true, "11"), 503, "provider_unavailable", true, "11", nil, failed},
		{"503 dependency", aiError(503, dep, true, "3"), 503, dep, true, "3", unavailable, failed},
		{"503 dependency final", aiError(503, dep, false, ""), 503, dep, false, "", unavailable, failed},
		{"504", aiError(504, "timeout", true, ""), 504, "timeout", true, "", nil, failed},
		{"unreadable body", rawReply(200, `{"answer":`), 503, dep, true, "", unavailable, failed},
		{"proxy 502", rawReply(502, `<html>`), 503, dep, true, "", unavailable, failed},
		{"dropped connection", dropped, 503, dep, true, "", unavailable, failed},
		{"400", aiError(400, "invalid_request", false, ""), 500, "internal_error", false, "", nil, failed},
		{"401", aiError(401, "unauthenticated", false, ""), 500, "internal_error", false, "", nil, failed},
		{"413", aiError(413, "message_too_long", false, ""), 500, "internal_error", false, "", nil, failed},
		{"422 validation", aiError(422, "validation_failed", false, ""), 500, "internal_error", false, "", nil, failed},
		{"500", aiError(500, "internal_error", true, ""), 500, "internal_error", false, "", nil, failed},
		{"500 without the error format", crashed, 500, "internal_error", false, "", nil, failed},
		{
			"unknown grounding", rawReply(200, `{"answer":"AI-TEXT","grounding":"maybe","citations":[]}`),
			503, dep, true, "", unavailable, failed,
		},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.ai.setReply(tc.reply)
			rep := h.ask(key, question)
			if rep.code != tc.status || rep.errorCode() != tc.code || rep.errorObject()["retryable"] != tc.retryable {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if got := rep.header.Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			if rep.header.Get("Cache-Control") != "no-store" {
				t.Error("the error may be cached")
			}
			if rep.details()["dependency"] != tc.dependency {
				t.Errorf("details = %v", rep.details())
			}
			q := h.only()
			if q.q.Status != tc.stored {
				t.Fatalf("question is %s, want %s", q.q.Status, tc.stored)
			}
			if tc.stored == failed {
				want := store.Failure{Code: tc.code, Retryable: tc.retryable, Status: tc.status}
				if *q.q.Failure != want {
					t.Errorf("stored %+v, want %+v", *q.q.Failure, want)
				}
			}
			if tc.status == 504 && rep.details()["message_id"] != q.q.ID.String() {
				t.Errorf("details = %v", rep.details())
			}
			if n := len(h.ai.requests()); n != 1 {
				t.Errorf("%d calls, want 1", n)
			}
			logs := h.logs.String()
			if strings.Count(logs, `"msg":"question"`) != 1 || !strings.Contains(logs, `"outcome":"`+tc.code+`"`) ||
				!strings.Contains(logs, `"message_id":"`+q.q.ID.String()+`"`) {
				t.Errorf("want one question line with outcome %s: %s", tc.code, logs)
			}
			assertNoMarkers(t, rep.raw)
			assertNoMarkers(t, logs)
		})
	}
}

// slow blocks a call of ai-service until its caller gives up or the test ends.
func (h *harness) slow() (arrived <-chan struct{}) {
	release := make(chan struct{})
	h.t.Cleanup(func() { close(release) })
	in := make(chan struct{}, 1)
	h.ai.setReply(func(_ http.ResponseWriter, r *http.Request) {
		in <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	return in
}

func TestAskDeadline(t *testing.T) {
	cfg := defaultConfig
	cfg.MessageDeadline = 500 * time.Millisecond
	h := newHarness(t, cfg)
	h.slow()
	rep := h.ask(key, question)
	q := h.only()
	if rep.code != 504 || rep.errorCode() != "timeout" || rep.errorObject()["retryable"] != true ||
		rep.details()["message_id"] != q.q.ID.String() {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	state := h.get(h.messagesPath() + "/" + q.q.ID.String())
	if state.code != 200 || state.body["status"] != "failed" || state.errorCode() != "timeout" ||
		state.errorObject()["retryable"] != true || state.details()["message_id"] != q.q.ID.String() {
		t.Errorf("got %d %s", state.code, state.raw)
	}
	list := h.get(h.messagesPath())
	messages, _ := list.body["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("history = %s", list.raw)
	}
	message, _ := messages[0].(map[string]any)
	if !reflect.DeepEqual(message["error"], state.body["error"]) || message["status"] != "failed" {
		t.Errorf("history = %s, want the error of %s", list.raw, state.raw)
	}
	if n := len(h.ai.requests()); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
}

func TestAskClientLeaves(t *testing.T) {
	h := newHarness(t, defaultConfig)
	arrived := h.slow()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-arrived
		cancel()
	}()
	do(ctx, t, h.handler, http.MethodPost, h.messagesPath(), askHeader(key), messageBody(question))
	q := h.only()
	want := store.Failure{Code: "timeout", Retryable: true, Status: 504}
	if q.q.Status != store.StatusFailed || q.q.Failure == nil || *q.q.Failure != want {
		t.Errorf("stored %+v", q.q)
	}
}

type answerFunc func(context.Context, aiservice.Request) (aiservice.Answer, error)

func (f answerFunc) Generate(ctx context.Context, q aiservice.Request) (aiservice.Answer, error) {
	return f(ctx, q)
}

// The answer is paid: it is stored even when the client left just as it arrived.
func TestAskStoresAnswerAfterClientLeft(t *testing.T) {
	db := newFakeStore()
	session := db.addSession(testToken, false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ai := answerFunc(func(context.Context, aiservice.Request) (aiservice.Answer, error) {
		cancel()
		return aiservice.Answer{Text: "a", Grounding: "no_answer", Provider: "p", Model: "m"}, nil
	})
	logger := slog.New(slog.DiscardHandler)
	router := server.NewRouter(logger, widget.New(db, ai, defaultConfig, logger).Routes)
	do(ctx, t, router, http.MethodPost, "/api/v1/sessions/"+session.ID.String()+"/messages",
		askHeader(key), messageBody(question))
	all := db.snapshot()
	if len(all) != 1 || all[0].q.Status != store.StatusCompleted || all[0].q.Answer == nil {
		t.Errorf("stored %+v", all)
	}
}

// A connection that times out is not the deadline of the question, although the error of the
// dialer matches context.DeadlineExceeded.
func TestAskDialTimeout(t *testing.T) {
	// The deadline of this dialer is in the past: it times out at once, without a network.
	expired := &net.Dialer{Deadline: time.Unix(1, 0)}
	var dials atomic.Int32
	ai, err := aiservice.New("http://ai-service:8000", "ai-token", 50*time.Millisecond, &http.Client{
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			conn, err := expired.DialContext(ctx, "tcp", "127.0.0.1:1")
			if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
				t.Errorf("dial error = %v, context error = %v: not the case under test", err, ctx.Err())
			}
			return conn, err
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	db, logs := newFakeStore(), &syncBuffer{}
	session := db.addSession(testToken, false)
	logger := logging.New(logs, slog.LevelDebug)
	router := server.NewRouter(logger, widget.New(db, ai, defaultConfig, logger).Routes)
	path := "/api/v1/sessions/" + session.ID.String() + "/messages"

	rep := do(t.Context(), t, router, http.MethodPost, path, askHeader(key), messageBody(question))
	if rep.code != 503 || rep.errorCode() != "dependency_unavailable" || rep.errorObject()["retryable"] != true ||
		rep.details()["dependency"] != "ai-service" {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	if _, ok := rep.details()["message_id"]; ok {
		t.Errorf("details = %v, want no message_id", rep.details())
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("%d dials, want 1", n)
	}
	all := db.snapshot()
	if len(all) != 1 {
		t.Fatalf("%d questions stored, want 1", len(all))
	}
	want := store.Failure{Code: "dependency_unavailable", Retryable: true, Status: 503}
	if q := all[0].q; q.Status != store.StatusFailed || q.Failure == nil || *q.Failure != want {
		t.Errorf("stored %+v", q)
	}
	if !strings.Contains(logs.String(), `"outcome":"dependency_unavailable"`) {
		t.Errorf("log lacks the outcome: %s", logs.String())
	}
	assertNoMarkers(t, logs.String())
}

func TestAskHoldsNoConnectionDuringTheCall(t *testing.T) {
	h := newHarness(t, defaultConfig)
	held := make(chan int32, 1)
	h.ai.setReply(func(w http.ResponseWriter, _ *http.Request) {
		held <- h.store.open.Load()
		writeJSON(w, http.StatusOK, citedAnswer)
	})
	if rep := h.ask(key, question); rep.code != 200 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	if n := <-held; n != 0 {
		t.Errorf("%d store calls open during the ai-service call", n)
	}
}

func TestAskDatabaseErrors(t *testing.T) {
	cases := []struct {
		method string
		calls  int
		stored string // empty: no question
	}{
		{"StartQuestion", 0, ""},
		{"HistoryBefore", 0, store.StatusFailed},
		// A retry after the lock gets the answer from the gateway.
		{"CompleteQuestion", 1, store.StatusAccepted},
	}
	for _, tc := range cases {
		t.Run(tc.method, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.fail[tc.method] = errors.New("boom")
			rep := h.ask(key, question)
			if rep.code != 503 || rep.errorCode() != "dependency_unavailable" ||
				rep.details()["dependency"] != "postgres" || rep.errorObject()["retryable"] != true {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if len(h.ai.requests()) != tc.calls {
				t.Errorf("%d calls, want %d", len(h.ai.requests()), tc.calls)
			}
			all := h.store.snapshot()
			switch {
			case tc.stored == "":
				if len(all) != 0 {
					t.Errorf("stored %+v", all)
				}
			case len(all) != 1 || all[0].q.Status != tc.stored:
				t.Errorf("stored %+v", all)
			}
			assertNoMarkers(t, h.logs.String())
		})
	}
	t.Run("the failure cannot be stored", func(t *testing.T) {
		h := newHarness(t, defaultConfig)
		h.ai.setReply(aiError(502, "provider_error", true, ""))
		h.store.fail["FailQuestion"] = errors.New("boom")
		if rep := h.ask(key, question); rep.code != 502 {
			t.Errorf("got %d %s, want the first error", rep.code, rep.raw)
		}
	})
	t.Run("session expired after the token check", func(t *testing.T) {
		h := newHarness(t, defaultConfig)
		h.store.startState = store.StartSessionExpired
		rep := h.ask(key, question)
		if rep.code != 401 || rep.errorCode() != "session_expired" || rep.header.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
		if len(h.ai.requests()) != 0 {
			t.Error("ai-service was called")
		}
	})
	t.Run("session gone after the token check", func(t *testing.T) {
		h := newHarness(t, defaultConfig)
		h.store.fail["StartQuestion"] = store.ErrSessionNotFound
		if rep := h.ask(key, question); rep.code != 401 || rep.errorCode() != "unauthenticated" {
			t.Errorf("got %d %s", rep.code, rep.raw)
		}
	})
}

func TestHistoryAndOneQuestion(t *testing.T) {
	h := newHarness(t, defaultConfig)
	empty := h.get(h.messagesPath())
	if empty.code != 200 || strings.TrimSpace(empty.raw) != `{"messages":[]}` {
		t.Errorf("empty history: %d %s", empty.code, empty.raw)
	}

	completed := h.ask(uuid.NewString(), "first")
	h.ai.setReply(aiError(502, "provider_error", true, ""))
	h.ask(uuid.NewString(), "second")
	h.ai.setReply(aiError(409, "request_in_progress", true, ""))
	h.ask(uuid.NewString(), "third")
	all := h.store.snapshot()

	rep := h.get(h.messagesPath())
	if rep.code != 200 || rep.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	messages, _ := rep.body["messages"].([]any)
	if len(messages) != 4 || len(all) != 3 {
		t.Fatalf("%d messages: %s", len(messages), rep.raw)
	}
	wants := []struct {
		role, content, status string
		sources, grounding    bool
		errorCode             any
	}{
		{"user", "first", "completed", false, false, nil},
		{"assistant", answerMarker + " [S1]", "completed", true, true, nil},
		{"user", "second", "failed", false, false, "provider_error"},
		{"user", "third", "accepted", false, false, nil},
	}
	for i, want := range wants {
		m, _ := messages[i].(map[string]any)
		_, sources := m["sources"]
		_, grounding := m["grounding"]
		e, _ := m["error"].(map[string]any)
		if m["role"] != want.role || m["content"] != want.content || m["status"] != want.status ||
			sources != want.sources || grounding != want.grounding || e["code"] != want.errorCode {
			t.Errorf("message %d = %v", i, m)
		}
		for _, field := range []string{"message_id", "request_id", "created_at"} {
			if m[field] == nil {
				t.Errorf("message %d lacks %s", i, field)
			}
		}
	}

	if assistant, _ := messages[1].(map[string]any); !reflect.DeepEqual(assistant["sources"], completed.body["sources"]) ||
		assistant["grounding"] != completed.body["grounding"] ||
		assistant["request_id"] != completed.body["request_id"] {
		t.Errorf("assistant message = %v, want the sources of %s", assistant, completed.raw)
	}

	path := func(id string) string { return h.messagesPath() + "/" + id }
	t.Run("completed", func(t *testing.T) {
		one := h.get(path(all[0].q.ID.String()))
		if one.code != 200 || one.header.Get("Retry-After") != "" || !reflect.DeepEqual(one.body, completed.body) {
			t.Errorf("got %d %s", one.code, one.raw)
		}
	})
	t.Run("failed", func(t *testing.T) {
		one := h.get(path(all[1].q.ID.String()))
		if one.code != 200 || one.body["status"] != "failed" || one.errorCode() != "provider_error" ||
			one.body["answer"] != nil || one.header.Get("Retry-After") != "" {
			t.Errorf("got %d %s", one.code, one.raw)
		}
	})
	t.Run("accepted", func(t *testing.T) {
		one := h.get(path(all[2].q.ID.String()))
		if one.code != 200 || one.body["status"] != "accepted" || one.header.Get("Retry-After") != "2" ||
			one.body["answer"] != nil || one.body["error"] != nil || one.body["sources"] != nil {
			t.Errorf("got %d %s", one.code, one.raw)
		}
	})
	t.Run("an assistant message ID", func(t *testing.T) {
		m, _ := messages[1].(map[string]any)
		id, _ := m["message_id"].(string)
		if one := h.get(path(id)); one.code != 404 || one.errorCode() != "not_found" {
			t.Errorf("got %d %s", one.code, one.raw)
		}
	})
	t.Run("a message of another session", func(t *testing.T) {
		other := h.store.addSession("other", false)
		one := do(t.Context(), t, h.handler, http.MethodGet,
			"/api/v1/sessions/"+other.ID.String()+"/messages/"+all[0].q.ID.String(), bearer("other"), "")
		if one.code != 404 {
			t.Errorf("got %d %s", one.code, one.raw)
		}
	})
	t.Run("database errors", func(t *testing.T) {
		h.store.fail["Messages"], h.store.fail["Question"] = errors.New("boom"), errors.New("boom")
		for _, p := range []string{h.messagesPath(), path(all[0].q.ID.String())} {
			if one := h.get(p); one.code != 503 || one.details()["dependency"] != "postgres" {
				t.Errorf("%s: got %d %s", p, one.code, one.raw)
			}
		}
	})
}
