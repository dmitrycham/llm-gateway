package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic/anthropictest"
)

const (
	model = "claude-test"
	// testKey is a marker: it must never show up in an error.
	testKey = "sk-ant-test-marker-7f3a9c0d"
	// waitLimit bounds every wait for the fake server; the tests never sleep.
	waitLimit = 5 * time.Second
)

func ptr[T any](v T) *T { return &v }

// memListener is an in-memory listener: the fake server needs no port (the sandbox
// and some CI runners forbid binding one), yet requests still go over real HTTP.
type memListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newMemListener() *memListener {
	return &memListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *memListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }

func (l *memListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// manualDeadline is a context whose deadline the test passes by hand with expire: from then
// on it reports context.DeadlineExceeded. Only expire ends it during the test; the cleanup
// cancels it so that nothing left blocked on it leaks. There is no timer here: a timer could
// end it as cancelled just before expire and win the once. Each wait in the test has its own
// waitLimit bound that fails the test instead.
type manualDeadline struct {
	done chan struct{}
	once sync.Once
	err  error // written before done is closed
}

func newManualDeadline(t *testing.T) *manualDeadline {
	t.Helper()
	c := &manualDeadline{done: make(chan struct{})}
	t.Cleanup(func() { c.end(context.Canceled) })
	return c
}

func (c *manualDeadline) end(err error) {
	c.once.Do(func() {
		c.err = err
		close(c.done)
	})
}

func (c *manualDeadline) expire() { c.end(context.DeadlineExceeded) }

func (c *manualDeadline) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *manualDeadline) Done() <-chan struct{}       { return c.done }
func (c *manualDeadline) Value(any) any               { return nil }

func (c *manualDeadline) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// fakeEnv is an adapter wired to h through an in-memory listener. entered gets a value when
// a request reaches h, gone when h has returned (also after a cut, which panics), and
// hosts records the Host of every request.
type fakeEnv struct {
	a       *Adapter
	entered chan struct{}
	gone    chan struct{}
	mu      sync.Mutex
	hosts   []string
}

func (e *fakeEnv) requestHosts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.hosts...)
}

// fake serves h as the Claude API at http://claude.test/ (the trailing slash must not
// double up in the path).
func fake(t *testing.T, h http.Handler) *fakeEnv {
	t.Helper()
	e := &fakeEnv{entered: make(chan struct{}, 16), gone: make(chan struct{}, 16)}
	l := newMemListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			e.mu.Lock()
			e.hosts = append(e.hosts, r.Host)
			e.mu.Unlock()
			defer func() {
				select {
				case e.gone <- struct{}{}:
				default:
				}
			}()
			select {
			case e.entered <- struct{}{}:
			default:
			}
			h.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: waitLimit,
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	e.a = New("http://claude.test/", testKey, &http.Transport{DialContext: l.dial})
	return e
}

// mockEnv is the adapter against the mock Claude server.
func mockEnv(t *testing.T) (*fakeEnv, *anthropictest.Server) {
	t.Helper()
	srv := anthropictest.New()
	return fake(t, srv), srv
}

// raw serves fn as the Claude API.
func raw(t *testing.T, fn http.HandlerFunc) *fakeEnv {
	t.Helper()
	return fake(t, fn)
}

// chatReq is a request whose last user message is text (the mock's scenario).
func chatReq(text string) provider.ChatRequest {
	return provider.ChatRequest{
		Model:                  model,
		Messages:               []provider.Message{{Role: provider.RoleUser, Content: text}},
		DefaultMaxOutputTokens: 1024,
	}
}

func drain(t *testing.T, s provider.ChatStream) (string, error) {
	t.Helper()
	var b strings.Builder
	for {
		c, err := s.Recv()
		if err != nil {
			return b.String(), err
		}
		b.WriteString(c)
	}
}

func asErr(t *testing.T, err error) *provider.Error {
	t.Helper()
	var pe *provider.Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is not a *provider.Error", err)
	}
	return pe
}

// lastBody returns the JSON body of the last request the mock received.
func lastBody(t *testing.T, srv *anthropictest.Server) (map[string]any, string) {
	t.Helper()
	req, ok := srv.LastRequest()
	if !ok {
		t.Fatal("the mock received no request")
	}
	var m map[string]any
	if err := json.Unmarshal(req.Body, &m); err != nil {
		t.Fatalf("request body %s: %v", req.Body, err)
	}
	return m, string(req.Body)
}

// contentText returns the text of a Claude content value: a string, or text blocks joined.
func contentText(t *testing.T, v any) string {
	t.Helper()
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, block := range c {
			m, _ := block.(map[string]any)
			if m["type"] != "text" {
				t.Errorf("content block %v, want a text block", block)
			}
			s, _ := m["text"].(string)
			b.WriteString(s)
		}
		return b.String()
	}
	t.Errorf("content %#v is neither a string nor a list of blocks", v)
	return ""
}

// sseWrite sends Claude SSE events, each "name|data", flushed one by one.
func sseWrite(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	for _, e := range events {
		name, data, _ := strings.Cut(e, "|")
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
		if f != nil {
			f.Flush()
		}
	}
}

const (
	evStart = `message_start|{"type":"message_start","message":{"id":"m","type":"message","role":"assistant",` +
		`"model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null,` +
		`"usage":{"input_tokens":20,"cache_creation_input_tokens":1,"cache_read_input_tokens":2,"output_tokens":1}}}`
	evStartNoUsage = `message_start|{"type":"message_start","message":{"id":"m","type":"message","role":"assistant",` +
		`"model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null}}`
	evTextStart = `content_block_start|{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	evText      = `content_block_delta|{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`
	evTextStop  = `content_block_stop|{"type":"content_block_stop","index":0}`
	evStop      = `message_stop|{"type":"message_stop"}`
)

func evDelta(stop, usage string) string {
	d := `message_delta|{"type":"message_delta","delta":{"stop_reason":` + stop + `,"stop_sequence":null}`
	if usage != "" {
		d += `,"usage":` + usage
	}
	return d + "}"
}

// System and developer messages become the top-level system prompt in order, the rest keep
// their order, and the catalog settings map to their Claude fields.
func TestRequestMapping(t *testing.T) {
	e, srv := mockEnv(t)
	req := provider.ChatRequest{
		Model: model,
		Messages: []provider.Message{
			{Role: provider.RoleSystem, Content: "rule one"},
			{Role: provider.RoleUser, Content: "first question"},
			{Role: provider.RoleDeveloper, Content: "rule two"},
			{Role: provider.RoleAssistant, Content: "first answer"},
			{Role: provider.RoleUser, Content: "hello"},
		},
		DefaultMaxOutputTokens: 2048,
		Stop:                   []string{"END", "STOP"},
		ReasoningEffort:        "high",
	}
	if _, err := e.a.Generate(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	got, body := lastBody(t, srv)
	if got["model"] != model || got["max_tokens"] != 2048.0 {
		t.Errorf("model %v, max_tokens %v; want %s and the catalog default 2048", got["model"], got["max_tokens"], model)
	}
	if s := contentText(t, got["system"]); s != "rule one\n\nrule two" {
		t.Errorf("system = %q, want both instructions joined with a blank line", s)
	}
	msgs, _ := got["messages"].([]any)
	wantMsgs := [][2]string{{"user", "first question"}, {"assistant", "first answer"}, {"user", "hello"}}
	if len(msgs) != len(wantMsgs) {
		t.Fatalf("messages = %v, want %d", msgs, len(wantMsgs))
	}
	for i, w := range wantMsgs {
		m, _ := msgs[i].(map[string]any)
		if m["role"] != w[0] || contentText(t, m["content"]) != w[1] {
			t.Errorf("messages[%d] = %v, want %s %q", i, m, w[0], w[1])
		}
	}
	if stops, _ := got["stop_sequences"].([]any); len(stops) != 2 || stops[0] != "END" || stops[1] != "STOP" {
		t.Errorf("stop_sequences = %v, want [END STOP]", got["stop_sequences"])
	}
	if oc, _ := got["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Errorf("output_config = %v, want effort high", got["output_config"])
	}
	if s, ok := got["stream"]; ok && s != false {
		t.Errorf("stream = %v on a regular call", s)
	}
	assertNoForbiddenFields(t, body)

	// The client's limit wins over the default; unset settings are not sent.
	plain := chatReq("hello")
	plain.MaxOutputTokens = ptr(50)
	s, err := e.a.Stream(t.Context(), plain)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := drain(t, s); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	got, body = lastBody(t, srv)
	if got["max_tokens"] != 50.0 || got["stream"] != true {
		t.Errorf("max_tokens %v, stream %v; want 50 and true", got["max_tokens"], got["stream"])
	}
	for _, k := range []string{"system", "stop_sequences", "output_config"} {
		if v, ok := got[k]; ok {
			t.Errorf("unset field %s was sent: %v", k, v)
		}
	}
	assertNoForbiddenFields(t, body)
}

// assertNoForbiddenFields checks that the body has none of the fields the gateway must
// never send to Claude.
func assertNoForbiddenFields(t *testing.T, body string) {
	t.Helper()
	for _, k := range []string{"temperature", "top_p", "top_k", "thinking", "cache_control", "seed", "presence_penalty",
		"frequency_penalty", `"name"`} {
		key := k
		if !strings.HasPrefix(key, `"`) {
			key = `"` + k + `"`
		}
		if strings.Contains(body, key) {
			t.Errorf("request body has %s: %s", k, body)
		}
	}
}

// A request the Claude API cannot take fails before any call, as a final provider_error.
func TestRequestRefusedBeforeCall(t *testing.T) {
	cases := map[string]func(*provider.ChatRequest){
		"temperature":        func(r *provider.ChatRequest) { r.Temperature = ptr(0.0) },
		"top_p":              func(r *provider.ChatRequest) { r.TopP = ptr(0.5) },
		"presence_penalty":   func(r *provider.ChatRequest) { r.PresencePenalty = ptr(1.0) },
		"frequency_penalty":  func(r *provider.ChatRequest) { r.FrequencyPenalty = ptr(1.0) },
		"seed":               func(r *provider.ChatRequest) { r.Seed = ptr(int64(1)) },
		"message name":       func(r *provider.ChatRequest) { r.Messages[0].Name = "ann" },
		"unknown role":       func(r *provider.ChatRequest) { r.Messages[0].Role = "tool" },
		"no max_tokens":      func(r *provider.ChatRequest) { r.DefaultMaxOutputTokens = 0 },
		"zero max_tokens":    func(r *provider.ChatRequest) { r.MaxOutputTokens = ptr(0) },
		"negative max_token": func(r *provider.ChatRequest) { r.MaxOutputTokens = ptr(-1) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e, srv := mockEnv(t)
			req := chatReq("hello")
			mutate(&req)
			_, genErr := e.a.Generate(t.Context(), req)
			s, streamErr := e.a.Stream(t.Context(), req)
			if s != nil {
				s.Close()
				t.Error("Stream returned a stream for a refused request")
			}
			for what, err := range map[string]error{"Generate": genErr, "Stream": streamErr} {
				if pe := asErr(t, err); pe.Class != provider.ClassProviderError || pe.Retryable || pe.Status != 0 {
					t.Errorf("%s error = %+v, want a final provider_error without a status", what, pe)
				}
			}
			if n := srv.Requests(); n != 0 {
				t.Errorf("the mock got %d requests, want none", n)
			}
		})
	}
}

// A final assistant message (prefill) goes out unchanged; the API refuses it with 400.
func TestAssistantPrefillRefusedByAPI(t *testing.T) {
	e, srv := mockEnv(t)
	req := chatReq("hello")
	req.Messages = append(req.Messages, provider.Message{Role: provider.RoleAssistant, Content: "Sure,"})
	_, err := e.a.Generate(t.Context(), req)
	if pe := asErr(t, err); pe.Class != provider.ClassProviderError || pe.Retryable || pe.Status != http.StatusBadRequest {
		t.Errorf("error = %+v, want a final provider_error with status 400", pe)
	}
	if n := srv.Requests(); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
}

// The key goes in a credential header, the API version is set, and no environment variable
// of the SDK changes the URL, the key or the headers.
func TestHeadersAndNoEnvironmentDefaults(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "env-api-key")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "env-auth-token")
	t.Setenv("ANTHROPIC_BASE_URL", "http://env-base-url.test")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Env-Header: leaked")
	e, srv := mockEnv(t)
	if _, err := e.a.Generate(t.Context(), chatReq("hello")); err != nil {
		t.Fatal(err)
	}
	req, ok := srv.LastRequest()
	if !ok {
		t.Fatal("no request")
	}
	h := req.Header
	// The Claude API accepts the key as "Authorization: Bearer <key>" or in X-Api-Key;
	// SDK v2.21.0 uses the first. Either is right, so the test accepts both.
	if h.Get("Authorization") != "Bearer "+testKey && h.Get("X-Api-Key") != testKey {
		t.Errorf("credential headers Authorization=%q X-Api-Key=%q, want the configured key",
			h.Get("Authorization"), h.Get("X-Api-Key"))
	}
	// The key goes only in a credential header: never in another header or the body.
	for name, vals := range h {
		if name == "Authorization" || name == "X-Api-Key" {
			continue
		}
		for _, v := range vals {
			if strings.Contains(v, testKey) {
				t.Errorf("header %s carries the key", name)
			}
		}
	}
	if strings.Contains(string(req.Body), testKey) {
		t.Error("the request body carries the key")
	}
	if h.Get("Anthropic-Version") == "" {
		t.Error("anthropic-version header missing")
	}
	for name, vals := range h {
		for _, v := range vals {
			if strings.Contains(v, "env-") || strings.Contains(v, "leaked") {
				t.Errorf("header %s: %q comes from the environment", name, v)
			}
		}
	}
	if hosts := e.requestHosts(); len(hosts) != 1 || hosts[0] != "claude.test" {
		t.Errorf("request hosts = %v, want claude.test (the configured base URL)", hosts)
	}
}

// Retries belong to the gateway: every call is one request, whatever the outcome.
func TestNoSDKRetry(t *testing.T) {
	for _, scenario := range []string{
		anthropictest.ScenarioStatus429, anthropictest.ScenarioStatus500, anthropictest.ScenarioStatus529,
		anthropictest.ScenarioCutBeforeFirst, anthropictest.ScenarioCutAfterFirst,
	} {
		t.Run(scenario, func(t *testing.T) {
			e, srv := mockEnv(t)
			if _, err := e.a.Generate(t.Context(), chatReq(scenario)); err == nil {
				t.Fatal("Generate succeeded, want an error")
			}
			if n := srv.Requests(); n != 1 {
				t.Errorf("Generate made %d requests, want 1", n)
			}
			s, err := e.a.Stream(t.Context(), chatReq(scenario))
			if err == nil {
				_, err = drain(t, s)
				s.Close()
			}
			if err == nil || errors.Is(err, io.EOF) {
				t.Fatalf("stream ended with %v, want an error", err)
			}
			if n := srv.Requests(); n != 2 {
				t.Errorf("Generate and Stream made %d requests, want 2", n)
			}
		})
	}
}

func TestGenerate(t *testing.T) {
	e, _ := mockEnv(t)
	res, err := e.a.Generate(t.Context(), chatReq("hello there"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != anthropictest.AnswerPrefix+"hello there" {
		t.Errorf("content = %q", res.Content)
	}
	if strings.Contains(res.Content, "thinking") || strings.Contains(res.Content, "never reach") {
		t.Errorf("content %q holds thinking text", res.Content)
	}
	if res.FinishReason != provider.FinishStop || res.Provider != "anthropic" || res.Model != model {
		t.Errorf("result = %+v", res)
	}
	wantUsage := provider.Usage{
		InputTokens: anthropictest.InputTokens, OutputTokens: anthropictest.OutputTokens,
		CacheWriteTokens: anthropictest.CacheWriteTokens, CacheReadTokens: anthropictest.CacheReadTokens,
	}
	if res.Usage != wantUsage || res.UsageSource != provider.UsageFromProvider {
		t.Errorf("usage = %+v (%s), want %+v (provider)", res.Usage, res.UsageSource, wantUsage)
	}
	if res.Latency <= 0 {
		t.Errorf("latency = %v, want it measured", res.Latency)
	}
}

// A reply without usage is unknown, not zero tokens.
func TestGenerateWithoutUsage(t *testing.T) {
	e := raw(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"m","type":"message","role":"assistant","model":"claude-test",`+
			`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null}`)
	})
	res, err := e.a.Generate(t.Context(), chatReq("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "ok" || res.UsageSource != provider.UsageUnknown || res.Usage != (provider.Usage{}) {
		t.Errorf("result = %+v, want content ok with unknown usage", res)
	}
}

func TestGenerateBadBody(t *testing.T) {
	e := raw(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"content": [`)
	})
	_, err := e.a.Generate(t.Context(), chatReq("hello"))
	if pe := asErr(t, err); pe.Retryable || pe.Class == provider.ClassTimeout || pe.Class == provider.ClassCancelled {
		t.Errorf("error = %+v, want a final error", pe)
	}
}

// A 200 whose JSON body is null decodes to no message and no error in the SDK. Generate must
// not panic on it: it is a final provider_error, not a success with empty content.
func TestGenerateNullBody(t *testing.T) {
	e := raw(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `null`)
	})
	res, err := e.a.Generate(t.Context(), chatReq("hello"))
	if err == nil {
		t.Fatalf("Generate = %+v, want an error", res)
	}
	pe := asErr(t, err)
	if pe.Class != provider.ClassProviderError || pe.Retryable || pe.NotSent || pe.RetryAfter != 0 {
		t.Errorf("error = %+v, want a final provider_error", pe)
	}
	if pe.Provider != "anthropic" {
		t.Errorf("provider = %q, want anthropic", pe.Provider)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Errorf("error holds the API key: %v", err)
	}
}

// Each stop reason, and each block the gateway cannot use, in a regular call and in a stream.
func TestStopReasons(t *testing.T) {
	cases := map[string]struct {
		finish string // "" means a final provider_error
		empty  bool   // the answer has no text
	}{
		"hello":                             {finish: provider.FinishStop},
		anthropictest.ScenarioStopSequence:  {finish: provider.FinishStop},
		anthropictest.ScenarioMaxTokens:     {finish: provider.FinishLength},
		anthropictest.ScenarioContextWindow: {finish: provider.FinishLength},
		anthropictest.ScenarioRefusal:       {finish: provider.FinishContentFilter},
		anthropictest.ScenarioThinkingOnly:  {finish: provider.FinishLength, empty: true},
		anthropictest.ScenarioPauseTurn:     {},
		anthropictest.ScenarioUnknownStop:   {},
		anthropictest.ScenarioToolUse:       {},
	}
	for scenario, tc := range cases {
		t.Run(scenario, func(t *testing.T) {
			e, _ := mockEnv(t)
			res, err := e.a.Generate(t.Context(), chatReq(scenario))
			switch {
			case tc.finish == "":
				if pe := asErr(t, err); pe.Class != provider.ClassProviderError || pe.Retryable || pe.Status != 0 {
					t.Errorf("Generate error = %+v, want a final provider_error", pe)
				}
			case err != nil:
				t.Fatalf("Generate = %v", err)
			default:
				if res.FinishReason != tc.finish || (res.Content == "") != tc.empty {
					t.Errorf("Generate = %+v, want finish %s, empty content %v", res, tc.finish, tc.empty)
				}
				if res.UsageSource != provider.UsageFromProvider || res.Usage.OutputTokens != anthropictest.OutputTokens {
					t.Errorf("Generate usage = %+v (%s)", res.Usage, res.UsageSource)
				}
			}

			s, err := e.a.Stream(t.Context(), chatReq(scenario))
			if err != nil {
				t.Fatalf("Stream = %v", err)
			}
			defer s.Close()
			text, err := drain(t, s)
			if tc.finish == "" {
				if !errors.Is(err, provider.ErrStreamBroken) {
					t.Fatalf("stream ended with %v, want ErrStreamBroken", err)
				}
				if pe := asErr(t, err); pe.Class != provider.ClassProviderError || pe.Retryable {
					t.Errorf("stream error = %+v, want a final provider_error", pe)
				}
				return
			}
			if !errors.Is(err, io.EOF) {
				t.Fatalf("stream ended with %v, want io.EOF", err)
			}
			got := s.Result()
			if got.FinishReason != tc.finish || got.Content != text || (text == "") != tc.empty {
				t.Errorf("stream text %q, result %+v; want finish %s, empty %v", text, got, tc.finish, tc.empty)
			}
		})
	}
}

func TestStream(t *testing.T) {
	e, _ := mockEnv(t)
	s, err := e.a.Stream(t.Context(), chatReq("hello there"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var chunks []string
	for {
		c, err := s.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, c)
	}
	if got := strings.Join(chunks, "|"); got != "Mock |answer: |hello there" {
		t.Errorf("chunks = %q, want the three text deltas only (no thinking, no empty deltas)", chunks)
	}
	if _, err := s.Recv(); !errors.Is(err, io.EOF) {
		t.Errorf("Recv after the end = %v, want io.EOF again", err)
	}
	res := s.Result()
	wantUsage := provider.Usage{
		InputTokens: anthropictest.InputTokens, OutputTokens: anthropictest.OutputTokens,
		CacheWriteTokens: anthropictest.CacheWriteTokens, CacheReadTokens: anthropictest.CacheReadTokens,
	}
	if res.Content != "Mock answer: hello there" || res.FinishReason != provider.FinishStop ||
		res.Provider != "anthropic" || res.Model != model {
		t.Errorf("result = %+v", res)
	}
	// message_start says output_tokens 1; the cumulative message_delta (13) replaces it.
	if res.Usage != wantUsage || res.UsageSource != provider.UsageFromProvider {
		t.Errorf("usage = %+v (%s), want %+v (provider)", res.Usage, res.UsageSource, wantUsage)
	}
}

// Counts of message_delta are cumulative and replace those of message_start; a count that
// message_delta leaves out keeps its message_start value.
func TestStreamUsage(t *testing.T) {
	cases := map[string]struct {
		events []string
		usage  provider.Usage
		source string
	}{
		"delta replaces every count": {
			events: []string{evStart, evTextStart, evText, evTextStop, evDelta(`"end_turn"`,
				`{"input_tokens":21,"cache_creation_input_tokens":3,"cache_read_input_tokens":4,"output_tokens":9}`), evStop},
			usage:  provider.Usage{InputTokens: 21, OutputTokens: 9, CacheWriteTokens: 3, CacheReadTokens: 4},
			source: provider.UsageFromProvider,
		},
		"delta with output only": {
			events: []string{evStart, evTextStart, evText, evTextStop, evDelta(`"end_turn"`, `{"output_tokens":9}`), evStop},
			usage:  provider.Usage{InputTokens: 20, OutputTokens: 9, CacheWriteTokens: 1, CacheReadTokens: 2},
			source: provider.UsageFromProvider,
		},
		"no usage anywhere": {
			events: []string{evStartNoUsage, evTextStart, evText, evTextStop, evDelta(`"end_turn"`, ""), evStop},
			source: provider.UsageUnknown,
		},
		"unknown event types are skipped": {
			events: []string{evStart, `future_event|{"type":"future_event"}`, evTextStart, evText, evTextStop,
				evDelta(`"end_turn"`, `{"output_tokens":9}`), evStop},
			usage:  provider.Usage{InputTokens: 20, OutputTokens: 9, CacheWriteTokens: 1, CacheReadTokens: 2},
			source: provider.UsageFromProvider,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := raw(t, func(w http.ResponseWriter, _ *http.Request) { sseWrite(w, tc.events...) })
			s, err := e.a.Stream(t.Context(), chatReq("hello"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if text, err := drain(t, s); text != "Hi" || !errors.Is(err, io.EOF) {
				t.Fatalf("stream = %q, %v; want Hi and io.EOF", text, err)
			}
			if res := s.Result(); res.Usage != tc.usage || res.UsageSource != tc.source {
				t.Errorf("usage = %+v (%s), want %+v (%s)", res.Usage, res.UsageSource, tc.usage, tc.source)
			}
		})
	}
}

// After the first delta a broken stream is final: content has been sent (spec §6.5).
func TestStreamBrokenAfterFirstDelta(t *testing.T) {
	cases := map[string]string{ // scenario: text in the error
		anthropictest.ScenarioCutAfterFirst:   "",
		anthropictest.ScenarioErrorAfterFirst: "overloaded_error",
		anthropictest.ScenarioNoStop:          "",
		anthropictest.ScenarioUnknownStop:     "mock_unknown_reason",
		anthropictest.ScenarioPauseTurn:       "pause_turn",

		anthropictest.ScenarioErrorInvalidJSONAfterFirst: "error event: invalid JSON",
	}
	for scenario, text := range cases {
		t.Run(scenario, func(t *testing.T) {
			e, _ := mockEnv(t)
			s, err := e.a.Stream(t.Context(), chatReq(scenario))
			if err != nil {
				t.Fatalf("Stream = %v, want the stream (the fault comes after message_start)", err)
			}
			defer s.Close()
			got, err := drain(t, s)
			if !strings.HasPrefix(got, "Mock") {
				t.Errorf("text before the fault = %q, want the first delta", got)
			}
			if !errors.Is(err, provider.ErrStreamBroken) {
				t.Fatalf("stream ended with %v, want ErrStreamBroken", err)
			}
			pe := asErr(t, err)
			if pe.Class != provider.ClassProviderError || pe.Retryable || pe.NotSent {
				t.Errorf("error = %+v, want a final provider_error", pe)
			}
			if !strings.Contains(err.Error(), text) {
				t.Errorf("error %q lacks %q", err, text)
			}
			// The error is kept for later calls.
			if _, again := s.Recv(); !errors.Is(again, provider.ErrStreamBroken) {
				t.Errorf("second Recv = %v, want the same broken stream", again)
			}
		})
	}
}

// Before the first delta a fault is classified as for a status, so the public route can
// answer with a JSON error and LGW-57 can retry; it still wraps ErrStreamBroken.
func TestStreamFaultBeforeFirstDelta(t *testing.T) {
	cases := map[string]struct {
		scenario  string       // a mock scenario, or "" for h
		h         http.Handler // a raw server
		class     provider.Class
		retryable bool
		notSent   bool
		status    int
		text      string
	}{
		"mock error-before-first (overloaded)": {
			scenario: anthropictest.ScenarioErrorBeforeFirst,
			class:    provider.ClassProviderUnavailable, retryable: true, notSent: true, status: 529, text: "overloaded_error",
		},
		"mock cut-before-first": {
			scenario: anthropictest.ScenarioCutBeforeFirst,
			class:    provider.ClassProviderError,
		},
		"mock tool-use block first": {
			scenario: anthropictest.ScenarioToolUse,
			class:    provider.ClassProviderError, text: "tool_use",
		},
		"rate_limit_error event": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, `error|{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
			}),
			class: provider.ClassRateLimited, retryable: true, notSent: true, status: 429, text: "rate_limit_error",
		},
		"api_error event": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, `error|{"type":"error","error":{"type":"api_error","message":"boom"}}`)
			}),
			class: provider.ClassProviderError, retryable: true, status: 500, text: "api_error",
		},
		"invalid_request_error event": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, `error|{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`)
			}),
			class: provider.ClassProviderError, status: 400, text: "invalid_request_error",
		},
		// Valid JSON is classified as before, whatever its shape: only non-JSON data is final.
		"JSON error event without an error type": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, `error|{"detail":"boom"}`)
			}),
			class: provider.ClassProviderError, retryable: true, status: 500, text: "claude api status 500",
		},
		"garbage event": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, `content_block_delta|{not json`)
			}),
			class: provider.ClassProviderError,
		},
		"non-JSON error event after message_start": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, "error|"+rawEventData)
			}),
			class: provider.ClassProviderError, text: "error event: invalid JSON",
		},
		"non-JSON error event after a ping": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, `ping|{"type":"ping"}`, "error|"+rawEventData)
			}),
			class: provider.ClassProviderError, text: "error event: invalid JSON",
		},
		"non-JSON error event after an empty text block start": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, evTextStart, "error|"+rawEventData)
			}),
			class: provider.ClassProviderError, text: "error event: invalid JSON",
		},
		"message_stop without a stop reason": {
			h: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				sseWrite(w, evStart, evStop)
			}),
			class: provider.ClassProviderError, text: "stop reason",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h, text := tc.h, "hello"
			if tc.scenario != "" {
				h, text = anthropictest.New(), tc.scenario
			}
			e := fake(t, h)
			s, err := e.a.Stream(t.Context(), chatReq(text))
			if err != nil {
				t.Fatalf("Stream = %v, want the stream (message_start arrived)", err)
			}
			defer s.Close()
			got, err := drain(t, s)
			if got != "" {
				t.Errorf("text = %q, want none", got)
			}
			if !errors.Is(err, provider.ErrStreamBroken) {
				t.Fatalf("stream ended with %v, want ErrStreamBroken", err)
			}
			pe := asErr(t, err)
			if pe.Class != tc.class || pe.Retryable != tc.retryable || pe.NotSent != tc.notSent || pe.Status != tc.status {
				t.Errorf("error = %+v, want class %s, retryable %v, not sent %v, status %d",
					pe, tc.class, tc.retryable, tc.notSent, tc.status)
			}
			if !strings.Contains(err.Error(), tc.text) {
				t.Errorf("error %q lacks %q", err, tc.text)
			}
		})
	}
}

// An error event before the first text delta stays retryable (the client saw nothing), but
// NotSent holds only while the provider has produced no output at all: once a content block
// started, thinking included, the provider did work it may bill, so an overload is no longer
// a refusal before any work (provider.Error.NotSent, gateway.yaml retryable 503).
func TestStreamOverloadAfterWork(t *testing.T) {
	const (
		thinkStart = `content_block_start|{"type":"content_block_start","index":0,` +
			`"content_block":{"type":"thinking","thinking":"","signature":""}}`
		think = `content_block_delta|{"type":"content_block_delta","index":0,` +
			`"delta":{"type":"thinking_delta","thinking":"Let me think."}}`
		signature = `content_block_delta|{"type":"content_block_delta","index":0,` +
			`"delta":{"type":"signature_delta","signature":"c2ln"}}`
		thinkStop     = `content_block_stop|{"type":"content_block_stop","index":0}`
		redactedStart = `content_block_start|{"type":"content_block_start","index":0,` +
			`"content_block":{"type":"redacted_thinking","data":"ZW5j"}}`
		ping        = `ping|{"type":"ping"}`
		overloaded  = `error|{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
		rateLimited = `error|{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`
	)
	cases := map[string]struct {
		events  []string
		class   provider.Class
		status  int
		notSent bool
	}{
		"overload after a thinking delta": {
			events: []string{evStart, thinkStart, think, overloaded},
			class:  provider.ClassProviderUnavailable, status: 529,
		},
		"overload after a whole thinking block": {
			events: []string{evStart, thinkStart, think, signature, thinkStop, overloaded},
			class:  provider.ClassProviderUnavailable, status: 529,
		},
		"overload after a thinking block start only": {
			events: []string{evStart, thinkStart, overloaded},
			class:  provider.ClassProviderUnavailable, status: 529,
		},
		"overload after redacted thinking": {
			events: []string{evStart, redactedStart, overloaded},
			class:  provider.ClassProviderUnavailable, status: 529,
		},
		"overload after an empty text block start": {
			events: []string{evStart, evTextStart, overloaded},
			class:  provider.ClassProviderUnavailable, status: 529,
		},
		"rate limit after thinking": {
			events: []string{evStart, thinkStart, think, rateLimited},
			class:  provider.ClassRateLimited, status: 429,
		},
		// No content yet: pings are keep-alives, not work, so the overload is still a refusal.
		"overload after pings only": {
			events: []string{evStart, ping, ping, overloaded},
			class:  provider.ClassProviderUnavailable, status: 529, notSent: true,
		},
		"rate limit after pings only": {
			events: []string{evStart, ping, ping, rateLimited},
			class:  provider.ClassRateLimited, status: 429, notSent: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := raw(t, func(w http.ResponseWriter, _ *http.Request) { sseWrite(w, tc.events...) })
			s, err := e.a.Stream(t.Context(), chatReq("hello"))
			if err != nil {
				t.Fatalf("Stream = %v, want the stream (message_start arrived)", err)
			}
			defer s.Close()
			got, err := drain(t, s)
			if got != "" {
				t.Errorf("text = %q, want none (thinking is never returned)", got)
			}
			if !errors.Is(err, provider.ErrStreamBroken) {
				t.Fatalf("stream ended with %v, want ErrStreamBroken", err)
			}
			pe := asErr(t, err)
			if pe.Class != tc.class || !pe.Retryable || pe.NotSent != tc.notSent || pe.Status != tc.status {
				t.Errorf("error = %+v, want class %s, retryable, not sent %v, status %d",
					pe, tc.class, tc.notSent, tc.status)
			}
			// The error is kept, with the same NotSent, for later calls.
			if _, again := s.Recv(); asErr(t, again).NotSent != tc.notSent {
				t.Errorf("second Recv = %+v, want not sent %v", again, tc.notSent)
			}
		})
	}
}

// A stream that does not begin with message_start is broken before any content.
func TestStreamMustStartWithMessageStart(t *testing.T) {
	e := raw(t, func(w http.ResponseWriter, _ *http.Request) { sseWrite(w, evTextStart, evText, evStop) })
	s, err := e.a.Stream(t.Context(), chatReq("hello"))
	if s != nil {
		s.Close()
	}
	if !errors.Is(err, provider.ErrStreamBroken) {
		t.Fatalf("Stream = %v, want ErrStreamBroken", err)
	}
	if pe := asErr(t, err); pe.Class != provider.ClassProviderError || pe.Retryable {
		t.Errorf("error = %+v, want a final provider_error", pe)
	}
}

// Every status of the error table, in a regular call and when a stream starts.
func TestStatusMapping(t *testing.T) {
	cases := []struct {
		scenario   string
		class      provider.Class
		retryable  bool
		notSent    bool
		status     int
		retryAfter time.Duration
		text       []string
	}{
		{
			anthropictest.ScenarioStatus429, provider.ClassRateLimited, true, true, 429, 7 * time.Second,
			[]string{"rate_limit_error"},
		},
		{anthropictest.ScenarioStatus500, provider.ClassProviderError, true, false, 500, 0, []string{"api_error"}},
		{anthropictest.ScenarioStatus529, provider.ClassProviderUnavailable, true, true, 529, 0, []string{"overloaded_error"}},
		{
			anthropictest.ScenarioStatus401, provider.ClassProviderError, false, false, 401, 0,
			[]string{"authentication_error", "credentials were rejected"},
		},
		{anthropictest.ScenarioStatus400, provider.ClassProviderError, false, false, 400, 0, []string{"invalid_request_error"}},
	}
	for _, c := range cases {
		t.Run(c.scenario, func(t *testing.T) {
			e, _ := mockEnv(t)
			_, genErr := e.a.Generate(t.Context(), chatReq(c.scenario))
			s, streamErr := e.a.Stream(t.Context(), chatReq(c.scenario))
			if s != nil {
				s.Close()
				t.Fatal("Stream returned a stream for an HTTP error")
			}
			for what, err := range map[string]error{"Generate": genErr, "Stream": streamErr} {
				pe := asErr(t, err)
				if pe.Class != c.class || pe.Retryable != c.retryable || pe.NotSent != c.notSent || pe.Status != c.status ||
					pe.RetryAfter != c.retryAfter || pe.Provider != "anthropic" {
					t.Errorf("%s error = %+v, want class %s, retryable %v, not sent %v, status %d, retry after %v",
						what, pe, c.class, c.retryable, c.notSent, c.status, c.retryAfter)
				}
				for _, s := range append([]string{anthropictest.RequestID}, c.text...) {
					if !strings.Contains(pe.Error(), s) {
						t.Errorf("%s error %q lacks %q", what, pe.Error(), s)
					}
				}
			}
		})
	}
}

// Statuses the mock has no scenario for, the Retry-After of a 529, the length limit of the
// provider's message, and a provider message that quotes the key.
func TestStatusMappingRaw(t *testing.T) {
	long := strings.Repeat("x", 300)
	cases := map[string]struct {
		status     int
		errType    string
		message    string
		retryAfter string
		class      provider.Class
		retryable  bool
		notSent    bool
		wantAfter  time.Duration
		want       []string
		wantNot    []string
	}{
		"403": {
			status: 403, errType: "permission_error", message: "no access", class: provider.ClassProviderError,
			want: []string{"credentials were rejected", "permission_error"},
		},
		"404": {status: 404, errType: "not_found_error", message: "model: claude-test", class: provider.ClassProviderError},
		"413": {status: 413, errType: "request_too_large", message: "too big", class: provider.ClassProviderError},
		"503": {status: 503, errType: "api_error", message: "down", class: provider.ClassProviderError, retryable: true},
		"504 timeout_error": {
			status: 504, errType: "timeout_error", message: "slow", class: provider.ClassProviderError, retryable: true,
		},
		"529 with retry-after": {
			status: 529, errType: "overloaded_error", message: "Overloaded", retryAfter: "3",
			class: provider.ClassProviderUnavailable, retryable: true, notSent: true, wantAfter: 3 * time.Second,
		},
		"429 without retry-after": {
			status: 429, errType: "rate_limit_error", message: "slow down", class: provider.ClassRateLimited, retryable: true,
			notSent: true,
		},
		"long message is cut to 200 characters": {
			status: 400, errType: "invalid_request_error", message: long, class: provider.ClassProviderError,
			want: []string{strings.Repeat("x", 200) + "…"}, wantNot: []string{strings.Repeat("x", 201)},
		},
		"message quoting the key": {
			status: 401, errType: "authentication_error", message: "invalid x-api-key " + testKey,
			class: provider.ClassProviderError, want: []string{"[redacted]"}, wantNot: []string{testKey},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := raw(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("request-id", "req_raw_1")
				if tc.retryAfter != "" {
					w.Header().Set("retry-after", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				b, _ := json.Marshal(map[string]any{
					"type": "error", "error": map[string]any{"type": tc.errType, "message": tc.message},
				})
				_, _ = w.Write(b)
			})
			_, genErr := e.a.Generate(t.Context(), chatReq("hello"))
			_, streamErr := e.a.Stream(t.Context(), chatReq("hello"))
			for what, err := range map[string]error{"Generate": genErr, "Stream": streamErr} {
				pe := asErr(t, err)
				if pe.Class != tc.class || pe.Retryable != tc.retryable || pe.NotSent != tc.notSent ||
					pe.Status != tc.status || pe.RetryAfter != tc.wantAfter {
					t.Errorf("%s error = %+v, want class %s, retryable %v, not sent %v, status %d, retry after %v",
						what, pe, tc.class, tc.retryable, tc.notSent, tc.status, tc.wantAfter)
				}
				for _, s := range append([]string{tc.errType, "req_raw_1"}, tc.want...) {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("%s error %q lacks %q", what, err, s)
					}
				}
				for _, s := range tc.wantNot {
					if strings.Contains(err.Error(), s) {
						t.Errorf("%s error %q holds %q", what, err, s)
					}
				}
			}
		})
	}
}

// The SDK error holds the request and the raw body, so it is never wrapped.
func TestSDKErrorNotWrapped(t *testing.T) {
	for _, scenario := range []string{
		anthropictest.ScenarioStatus401, anthropictest.ScenarioStatus529, anthropictest.ScenarioErrorBeforeFirst,
		anthropictest.ScenarioErrorAfterFirst,
	} {
		t.Run(scenario, func(t *testing.T) {
			e, _ := mockEnv(t)
			var errs []error
			if _, err := e.a.Generate(t.Context(), chatReq(scenario)); err != nil {
				errs = append(errs, err)
			}
			s, err := e.a.Stream(t.Context(), chatReq(scenario))
			if err == nil {
				_, err = drain(t, s)
				s.Close()
			}
			errs = append(errs, err)
			for _, err := range errs {
				var sdkErr *sdk.Error
				if errors.As(err, &sdkErr) {
					t.Errorf("error %v wraps the SDK error", err)
				}
				if strings.Contains(err.Error(), "http://claude.test") || strings.Contains(err.Error(), "POST") {
					t.Errorf("error %q holds the request", err)
				}
			}
		})
	}
}

// The Claude API never redirects, and Go would keep the key's header on a redirect to the same
// host even from https to http. So a 3xx is not followed: the call is one request and ends
// with a final provider_error that does not quote the Location.
func TestRedirectNotFollowed(t *testing.T) {
	const location = "http://claude.test/v1/messages-moved"
	for _, call := range []string{"Generate", "Stream"} {
		t.Run(call, func(t *testing.T) {
			e := raw(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, location, http.StatusTemporaryRedirect)
			})
			var err error
			if call == "Generate" {
				_, err = e.a.Generate(t.Context(), chatReq("hello"))
			} else {
				var s provider.ChatStream
				s, err = e.a.Stream(t.Context(), chatReq("hello"))
				if err == nil {
					s.Close()
					t.Fatal("Stream started, want the redirect as an error from Stream")
				}
			}
			pe := asErr(t, err)
			if pe.Class != provider.ClassProviderError || pe.Retryable || pe.NotSent {
				t.Errorf("error = %+v, want a final provider_error, not retryable, sent", pe)
			}
			if hosts := e.requestHosts(); len(hosts) != 1 {
				t.Errorf("%s made %d requests (hosts %v), want 1: the redirect must not be followed", call, len(hosts), hosts)
			}
			for _, s := range []string{location, "messages-moved", testKey} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("error %q holds %q", err, s)
				}
			}
		})
	}
}

func TestTransportErrors(t *testing.T) {
	t.Run("dial failure", func(t *testing.T) {
		l := newMemListener()
		l.Close() // nothing accepts connections
		a := New("http://claude.test", testKey, &http.Transport{DialContext: l.dial})
		_, genErr := a.Generate(t.Context(), chatReq("hello"))
		_, streamErr := a.Stream(t.Context(), chatReq("hello"))
		for what, err := range map[string]error{"Generate": genErr, "Stream": streamErr} {
			if pe := asErr(t, err); pe.Class != provider.ClassProviderUnavailable || !pe.Retryable || !pe.NotSent {
				t.Errorf("%s error = %+v, want a retryable provider_unavailable that was not sent", what, pe)
			}
			if errors.Is(err, provider.ErrStreamBroken) {
				t.Errorf("%s error = %v, want no ErrStreamBroken: nothing was streamed", what, err)
			}
		}
	})

	t.Run("reset after sending", func(t *testing.T) {
		e := raw(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			_ = conn.Close()
		})
		_, genErr := e.a.Generate(t.Context(), chatReq("hello"))
		_, streamErr := e.a.Stream(t.Context(), chatReq("hello"))
		for what, err := range map[string]error{"Generate": genErr, "Stream": streamErr} {
			if pe := asErr(t, err); pe.Class != provider.ClassProviderUnavailable || !pe.Retryable || pe.NotSent {
				t.Errorf("%s error = %+v, want a retryable provider_unavailable that may have been sent", what, pe)
			}
		}
	})

	// The deadline passes when the test says so: after the handler started for Generate,
	// after Stream returned for the stream. A clock deadline could pass during setup on a
	// loaded runner and test something else.
	t.Run("deadline", func(t *testing.T) {
		e, _ := mockEnv(t)
		ctx := newManualDeadline(t)
		errCh := make(chan error, 1)
		go func() {
			_, err := e.a.Generate(ctx, chatReq(anthropictest.ScenarioSlow))
			errCh <- err
		}()
		select {
		case <-e.entered:
		case <-time.After(waitLimit):
			t.Fatal("the request never reached the server")
		}
		ctx.expire()
		select {
		case err := <-errCh:
			if pe := asErr(t, err); pe.Class != provider.ClassTimeout || !pe.Retryable {
				t.Errorf("Generate past the deadline = %+v, want timeout", pe)
			}
		case <-time.After(waitLimit):
			t.Fatal("Generate did not return after the deadline")
		}

		ctx = newManualDeadline(t)
		type started struct {
			s   provider.ChatStream
			err error
		}
		startCh := make(chan started, 1)
		go func() {
			s, err := e.a.Stream(ctx, chatReq(anthropictest.ScenarioSlow))
			startCh <- started{s, err}
		}()
		var s provider.ChatStream
		select {
		case st := <-startCh:
			if st.err != nil {
				t.Fatalf("Stream = %v, want the stream (mock:slow sends message_start)", st.err)
			}
			s = st.s
		case <-time.After(waitLimit):
			// The cleanup cancels ctx, which ends the blocked Stream call.
			t.Fatal("Stream did not return (mock:slow sends message_start)")
		}
		defer s.Close()
		ctx.expire()
		drained := make(chan error, 1)
		go func() {
			_, err := drain(t, s)
			drained <- err
		}()
		select {
		case err := <-drained:
			if !errors.Is(err, provider.ErrStreamBroken) || asErr(t, err).Class != provider.ClassTimeout {
				t.Errorf("stream past the deadline = %v, want a broken stream with class timeout", err)
			}
		case <-time.After(waitLimit):
			t.Fatal("the stream did not end after the deadline")
		}
		for range 2 {
			select {
			case <-e.gone:
			case <-time.After(waitLimit):
				t.Fatal("the server never saw the request cancelled")
			}
		}
	})

	t.Run("cancel", func(t *testing.T) {
		e, _ := mockEnv(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := e.a.Generate(ctx, chatReq(anthropictest.ScenarioSlow))
			errCh <- err
		}()
		select {
		case <-e.entered:
		case <-time.After(waitLimit):
			t.Fatal("the request never reached the server")
		}
		cancel()
		select {
		case err := <-errCh:
			if pe := asErr(t, err); pe.Class != provider.ClassCancelled || pe.Retryable {
				t.Errorf("error = %+v, want a final cancelled", pe)
			}
		case <-time.After(waitLimit):
			t.Fatal("Generate did not return after cancel")
		}
		select {
		case <-e.gone:
		case <-time.After(waitLimit):
			t.Fatal("the server never saw the request cancelled")
		}
	})
}

// Close cancels the request, is safe twice, and Recv then reports the stream as closed.
func TestClose(t *testing.T) {
	e, _ := mockEnv(t)
	s, err := e.a.Stream(t.Context(), chatReq(anthropictest.ScenarioSlow))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	if _, err := s.Recv(); !errors.Is(err, errClosed) {
		t.Errorf("Recv after Close = %v, want errClosed", err)
	}
	select {
	case <-e.gone:
	case <-time.After(waitLimit):
		t.Fatal("Close did not stop the request at the server")
	}

	// Close after a complete stream keeps the result.
	s, err = e.a.Stream(t.Context(), chatReq("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drain(t, s); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if res := s.Result(); res.FinishReason != provider.FinishStop {
		t.Errorf("result after Close = %+v", res)
	}
}

// AC4: with a marker key, no outcome puts the key into an error.
func TestKeyNeverInErrors(t *testing.T) {
	scenarios := []string{
		"hello",
		anthropictest.ScenarioStatus429, anthropictest.ScenarioStatus500, anthropictest.ScenarioStatus529,
		anthropictest.ScenarioStatus401, anthropictest.ScenarioStatus400,
		anthropictest.ScenarioCutBeforeFirst, anthropictest.ScenarioCutAfterFirst,
		anthropictest.ScenarioErrorBeforeFirst, anthropictest.ScenarioErrorAfterFirst,
		anthropictest.ScenarioNoStop, anthropictest.ScenarioToolUse, anthropictest.ScenarioUnknownStop,
		anthropictest.ScenarioPauseTurn, anthropictest.ScenarioRefusal,
		anthropictest.ScenarioErrorInvalidJSONBeforeFirst, anthropictest.ScenarioErrorInvalidJSONAfterFirst,
	}
	e, _ := mockEnv(t)
	var errs []error
	for _, scenario := range scenarios {
		if _, err := e.a.Generate(t.Context(), chatReq(scenario)); err != nil {
			errs = append(errs, err)
		}
		s, err := e.a.Stream(t.Context(), chatReq(scenario))
		if err == nil {
			_, err = drain(t, s)
			s.Close()
		}
		if !errors.Is(err, io.EOF) {
			errs = append(errs, err)
		}
	}
	l := newMemListener()
	l.Close()
	if _, err := New("http://claude.test", testKey, &http.Transport{DialContext: l.dial}).Generate(t.Context(), chatReq("x")); err != nil {
		errs = append(errs, err)
	}
	if len(errs) < len(scenarios) {
		t.Fatalf("only %d errors, want at least %d", len(errs), len(scenarios))
	}
	for _, err := range errs {
		for e := err; e != nil; e = errors.Unwrap(e) {
			for _, s := range []string{e.Error(), fmt.Sprintf("%+v", e), fmt.Sprintf("%#v", e)} {
				if strings.Contains(s, testKey) {
					t.Errorf("error holds the key: %s", s)
				}
			}
		}
	}
}

// rawEventData is the data of an error event that is not JSON, as a broken proxy may send.
const rawEventData = "upstream proxy failure: <html>" + anthropictest.RawEventText + "</html>"

// wantNotPrinted checks every error of the tree of err, however it is printed, for secrets.
// It follows both forms of Unwrap: a broken stream wraps two errors at once.
func wantNotPrinted(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		return
	}
	for _, out := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
		for _, s := range secrets {
			if strings.Contains(out, s) {
				t.Errorf("error holds %q: %s", s, out)
			}
		}
	}
	switch u := err.(type) { //nolint:errorlint // walks the tree node by node
	case interface{ Unwrap() error }:
		wantNotPrinted(t, u.Unwrap(), secrets...)
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			wantNotPrinted(t, e, secrets...)
		}
	}
}

// wantInvalidEventError checks the broken stream of an error event that is not JSON: final,
// sent, without a status, and with the fixed text.
func wantInvalidEventError(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, provider.ErrStreamBroken) {
		t.Fatalf("error = %v, want ErrStreamBroken", err)
	}
	pe := asErr(t, err)
	if pe.Class != provider.ClassProviderError || pe.Retryable || pe.NotSent || pe.Status != 0 {
		t.Errorf("error = %+v, want a final provider_error, sent, without a status", pe)
	}
	if !strings.Contains(err.Error(), "error event: invalid JSON") {
		t.Errorf("error %q lacks the fixed text", err)
	}
}

// An error event that is not JSON and comes before message_start fails Stream itself. It
// must not be taken for a transport failure or for an API error with a type.
func TestStreamNonJSONErrorEventFirst(t *testing.T) {
	e, srv := mockEnv(t)
	s, err := e.a.Stream(t.Context(), chatReq(anthropictest.ScenarioErrorInvalidJSONBeforeFirst))
	if s != nil {
		s.Close()
		t.Error("Stream returned a stream, want only the error")
	}
	wantInvalidEventError(t, err)
	wantNotPrinted(t, err, anthropictest.RawEventText, "upstream proxy failure", testKey)
	if n := srv.Requests(); n != 1 {
		t.Errorf("requests = %d, want 1", n)
	}
}

// Whatever the data of a non-JSON error event holds, the key included, neither it nor the key
// reaches an error: as the first event, before the first text delta and after it.
func TestStreamNonJSONErrorEventData(t *testing.T) {
	const marker = "proxy-raw-marker"
	data := map[string]string{
		"echoed key":            marker + " x-api-key " + testKey,
		"truncated JSON":        `{"type":"error","error":{"type":"overloaded_error","message":"` + marker + " " + testKey,
		"JSON then garbage":     `{"type":"error"} ` + marker + " " + testKey,
		"SDK prefix in data":    "received error while streaming: " + marker + " " + testKey,
		"format verbs in data":  "%s %w " + marker + " " + testKey,
		"long data, key at end": marker + strings.Repeat("x", 1000) + testKey,
		"empty data":            "",
		// These start like a JSON value, but the data as a whole is not JSON.
		"status line":       "502 Bad Gateway " + marker + " " + testKey,
		"quoted, then text": `"upstream" ` + marker + " " + testKey,
		"null, then text":   "null " + marker + " " + testKey,
	}
	positions := map[string]struct {
		before []string
		text   string // returned before the fault
	}{
		"first event":      {},
		"after start":      {before: []string{evStart}},
		"after first text": {before: []string{evStart, evTextStart, evText}, text: "Hi"},
	}
	for dataName, d := range data {
		for posName, pos := range positions {
			t.Run(dataName+", "+posName, func(t *testing.T) {
				events := append(append([]string(nil), pos.before...), "error|"+d)
				e := raw(t, func(w http.ResponseWriter, _ *http.Request) { sseWrite(w, events...) })
				s, err := e.a.Stream(t.Context(), chatReq("hello"))
				if len(pos.before) == 0 {
					if s != nil {
						s.Close()
						t.Error("Stream returned a stream, want only the error")
					}
				} else {
					if err != nil {
						t.Fatalf("Stream = %v, want the stream (message_start arrived)", err)
					}
					defer s.Close()
					var text string
					text, err = drain(t, s)
					if text != pos.text {
						t.Errorf("text = %q, want %q", text, pos.text)
					}
					// The same error is kept for later calls.
					if _, again := s.Recv(); again != err { //nolint:errorlint // the identical value
						t.Errorf("second Recv = %v, want %v", again, err)
					}
				}
				wantInvalidEventError(t, err)
				wantNotPrinted(t, err, marker, testKey)
			})
		}
	}
}

// The mock's after-first scenario: the text arrives, then the broken stream, and nothing of
// the raw data is in any error of the tree.
func TestStreamNonJSONErrorEventAfterText(t *testing.T) {
	e, _ := mockEnv(t)
	s, err := e.a.Stream(t.Context(), chatReq(anthropictest.ScenarioErrorInvalidJSONAfterFirst))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text, err := drain(t, s)
	if want := anthropictest.AnswerPrefix + anthropictest.ScenarioErrorInvalidJSONAfterFirst; text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
	wantInvalidEventError(t, err)
	wantNotPrinted(t, err, anthropictest.RawEventText, "upstream proxy failure", testKey)
	if _, again := s.Recv(); again != err { //nolint:errorlint // the identical value
		t.Errorf("second Recv = %v, want %v", again, err)
	}
}

// Thinking is work the provider may bill: the fault is final all the same, and not NotSent.
func TestStreamNonJSONErrorEventAfterThinking(t *testing.T) {
	e := raw(t, func(w http.ResponseWriter, _ *http.Request) {
		sseWrite(w, evStart,
			`content_block_start|{"type":"content_block_start","index":0,`+
				`"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			"error|"+rawEventData)
	})
	s, err := e.a.Stream(t.Context(), chatReq("hello"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text, err := drain(t, s)
	if text != "" {
		t.Errorf("text = %q, want none", text)
	}
	wantInvalidEventError(t, err)
	wantNotPrinted(t, err, anthropictest.RawEventText)
}

// SDK v2.21.0 returns a plain error with sdkEventErrorPrefix only when it has no response, so
// no server test reaches that branch of isRawEventError: it is checked here on the error
// itself. An API error counts by its status and data, not by this prefix.
func TestIsRawEventError(t *testing.T) {
	apiErr := func(status int, data string) *sdk.Error {
		e := &sdk.Error{StatusCode: status}
		// Called directly: json.Unmarshal would refuse invalid JSON before the method.
		_ = e.UnmarshalJSON([]byte(data))
		// The case means what its name says only if RawJSON is as valid as the data.
		if json.Valid([]byte(e.RawJSON())) != json.Valid([]byte(data)) {
			t.Fatalf("RawJSON = %q for data %q", e.RawJSON(), data)
		}
		return e
	}
	const validJSON = `{"type":"error","error":{"type":"api_error","message":"boom"}}`
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "prefix error with non-JSON data",
			err:  fmt.Errorf("received error while streaming: %s", "upstream proxy failure "+testKey),
			want: true,
		},
		{name: "prefix error without data", err: fmt.Errorf("received error while streaming: %s", ""), want: true},
		{name: "nil"},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF},
		{name: "dial error", err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
		{name: "context cancelled", err: context.Canceled},
		{name: "prefix not at the start", err: errors.New("proxy: received error while streaming: boom")},
		{name: "API error with valid JSON", err: apiErr(http.StatusOK, validJSON)},
		{name: "HTTP error status with non-JSON data", err: apiErr(http.StatusBadGateway, "<html>bad gateway</html>")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRawEventError(tc.err); got != tc.want {
				t.Errorf("isRawEventError = %v, want %v", got, tc.want)
			}
		})
	}
}

// The plain prefix error holds the raw event data: it ends as a final broken stream with a
// fixed text, before and after the first text delta, and a cancelled request still wins.
func TestStreamFailPrefixEventError(t *testing.T) {
	const raw = "upstream proxy failure: <html>" + anthropictest.RawEventText + " x-api-key " + testKey + "</html>"
	cause := fmt.Errorf("received error while streaming: %s", raw)
	for _, tc := range []struct {
		name      string
		sent      bool
		cancelled bool
	}{
		{name: "before the first text delta"},
		{name: "after the first text delta", sent: true},
		{name: "cancelled before the first text delta", cancelled: true},
		{name: "cancelled after the first text delta", sent: true, cancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			s := &stream{adapter: New("http://claude.test", testKey, &http.Transport{}), ctx: ctx, sent: tc.sent}

			safe := s.safeCause(cause)
			if safe.Error() != "error event: invalid JSON" {
				t.Errorf("safeCause = %q, want the fixed text", safe)
			}
			wantNotPrinted(t, safe, raw, anthropictest.RawEventText, testKey)

			err := s.fail(cause)
			if tc.cancelled {
				pe := asErr(t, err)
				if pe.Class != provider.ClassCancelled || pe.Retryable || pe.NotSent || pe.Status != 0 {
					t.Errorf("error = %+v, want a final cancelled error", pe)
				}
				if !errors.Is(err, provider.ErrStreamBroken) || !strings.Contains(err.Error(), "error event: invalid JSON") {
					t.Errorf("error = %v, want a broken stream with the fixed text", err)
				}
			} else {
				wantInvalidEventError(t, err)
			}
			wantNotPrinted(t, err, raw, anthropictest.RawEventText, testKey)
			// The error is kept for later calls.
			if _, again := s.Recv(); again != err { //nolint:errorlint // the identical value
				t.Errorf("Recv = %v, want %v", again, err)
			}
		})
	}
}

// A regular request with the non-JSON scenarios is a plain 500, retryable as any other.
func TestGenerateNonJSONErrorScenarios(t *testing.T) {
	for _, scenario := range []string{
		anthropictest.ScenarioErrorInvalidJSONBeforeFirst, anthropictest.ScenarioErrorInvalidJSONAfterFirst,
	} {
		t.Run(scenario, func(t *testing.T) {
			e, _ := mockEnv(t)
			_, err := e.a.Generate(t.Context(), chatReq(scenario))
			pe := asErr(t, err)
			if pe.Class != provider.ClassProviderError || !pe.Retryable || pe.NotSent || pe.Status != http.StatusInternalServerError {
				t.Errorf("error = %+v, want a retryable provider_error with status 500", pe)
			}
			if !strings.Contains(err.Error(), "api_error") {
				t.Errorf("error %q lacks api_error", err)
			}
			wantNotPrinted(t, err, anthropictest.RawEventText, "upstream proxy failure", testKey)
		})
	}
}
