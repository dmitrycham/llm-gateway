package anthropictest_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic/anthropictest"
)

const mockKey = "sk-ant-mock-marker-51c2"

// validBody is a request the mock accepts; each case changes one part of it.
const validBody = `{"model":"claude-test","max_tokens":64,` +
	`"system":[{"type":"text","text":"Be brief."}],` +
	`"messages":[{"role":"user","content":"hello"}]}`

func validHeaders() http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+mockKey)
	h.Set("Anthropic-Version", "2023-06-01")
	h.Set("Content-Type", "application/json")
	return h
}

func serve(t *testing.T, srv *anthropictest.Server, h http.Header, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/messages", strings.NewReader(body))
	r.Header = h
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

type errorReply struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// The mock refuses what the real API refuses, so the adapter tests catch a request the
// API would reject. The key may come in either credential header the API accepts.
func TestRequestChecks(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     func(http.Header)
		body       string
		wantStatus int
		wantType   string
		wantInMsg  string
	}{
		{name: "bearer key", wantStatus: http.StatusOK},
		{
			name: "x-api-key only",
			header: func(h http.Header) {
				h.Del("Authorization")
				h.Set("X-Api-Key", mockKey)
			},
			wantStatus: http.StatusOK,
		},
		{
			name:       "no credentials",
			header:     func(h http.Header) { h.Del("Authorization") },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "empty bearer token",
			header:     func(h http.Header) { h.Set("Authorization", "Bearer  ") },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name: "blank x-api-key",
			header: func(h http.Header) {
				h.Del("Authorization")
				h.Set("X-Api-Key", " ")
			},
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "basic authorization",
			header:     func(h http.Header) { h.Set("Authorization", "Basic Zm9v") },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "bearer without a space",
			header:     func(h http.Header) { h.Set("Authorization", "Bearerxyz") },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "bearer with an empty token",
			header:     func(h http.Header) { h.Set("Authorization", "Bearer ") },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "bearer alone",
			header:     func(h http.Header) { h.Set("Authorization", "Bearer") },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "bearer with a tab token",
			header:     func(h http.Header) { h.Set("Authorization", "Bearer \t") },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "lower-case bearer scheme",
			header:     func(h http.Header) { h.Set("Authorization", "bearer "+mockKey) },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "key without a scheme",
			header:     func(h http.Header) { h.Set("Authorization", mockKey) },
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "two spaces before the token",
			header:     func(h http.Header) { h.Set("Authorization", "Bearer  "+mockKey) },
			wantStatus: http.StatusOK,
		},
		{
			name: "x-api-key beside basic authorization",
			header: func(h http.Header) {
				h.Set("Authorization", "Basic Zm9v")
				h.Set("X-Api-Key", mockKey)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "blank x-api-key beside basic authorization",
			header: func(h http.Header) {
				h.Set("Authorization", "Basic Zm9v")
				h.Set("X-Api-Key", "   ")
			},
			wantStatus: http.StatusUnauthorized, wantType: "authentication_error", wantInMsg: "credentials",
		},
		{
			name:       "blank x-api-key beside a bearer key",
			header:     func(h http.Header) { h.Set("X-Api-Key", "   ") },
			wantStatus: http.StatusOK,
		},
		{
			name:       "no anthropic-version",
			header:     func(h http.Header) { h.Del("Anthropic-Version") },
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "anthropic-version",
		},
		{
			name:       "invalid JSON",
			body:       `{"model":`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error",
		},
		{
			name:       "no max_tokens",
			body:       `{"model":"claude-test","messages":[{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "max_tokens",
		},
		{
			name:       "max_tokens zero",
			body:       `{"model":"claude-test","max_tokens":0,"messages":[{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "max_tokens",
		},
		{
			name:       "no model",
			body:       `{"max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "model",
		},
		{
			name:       "no messages",
			body:       `{"model":"claude-test","max_tokens":64,"messages":[]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "messages",
		},
		{
			name: "system role inside messages",
			body: `{"model":"claude-test","max_tokens":64,"messages":[` +
				`{"role":"system","content":"Be brief."},{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "role",
		},
		{
			name: "developer role inside messages",
			body: `{"model":"claude-test","max_tokens":64,"messages":[` +
				`{"role":"developer","content":"Be brief."},{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "role",
		},
		{
			name: "assistant prefill",
			body: `{"model":"claude-test","max_tokens":64,"messages":[` +
				`{"role":"user","content":"hello"},{"role":"assistant","content":"Sure,"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "last message",
		},
		{
			name:       "temperature",
			body:       `{"model":"claude-test","max_tokens":64,"temperature":0.5,"messages":[{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "temperature",
		},
		{
			name:       "top_p",
			body:       `{"model":"claude-test","max_tokens":64,"top_p":0.9,"messages":[{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "top_p",
		},
		{
			name:       "top_k",
			body:       `{"model":"claude-test","max_tokens":64,"top_k":5,"messages":[{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "top_k",
		},
		{
			name: "thinking",
			body: `{"model":"claude-test","max_tokens":64,"thinking":{"type":"adaptive"},` +
				`"messages":[{"role":"user","content":"hello"}]}`,
			wantStatus: http.StatusBadRequest, wantType: "invalid_request_error", wantInMsg: "thinking",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := validHeaders()
			if tc.header != nil {
				tc.header(h)
			}
			body := tc.body
			if body == "" {
				body = validBody
			}
			srv := anthropictest.New()
			w := serve(t, srv, h, body)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", w.Code, tc.wantStatus, w.Body)
			}
			if got := w.Header().Get("request-id"); got != anthropictest.RequestID {
				t.Errorf("request-id = %q, want %q", got, anthropictest.RequestID)
			}
			if strings.Contains(w.Body.String(), mockKey) {
				t.Error("the reply repeats the key")
			}
			for name, vals := range w.Header() {
				for _, v := range vals {
					if strings.Contains(v, mockKey) {
						t.Errorf("reply header %s repeats the key", name)
					}
				}
			}
			if srv.Requests() != 1 {
				t.Errorf("Requests() = %d, want 1", srv.Requests())
			}
			if last, ok := srv.LastRequest(); !ok || string(last.Body) != body {
				t.Errorf("LastRequest() = %q, %v; want the body sent", last.Body, ok)
			}
			if tc.wantStatus == http.StatusOK {
				return
			}
			var reply errorReply
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatalf("decode error reply %s: %v", w.Body, err)
			}
			if reply.Type != "error" || reply.Error.Type != tc.wantType {
				t.Errorf("reply = %+v, want an error of type %s", reply, tc.wantType)
			}
			if !strings.Contains(reply.Error.Message, tc.wantInMsg) {
				t.Errorf("message = %q, want it to mention %q", reply.Error.Message, tc.wantInMsg)
			}
		})
	}
}

// A regular request gets one Message built from the answer stream: the text without the
// thinking block, end_turn and the documented usage.
func TestRegularAnswer(t *testing.T) {
	srv := anthropictest.New()
	w := serve(t, srv, validHeaders(), validBody)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", w.Code, w.Body)
	}
	var msg struct {
		Model      string `json:"model"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil {
		t.Fatalf("decode %s: %v", w.Body, err)
	}
	var text strings.Builder
	for _, b := range msg.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	if want := anthropictest.AnswerPrefix + "hello"; text.String() != want {
		t.Errorf("text = %q, want %q", text.String(), want)
	}
	if msg.StopReason != "end_turn" || msg.Model != "claude-test" {
		t.Errorf("stop_reason %q, model %q; want end_turn, claude-test", msg.StopReason, msg.Model)
	}
	u := msg.Usage
	if u.InputTokens != anthropictest.InputTokens || u.OutputTokens != anthropictest.OutputTokens ||
		u.CacheCreationInputTokens != anthropictest.CacheWriteTokens || u.CacheReadInputTokens != anthropictest.CacheReadTokens {
		t.Errorf("usage = %+v, want %d/%d/%d/%d", u, anthropictest.InputTokens, anthropictest.OutputTokens,
			anthropictest.CacheWriteTokens, anthropictest.CacheReadTokens)
	}
}

// The user's text and the model fill the fixture's placeholders in one pass: a placeholder
// name inside the user's text or the model is sent back as written, never filled again,
// and JSON characters stay escaped. Both response modes.
func TestPlaceholdersFilledOnce(t *testing.T) {
	cases := map[string]struct{ text, model string }{
		"model placeholder in the text": {text: "__MODEL__", model: "claude-test"},
		"text placeholder in the text":  {text: "__TEXT__ twice __TEXT__", model: "claude-test"},
		"both in the text":              {text: "__MODEL__ and __TEXT__", model: "claude-test"},
		"text placeholder in the model": {text: "hello", model: "claude-__TEXT__"},
		"model placeholder in model":    {text: "hello", model: "__MODEL__"},
		"JSON characters":               {text: `say "hi" \ __MODEL__` + "\n", model: `m"x\__TEXT__`},
	}
	for name, tc := range cases {
		for _, stream := range []bool{false, true} {
			mode := "regular"
			if stream {
				mode = "stream"
			}
			t.Run(name+", "+mode, func(t *testing.T) {
				req, err := json.Marshal(map[string]any{
					"model": tc.model, "max_tokens": 64, "stream": stream,
					"messages": []map[string]string{{"role": "user", "content": tc.text}},
				})
				if err != nil {
					t.Fatal(err)
				}
				w := serve(t, anthropictest.New(), validHeaders(), string(req))
				if w.Code != http.StatusOK {
					t.Fatalf("status = %d; body %s", w.Code, w.Body)
				}
				var text, model string
				if stream {
					text, model = streamAnswer(t, w.Body.String())
				} else {
					text, model = regularAnswer(t, w.Body.Bytes())
				}
				if want := anthropictest.AnswerPrefix + tc.text; text != want {
					t.Errorf("text = %q, want %q", text, want)
				}
				if model != tc.model {
					t.Errorf("model = %q, want %q", model, tc.model)
				}
			})
		}
	}
}

// regularAnswer returns the text blocks joined and the model of a Message.
func regularAnswer(t *testing.T, body []byte) (text, model string) {
	t.Helper()
	var msg struct {
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(body, &msg); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	var b strings.Builder
	for _, c := range msg.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String(), msg.Model
}

// streamAnswer returns the text deltas joined and the model of message_start; every data
// line must be valid JSON.
func streamAnswer(t *testing.T, body string) (text, model string) {
	t.Helper()
	var b strings.Builder
	for line := range strings.Lines(body) {
		data, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data:")
		if !ok {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Model string `json:"model"`
			} `json:"message"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(data)), &ev); err != nil {
			t.Fatalf("data line %q: %v", data, err)
		}
		switch {
		case ev.Type == "message_start":
			model = ev.Message.Model
		case ev.Type == "content_block_delta" && ev.Delta.Type == "text_delta":
			b.WriteString(ev.Delta.Text)
		}
	}
	return b.String(), model
}

// Every status scenario answers with its status, error type and request-id; 429 adds
// retry-after.
func TestStatusScenarios(t *testing.T) {
	for _, tc := range []struct {
		scenario   string
		status     int
		errType    string
		retryAfter string
	}{
		{anthropictest.ScenarioStatus429, http.StatusTooManyRequests, "rate_limit_error", "7"},
		{anthropictest.ScenarioStatus500, http.StatusInternalServerError, "api_error", ""},
		{anthropictest.ScenarioStatus529, 529, "overloaded_error", ""},
		{anthropictest.ScenarioStatus401, http.StatusUnauthorized, "authentication_error", ""},
		{anthropictest.ScenarioStatus400, http.StatusBadRequest, "invalid_request_error", ""},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			body := `{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"` + tc.scenario + `"}]}`
			w := serve(t, anthropictest.New(), validHeaders(), body)
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d", w.Code, tc.status)
			}
			if got := w.Header().Get("retry-after"); got != tc.retryAfter {
				t.Errorf("retry-after = %q, want %q", got, tc.retryAfter)
			}
			if got := w.Header().Get("request-id"); got != anthropictest.RequestID {
				t.Errorf("request-id = %q, want %q", got, anthropictest.RequestID)
			}
			var reply errorReply
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatalf("decode %s: %v", w.Body, err)
			}
			if reply.Error.Type != tc.errType {
				t.Errorf("error type = %q, want %q", reply.Error.Type, tc.errType)
			}
		})
	}
}

// scenarioBody is a request whose user message is the scenario.
func scenarioBody(scenario string, stream bool) string {
	return fmt.Sprintf(`{"model":"claude-test","max_tokens":64,"stream":%t,"messages":[{"role":"user","content":%q}]}`,
		stream, scenario)
}

// The non-JSON scenarios stream the events up to an error event whose data is not JSON.
func TestNonJSONErrorScenarioStream(t *testing.T) {
	for scenario, want := range map[string][]string{
		anthropictest.ScenarioErrorInvalidJSONBeforeFirst: {"ping", "error"},
		anthropictest.ScenarioErrorInvalidJSONAfterFirst: {
			"message_start", "content_block_start", "content_block_delta", "error",
		},
	} {
		t.Run(scenario, func(t *testing.T) {
			w := serve(t, anthropictest.New(), validHeaders(), scenarioBody(scenario, true))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", w.Code, w.Body)
			}
			if got := w.Header().Get("Content-Type"); got != "text/event-stream" {
				t.Errorf("Content-Type = %q, want text/event-stream", got)
			}
			var names, data []string
			for line := range strings.Lines(w.Body.String()) {
				line = strings.TrimRight(line, "\r\n")
				if v, ok := strings.CutPrefix(line, "event: "); ok {
					names = append(names, v)
				}
				if v, ok := strings.CutPrefix(line, "data: "); ok {
					data = append(data, v)
				}
			}
			if !slices.Equal(names, want) || len(data) != len(want) {
				t.Fatalf("events = %q with %d data lines, want %q; body %s", names, len(data), want, w.Body)
			}
			last := data[len(data)-1]
			if json.Valid([]byte(last)) || !strings.Contains(last, anthropictest.RawEventText) {
				t.Errorf("error data = %q, want non-JSON text with %q", last, anthropictest.RawEventText)
			}
			for _, d := range data[:len(data)-1] {
				if !json.Valid([]byte(d)) {
					t.Errorf("data %q before the error is not JSON", d)
				}
			}
		})
	}
}

// A regular request with a non-JSON scenario is a plain 500 without any of the raw data.
func TestNonJSONErrorScenarioRegular(t *testing.T) {
	for _, scenario := range []string{
		anthropictest.ScenarioErrorInvalidJSONBeforeFirst, anthropictest.ScenarioErrorInvalidJSONAfterFirst,
	} {
		t.Run(scenario, func(t *testing.T) {
			w := serve(t, anthropictest.New(), validHeaders(), scenarioBody(scenario, false))
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500; body %s", w.Code, w.Body)
			}
			var reply errorReply
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatalf("decode %s: %v", w.Body, err)
			}
			if reply.Type != "error" || reply.Error.Type != "api_error" || reply.Error.Message != "Internal server error" {
				t.Errorf("reply = %+v, want api_error Internal server error", reply)
			}
			for _, leak := range []string{anthropictest.RawEventText, "upstream proxy failure"} {
				if strings.Contains(w.Body.String(), leak) {
					t.Errorf("body holds %q: %s", leak, w.Body)
				}
			}
		})
	}
}

// Only POST /v1/messages exists.
func TestUnknownRoute(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/messages"},
		{http.MethodPost, "/v1/complete"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			srv := anthropictest.New()
			r := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(validBody))
			r.Header = validHeaders()
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404", w.Code)
			}
			if srv.Requests() != 0 {
				t.Errorf("Requests() = %d, want 0", srv.Requests())
			}
		})
	}
}
