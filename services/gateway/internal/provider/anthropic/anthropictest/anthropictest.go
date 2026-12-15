// Package anthropictest is a mock Claude API: POST /v1/messages, regular and streaming,
// with scenarios for every answer and fault the adapter maps. The adapter tests use it,
// and cmd/mockclaude serves it for the OpenAI SDK contract test in Compose.
//
// The last user message picks the scenario: text without the "mock:" prefix gets the
// normal answer, "mock:<name>" one of the scenarios in the README ("Mock Claude server").
// The SSE sequences are hand-written in the documented Claude format (testdata/*.sse);
// the live test of the adapter checks the format against a real server.
//
// The server checks requests the way the real API does: max_tokens is required, the
// system prompt is top-level, temperature, top_p, top_k and thinking are refused (the
// gateway never sends them), and a credential and anthropic-version are required. Answers
// never repeat a header value, so the key cannot appear in one.
package anthropictest

import (
	"bufio"
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Scenario names: the text of the last user message.
const (
	ScenarioStopSequence                = "mock:stop-sequence"
	ScenarioMaxTokens                   = "mock:max-tokens"
	ScenarioContextWindow               = "mock:context-window"
	ScenarioRefusal                     = "mock:refusal"
	ScenarioPauseTurn                   = "mock:pause-turn"
	ScenarioUnknownStop                 = "mock:unknown-stop"
	ScenarioThinkingOnly                = "mock:thinking-only"
	ScenarioToolUse                     = "mock:tool-use"
	ScenarioCutBeforeFirst              = "mock:cut-before-first"
	ScenarioCutAfterFirst               = "mock:cut-after-first"
	ScenarioErrorBeforeFirst            = "mock:error-before-first"
	ScenarioErrorAfterFirst             = "mock:error-after-first"
	ScenarioErrorInvalidJSONBeforeFirst = "mock:error-invalid-json-before-first"
	ScenarioErrorInvalidJSONAfterFirst  = "mock:error-invalid-json-after-first"
	ScenarioNoStop                      = "mock:no-stop"
	ScenarioStatus429                   = "mock:status-429"
	ScenarioStatus500                   = "mock:status-500"
	ScenarioStatus529                   = "mock:status-529"
	ScenarioStatus401                   = "mock:status-401"
	ScenarioStatus400                   = "mock:status-400"
	ScenarioSlow                        = "mock:slow"
)

// RawEventText is in the data of the non-JSON error events; it must never reach an error or a log.
const RawEventText = "mock-raw-event-text"

// Usage of the normal answer (and of every SSE scenario): input_tokens 11,
// cache_creation_input_tokens 5, cache_read_input_tokens 7, output_tokens 13.
const (
	InputTokens      = 11
	CacheWriteTokens = 5
	CacheReadTokens  = 7
	OutputTokens     = 13
)

// AnswerPrefix starts the normal answer: "Mock answer: <text of the last user message>".
const AnswerPrefix = "Mock answer: "

// RetryAfterSeconds is the retry-after header of ScenarioStatus429.
const RetryAfterSeconds = 7

// RequestID is the request-id header of every reply.
const RequestID = "req_mock_0001"

const scenarioPrefix = "mock:"

// Placeholders of the .sse files, replaced with JSON-escaped values.
const (
	placeholderText  = "__TEXT__"
	placeholderModel = "__MODEL__"
)

//go:embed testdata/*.sse
var sseFiles embed.FS

// stream is how a scenario answers: the SSE file, and whether the connection is cut after
// it (otherwise the response ends normally after the last event).
type stream struct {
	file string
	cut  bool
}

var streams = map[string]stream{
	"":                                  {file: "answer.sse"},
	ScenarioStopSequence:                {file: "stop-sequence.sse"},
	ScenarioMaxTokens:                   {file: "max-tokens.sse"},
	ScenarioContextWindow:               {file: "context-window.sse"},
	ScenarioRefusal:                     {file: "refusal.sse"},
	ScenarioPauseTurn:                   {file: "pause-turn.sse"},
	ScenarioUnknownStop:                 {file: "unknown-stop.sse"},
	ScenarioThinkingOnly:                {file: "thinking-only.sse"},
	ScenarioToolUse:                     {file: "tool-use.sse"},
	ScenarioCutBeforeFirst:              {file: "cut-before-first.sse", cut: true},
	ScenarioCutAfterFirst:               {file: "cut-after-first.sse", cut: true},
	ScenarioErrorBeforeFirst:            {file: "error-before-first.sse"},
	ScenarioErrorAfterFirst:             {file: "error-after-first.sse"},
	ScenarioErrorInvalidJSONBeforeFirst: {file: "error-invalid-json-before-first.sse"},
	ScenarioErrorInvalidJSONAfterFirst:  {file: "error-invalid-json-after-first.sse"},
	ScenarioNoStop:                      {file: "no-stop.sse"},
}

// statusError is a scenario answered with an HTTP error status.
type statusError struct {
	status  int
	errType string
	message string
}

var statusErrors = map[string]statusError{
	ScenarioStatus429: {http.StatusTooManyRequests, "rate_limit_error", "Number of requests has exceeded your rate limit"},
	ScenarioStatus500: {http.StatusInternalServerError, "api_error", "Internal server error"},
	ScenarioStatus529: {529, "overloaded_error", "Overloaded"},
	ScenarioStatus401: {http.StatusUnauthorized, "authentication_error", "invalid x-api-key"},
	ScenarioStatus400: {http.StatusBadRequest, "invalid_request_error", "messages: at least one message is required"},
}

// Request is a request the server received.
type Request struct {
	Header http.Header
	Body   []byte
}

// Server is the mock Claude API. The zero value is not usable; call New.
type Server struct {
	mu       sync.Mutex
	last     *Request
	requests int
}

// New returns a mock Claude API server.
func New() *Server { return &Server{} }

// LastRequest returns the last request the server received, and false when there was none.
func (s *Server) LastRequest() (Request, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last == nil {
		return Request{}, false
	}
	return Request{Header: s.last.Header.Clone(), Body: bytes.Clone(s.last.Body)}, true
}

// Requests returns how many requests the server received.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests
}

// wireRequest is the part of a Messages request the server reads.
type wireRequest struct {
	Model     string        `json:"model"`
	MaxTokens *int          `json:"max_tokens"`
	Stream    bool          `json:"stream"`
	Messages  []wireMessage `json:"messages"`
}

type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// refusedFields are request fields the gateway must never send to Claude.
var refusedFields = []string{"temperature", "top_p", "top_k", "thinking"}

// ServeHTTP serves POST /v1/messages. A cut scenario aborts the connection with
// http.ErrAbortHandler, so it needs a real http.Server (not a ResponseRecorder).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("request-id", RequestID)
	if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
		writeError(w, http.StatusNotFound, "not_found_error", "Not found")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "could not read the body")
		return
	}
	s.mu.Lock()
	s.last = &Request{Header: r.Header.Clone(), Body: body}
	s.requests++
	s.mu.Unlock()

	req, errMsg := check(r.Header, body)
	if errMsg != "" {
		status, errType := http.StatusBadRequest, "invalid_request_error"
		if errMsg == errNoCredentials {
			status, errType = http.StatusUnauthorized, "authentication_error"
		}
		writeError(w, status, errType, errMsg)
		return
	}

	text := lastUserText(req.Messages)
	scenario := ""
	if strings.HasPrefix(strings.TrimSpace(text), scenarioPrefix) {
		scenario = strings.TrimSpace(text)
	}
	if se, ok := statusErrors[scenario]; ok {
		if scenario == ScenarioStatus429 {
			w.Header().Set("retry-after", fmt.Sprint(RetryAfterSeconds))
		}
		writeError(w, se.status, se.errType, se.message)
		return
	}
	if scenario == ScenarioSlow {
		s.slow(w, r, req)
		return
	}
	spec, ok := streams[scenario]
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "unknown mock scenario")
		return
	}
	events, err := load(spec.file, text, req.Model)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "mock: "+err.Error())
		return
	}
	if req.Stream {
		serveStream(w, events, spec.cut)
		return
	}
	serveMessage(w, events, spec.cut)
}

const errNoCredentials = "missing credentials: set the x-api-key or the Authorization header"

// check validates a request as the real API would, and returns the error message of a
// refused one.
func check(h http.Header, body []byte) (wireRequest, string) {
	if !hasCredential(h) {
		return wireRequest{}, errNoCredentials
	}
	if h.Get("anthropic-version") == "" {
		return wireRequest{}, "anthropic-version: header is required"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return wireRequest{}, "invalid JSON body"
	}
	for _, f := range refusedFields {
		if _, ok := fields[f]; ok {
			return wireRequest{}, f + ": the mock refuses this field; the gateway must not send it"
		}
	}
	var req wireRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return wireRequest{}, "invalid request body"
	}
	if req.MaxTokens == nil {
		return wireRequest{}, "max_tokens: field required"
	}
	if *req.MaxTokens < 1 {
		return wireRequest{}, "max_tokens: must be at least 1"
	}
	if req.Model == "" {
		return wireRequest{}, "model: field required"
	}
	if len(req.Messages) == 0 {
		return wireRequest{}, "messages: at least one message is required"
	}
	for i, m := range req.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			return wireRequest{}, fmt.Sprintf("messages.%d.role: must be user or assistant (the system prompt is top-level)", i)
		}
	}
	if req.Messages[len(req.Messages)-1].Role != "user" {
		// The current models refuse an assistant prefill.
		return wireRequest{}, "messages: the last message must have the user role"
	}
	return req, ""
}

// hasCredential reports a non-blank x-api-key, or an Authorization header of exactly
// "Bearer " followed by a non-blank token. The real API accepts the key in either header;
// the SDK sends "Authorization: Bearer".
func hasCredential(h http.Header) bool {
	if strings.TrimSpace(h.Get("x-api-key")) != "" {
		return true
	}
	token, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	return ok && strings.TrimSpace(token) != ""
}

// lastUserText returns the text of the last user message: a string content, or its text
// blocks joined.
func lastUserText(msgs []wireMessage) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		var s string
		if json.Unmarshal(msgs[i].Content, &s) == nil {
			return s
		}
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(msgs[i].Content, &blocks) != nil {
			return ""
		}
		var b strings.Builder
		for _, bl := range blocks {
			if bl.Type == "text" {
				b.WriteString(bl.Text)
			}
		}
		return b.String()
	}
	return ""
}

// event is one SSE event of a scenario.
type event struct {
	name string
	data string
}

// load reads an .sse file, drops its comment lines, and fills in the placeholders.
func load(file, text, model string) ([]event, error) {
	raw, err := sseFiles.ReadFile("testdata/" + file)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	// One pass, so a placeholder inside the user's text is not replaced again.
	fill := strings.NewReplacer(placeholderText, jsonEscape(text), placeholderModel, jsonEscape(model))
	var (
		events []event
		cur    event
	)
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, ":"):
			continue
		case line == "":
			if cur.name != "" || cur.data != "" {
				events = append(events, cur)
			}
			cur = event{}
		case strings.HasPrefix(line, "event:"):
			cur.name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			cur.data += fill.Replace(data)
		}
	}
	if cur.name != "" || cur.data != "" {
		events = append(events, cur)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	return events, nil
}

// jsonEscape returns s as the inside of a JSON string.
func jsonEscape(s string) string {
	b, _ := json.Marshal(s) //nolint:errchkjson // a string always marshals
	return string(b[1 : len(b)-1])
}

// serveStream sends the events, each flushed on its own, then cuts the connection when
// the scenario says so.
func serveStream(w http.ResponseWriter, events []event, cut bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	for _, ev := range events {
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data); err != nil {
			return
		}
		if err := rc.Flush(); err != nil {
			return
		}
	}
	if cut {
		// Closes the connection without ending the chunked body: the client sees an
		// unexpected EOF, as when a connection drops.
		panic(http.ErrAbortHandler)
	}
}

// serveMessage answers a regular request with the message the events build. An error
// event becomes an error reply with the matching status; a cut scenario cuts the
// connection before any reply.
func serveMessage(w http.ResponseWriter, events []event, cut bool) {
	msg, apiErr, err := fold(events)
	switch {
	case err != nil:
		writeError(w, http.StatusInternalServerError, "api_error", "mock: "+err.Error())
	case apiErr != nil:
		writeError(w, statusForType(apiErr.Type), apiErr.Type, apiErr.Message)
	case cut:
		panic(http.ErrAbortHandler)
	default:
		writeJSON(w, http.StatusOK, msg)
	}
}

type wireError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type wireEvent struct {
	Type         string         `json:"type"`
	Index        int            `json:"index"`
	Message      map[string]any `json:"message"`
	ContentBlock map[string]any `json:"content_block"`
	Delta        map[string]any `json:"delta"`
	Usage        map[string]any `json:"usage"`
	Error        *wireError     `json:"error"`
}

// fold builds the Message object of a regular reply from the stream events, as the API
// does: the same content, stop reason and usage.
func fold(events []event) (map[string]any, *wireError, error) {
	var (
		msg     map[string]any
		blocks  []map[string]any
		partial = map[int]string{}
	)
	for _, e := range events {
		if e.name == "error" && !json.Valid([]byte(e.data)) {
			// A non-JSON error event: a plain 500, as the real API answers a failed
			// regular request, without any part of the raw data.
			return nil, &wireError{Type: "api_error", Message: "Internal server error"}, nil
		}
		var ev wireEvent
		if err := json.Unmarshal([]byte(e.data), &ev); err != nil {
			return nil, nil, fmt.Errorf("decode %s event: %w", e.name, err)
		}
		switch ev.Type {
		case "message_start":
			msg = ev.Message
		case "content_block_start":
			blocks = append(blocks, ev.ContentBlock)
		case "content_block_delta":
			if ev.Index < 0 || ev.Index >= len(blocks) {
				return nil, nil, fmt.Errorf("delta for block %d", ev.Index)
			}
			b := blocks[ev.Index]
			switch ev.Delta["type"] {
			case "text_delta":
				b["text"] = fmt.Sprint(b["text"]) + fmt.Sprint(ev.Delta["text"])
			case "thinking_delta":
				b["thinking"] = fmt.Sprint(b["thinking"]) + fmt.Sprint(ev.Delta["thinking"])
			case "signature_delta":
				b["signature"] = ev.Delta["signature"]
			case "input_json_delta":
				partial[ev.Index] += fmt.Sprint(ev.Delta["partial_json"])
			}
		case "message_delta":
			if msg == nil {
				return nil, nil, fmt.Errorf("message_delta before message_start")
			}
			for k, v := range ev.Delta {
				msg[k] = v
			}
			usage, _ := msg["usage"].(map[string]any)
			if usage == nil {
				usage = map[string]any{}
			}
			for k, v := range ev.Usage {
				usage[k] = v
			}
			msg["usage"] = usage
		case "error":
			if ev.Error == nil {
				return nil, nil, fmt.Errorf("error event without an error")
			}
			return nil, ev.Error, nil
		}
	}
	if msg == nil {
		return nil, nil, fmt.Errorf("no message_start")
	}
	for i, js := range partial {
		var input any
		if err := json.Unmarshal([]byte(js), &input); err != nil {
			return nil, nil, fmt.Errorf("tool input of block %d: %w", i, err)
		}
		blocks[i]["input"] = input
	}
	content := make([]any, len(blocks))
	for i, b := range blocks {
		content[i] = b
	}
	msg["content"] = content
	return msg, nil, nil
}

// slow answers only when the client has gone: a stream gets message_start first, so the
// adapter's Stream returns and the test can Close it.
func (s *Server) slow(w http.ResponseWriter, r *http.Request, req wireRequest) {
	if req.Stream {
		events, err := load("answer.sse", "", req.Model)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "api_error", "mock: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", events[0].name, events[0].data)
		_ = http.NewResponseController(w).Flush()
	}
	<-r.Context().Done()
}

// writeError sends a Claude error reply.
func writeError(w http.ResponseWriter, status int, errType, message string) {
	writeJSON(w, status, map[string]any{
		"type":       "error",
		"error":      map[string]any{"type": errType, "message": message},
		"request_id": RequestID,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "mock: marshal", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// statusForType is the HTTP status of a Claude error type.
func statusForType(errType string) int {
	switch errType {
	case "invalid_request_error":
		return http.StatusBadRequest
	case "authentication_error":
		return http.StatusUnauthorized
	case "permission_error":
		return http.StatusForbidden
	case "not_found_error":
		return http.StatusNotFound
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "overloaded_error":
		return 529
	default:
		return http.StatusInternalServerError
	}
}
