package chatapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic/anthropictest"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const (
	aliasClaude = "claude"
	// claudeKey is a marker: it must never reach a reply or a log line.
	claudeKey = "sk-ant-route-marker-41d2"
	// claudeModel is the provider model of the embedded claude entry.
	claudeModel = "claude-opus-5-5"
)

// pipeListener is an in-memory listener, so the mock Claude server needs no port.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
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

// claudeEnv is the chat handler with the embedded mock catalog plus the claude entry,
// served by the real anthropic adapter against the mock Claude server. The principal's
// pii_mode is redact, so Claude requests (cloud) are redacted.
type claudeEnv struct {
	*env
	srv  *anthropictest.Server
	logs *bytes.Buffer
	// metrics gets every attempt too, and the requests through its middleware, so a test can
	// read every label the gateway would export.
	metrics *metrics.Metrics
}

// teeObserver passes every observation to both observers.
type teeObserver struct{ a, b chatapi.AttemptObserver }

func (o teeObserver) ObserveAttempt(model, adapter, result string, d time.Duration) {
	o.a.ObserveAttempt(model, adapter, result, d)
	o.b.ObserveAttempt(model, adapter, result, d)
}

func (o teeObserver) ObserveTTFC(model, adapter string, d time.Duration) {
	o.a.ObserveTTFC(model, adapter, d)
	o.b.ObserveTTFC(model, adapter, d)
}

// exported returns the metrics in the Prometheus text format, as /internal/metrics serves them.
func (e *claudeEnv) exported(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	e.metrics.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d; body %s", rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func newClaudeEnv(t *testing.T) *claudeEnv {
	t.Helper()
	cat, err := catalog.Load(catalog.ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := catalog.AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	if cat, err = cat.With(entries...); err != nil {
		t.Fatal(err)
	}
	srv := anthropictest.New()
	l := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = hs.Serve(l) }()
	t.Cleanup(func() { _ = hs.Close() })
	adapter := anthropic.New("http://claude.test", claudeKey, &http.Transport{DialContext: l.dial})
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderMock: mock.New(0), catalog.ProviderAnthropic: adapter,
	})
	if err != nil {
		t.Fatal(err)
	}
	usage := &usageRecorder{t: t}
	p := store.Principal{
		KeyID: uuid.Must(uuid.NewV7()), ApplicationID: uuid.Must(uuid.NewV7()), WorkspaceID: uuid.Must(uuid.NewV7()),
		PIIMode: pii.ModeRedact,
	}
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	obs := &attemptObserver{}
	m := metrics.New()
	chat := chatapi.New(routing.New(cat, reg, config.DefaultRoutingThresholdChars),
		usage, teeObserver{obs, m}, 10*time.Second, logger)
	route := func(*http.Request) string { return "/v1/chat/completions" }
	h := m.Middleware(route, requestid.Middleware(auth.Middleware(keys{p: p}, logger)(chat)))
	return &claudeEnv{
		env: &env{h: h, usage: usage, obs: obs, fake: &fakeAdapter{}, principal: p},
		srv: srv, logs: logs, metrics: m,
	}
}

// claudeBody is a claude request whose user message is text; extra is added at the top level.
func claudeBody(t *testing.T, text, extra string) string {
	t.Helper()
	msg, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	b := `{"model":"claude","messages":[{"role":"user","content":` + string(msg) + `}]`
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

// wantClaudeRow checks the one usage row of a Claude request.
func wantClaudeRow(t *testing.T, e *claudeEnv, outcome, code string, success bool) {
	t.Helper()
	ev := e.oneEvent(t)
	wantOutcome(t, ev, outcome, code)
	if ev.Provider != catalog.ProviderAnthropic || ev.Model != claudeModel {
		t.Errorf("usage row provider %q, model %q; want anthropic and %s", ev.Provider, ev.Model, claudeModel)
	}
	want := store.UsageEvent{} // a failed attempt stores zeros and no source (unknown)
	if success {
		// Cache tokens are stored apart, not added to input_tokens (AC3).
		want = store.UsageEvent{
			InputTokens: anthropictest.InputTokens, OutputTokens: anthropictest.OutputTokens,
			CacheWriteTokens: anthropictest.CacheWriteTokens, CacheReadTokens: anthropictest.CacheReadTokens,
			UsageSource: provider.UsageFromProvider,
		}
	}
	if ev.InputTokens != want.InputTokens || ev.OutputTokens != want.OutputTokens || ev.CacheWriteTokens != want.CacheWriteTokens ||
		ev.CacheReadTokens != want.CacheReadTokens || ev.UsageSource != want.UsageSource {
		t.Errorf("usage row counts %d/%d/%d/%d %q, want %d/%d/%d/%d %q",
			ev.InputTokens, ev.OutputTokens, ev.CacheWriteTokens, ev.CacheReadTokens, ev.UsageSource,
			want.InputTokens, want.OutputTokens, want.CacheWriteTokens, want.CacheReadTokens, want.UsageSource)
	}
	// claude is cloud, so redaction applied: an empty map, not NULL.
	if ev.PIIRedactions == nil {
		t.Error("PIIRedactions = nil, want the counts of a redacted (cloud) request")
	}
}

// prompt_tokens is the whole input: 11 + 5 cache writes + 7 cache reads = 23 (ADR-013).
func TestClaudeCompletion(t *testing.T) {
	e := newClaudeEnv(t)
	c, content := wantCompletion(t, e.post(t, claudeBody(t, "hello there", ""), nil))
	if content != anthropictest.AnswerPrefix+"hello there" {
		t.Errorf("content = %q", content)
	}
	if c.Model != aliasClaude || string(c.Choices[0]["finish_reason"]) != `"stop"` {
		t.Errorf("model %q, finish_reason %s; want claude and stop", c.Model, c.Choices[0]["finish_reason"])
	}
	if u := c.Usage; u.PromptTokens != 23 || u.CompletionTokens != 13 || u.TotalTokens != 36 {
		t.Errorf("usage = %+v, want 23/13/36", u)
	}
	wantClaudeRow(t, e, store.OutcomeSuccess, "", true)
	req, _ := e.srv.LastRequest()
	if !strings.Contains(string(req.Body), `"model":"`+claudeModel+`"`) || !strings.Contains(string(req.Body), `"max_tokens":16000`) {
		t.Errorf("request body %s, want the entry's model and default_max_output_tokens", req.Body)
	}
	if !strings.Contains(string(req.Body), `"effort":"medium"`) {
		t.Errorf("request body %s, want the entry's effort", req.Body)
	}
}

func TestClaudeStream(t *testing.T) {
	e := newClaudeEnv(t)
	rec := e.post(t, claudeBody(t, "hello there", streamWithUsage), nil)
	wantFrames(t, recFrames(t, rec, aliasClaude), []string{
		"role", "content:Mock ", "content:answer: ", "content:hello there", "finish:stop", "usage:23/13/36", "[DONE]",
	})
	wantClaudeRow(t, e, store.OutcomeSuccess, "", true)
}

func TestClaudeFinishReasons(t *testing.T) {
	cases := map[string]struct {
		scenario, extra, finish string
	}{
		"stop sequence":  {anthropictest.ScenarioStopSequence, `"stop":["END"]`, "stop"},
		"max tokens":     {anthropictest.ScenarioMaxTokens, `"max_completion_tokens":5`, "length"},
		"context window": {anthropictest.ScenarioContextWindow, "", "length"},
		"refusal":        {anthropictest.ScenarioRefusal, "", "content_filter"},
		"thinking only":  {anthropictest.ScenarioThinkingOnly, "", "length"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newClaudeEnv(t)
			c, _ := wantCompletion(t, e.post(t, claudeBody(t, tc.scenario, tc.extra), nil))
			if got := string(c.Choices[0]["finish_reason"]); got != `"`+tc.finish+`"` {
				t.Errorf("regular finish_reason = %s, want %s", got, tc.finish)
			}

			extra := `"stream":true`
			if tc.extra != "" {
				extra += "," + tc.extra
			}
			rec := e.post(t, claudeBody(t, tc.scenario, extra), nil)
			names := recFrames(t, rec, aliasClaude)
			if len(names) < 3 || names[len(names)-2] != "finish:"+tc.finish || names[len(names)-1] != "[DONE]" {
				t.Errorf("stream events = %q, want finish:%s then [DONE]", names, tc.finish)
			}
		})
	}
}

// Faults before any content are JSON errors with the mapped status (AC2).
func TestClaudeErrors(t *testing.T) {
	cases := map[string]struct {
		scenario   string
		stream     bool
		status     int
		typ, code  string
		retryable  bool
		retryAfter string
	}{
		"429":                    {anthropictest.ScenarioStatus429, false, 429, apierror.TypeRateLimit, apierror.CodeRateLimited, true, "7"},
		"429 stream":             {anthropictest.ScenarioStatus429, true, 429, apierror.TypeRateLimit, apierror.CodeRateLimited, true, "7"},
		"500":                    {anthropictest.ScenarioStatus500, false, 503, apierror.TypeAPI, apierror.CodeProviderUnavailable, false, ""},
		"529":                    {anthropictest.ScenarioStatus529, false, 503, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, ""},
		"529 stream":             {anthropictest.ScenarioStatus529, true, 503, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, ""},
		"401":                    {anthropictest.ScenarioStatus401, false, 502, apierror.TypeAPI, apierror.CodeProviderError, false, ""},
		"400":                    {anthropictest.ScenarioStatus400, false, 502, apierror.TypeAPI, apierror.CodeProviderError, false, ""},
		"error before first":     {anthropictest.ScenarioErrorBeforeFirst, true, 503, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, ""},
		"cut before first":       {anthropictest.ScenarioCutBeforeFirst, true, 502, apierror.TypeAPI, apierror.CodeProviderError, false, ""},
		"tool_use block":         {anthropictest.ScenarioToolUse, false, 502, apierror.TypeAPI, apierror.CodeProviderError, false, ""},
		"tool_use block, stream": {anthropictest.ScenarioToolUse, true, 502, apierror.TypeAPI, apierror.CodeProviderError, false, ""},
		"non-JSON error before first": {
			anthropictest.ScenarioErrorInvalidJSONBeforeFirst, true, 502, apierror.TypeAPI, apierror.CodeProviderError, false, "",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newClaudeEnv(t)
			extra := ""
			if tc.stream {
				extra = streamWithUsage
			}
			rec := e.post(t, claudeBody(t, tc.scenario, extra), nil)
			wantError(t, rec, tc.status, tc.typ, tc.code, "", tc.retryable)
			if got := sent(rec).Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			// Claude's error types and messages stay out of the reply. Not "rate_limit_error": it
			// is also the gateway's own error type for a 429.
			for _, leak := range []string{
				anthropictest.RequestID, "overloaded_error", "authentication_error", "exceeded your rate limit",
				"invalid x-api-key", claudeKey,
			} {
				if strings.Contains(rec.Body.String(), leak) {
					t.Errorf("error body holds %q: %s", leak, rec.Body)
				}
			}
			wantClaudeRow(t, e, store.OutcomeError, tc.code, false)
			if n := e.srv.Requests(); n != 1 {
				t.Errorf("requests to Claude = %d, want 1 (no retry)", n)
			}
		})
	}
}

// A timeout is a 504 and stores no counts.
func TestClaudeTimeout(t *testing.T) {
	for _, extra := range []string{"", `"stream":true`} {
		t.Run("extra "+extra, func(t *testing.T) {
			e := newClaudeEnv(t)
			rec := e.post(t, claudeBody(t, anthropictest.ScenarioSlow, extra), map[string]string{chatapi.DeadlineHeader: "50"})
			wantError(t, rec, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, "", false)
			wantClaudeRow(t, e, store.OutcomeError, string(provider.ClassTimeout), false)
		})
	}
}

// After the first chunk a fault ends the stream without [DONE], and the row has no counts.
func TestClaudeStreamBrokenAfterFirstChunk(t *testing.T) {
	for _, scenario := range []string{
		anthropictest.ScenarioCutAfterFirst, anthropictest.ScenarioErrorAfterFirst, anthropictest.ScenarioNoStop,
		anthropictest.ScenarioUnknownStop, anthropictest.ScenarioErrorInvalidJSONAfterFirst,
	} {
		t.Run(scenario, func(t *testing.T) {
			e := newClaudeEnv(t)
			rec := e.post(t, claudeBody(t, scenario, streamWithUsage), nil)
			names := recFrames(t, rec, aliasClaude)
			if len(names) < 2 || names[0] != "role" || !strings.HasPrefix(names[1], "content:Mock") {
				t.Errorf("events = %q, want the role chunk and content", names)
			}
			for _, n := range names {
				if strings.HasPrefix(n, "finish:") || strings.HasPrefix(n, "usage:") || n == "[DONE]" {
					t.Errorf("events = %q, want no finish, usage or [DONE] after a broken stream", names)
				}
			}
			wantClaudeRow(t, e, store.OutcomeError, "provider_error", false)
		})
	}
}

// The data of a non-JSON error event reaches no reply and no log line, before the first
// chunk and after it.
func TestClaudeNonJSONErrorEventNotLogged(t *testing.T) {
	for name, tc := range map[string]struct{ scenario, logged string }{
		// Before the first chunk the reply is a JSON error; after it the handler warns.
		"before first": {anthropictest.ScenarioErrorInvalidJSONBeforeFirst, "error event: invalid JSON"},
		"after first":  {anthropictest.ScenarioErrorInvalidJSONAfterFirst, `"msg":"stream ended early"`},
	} {
		t.Run(name, func(t *testing.T) {
			e := newClaudeEnv(t)
			rec := e.post(t, claudeBody(t, tc.scenario, streamWithUsage), nil)
			logs := e.logs.String()
			for _, want := range []string{tc.logged, "error event: invalid JSON"} {
				if !strings.Contains(logs, want) {
					t.Errorf("logs lack %q; the check would prove nothing: %s", want, logs)
				}
			}
			for _, out := range []string{logs, rec.Body.String()} {
				for _, leak := range []string{anthropictest.RawEventText, "upstream proxy failure", claudeKey} {
					if strings.Contains(out, leak) {
						t.Errorf("output holds %q: %s", leak, out)
					}
				}
			}
		})
	}
}

// claude declares only stop: a sampling field is refused before any call (existing check).
func TestClaudeUnsupportedParameters(t *testing.T) {
	for param, extra := range map[string]string{
		"temperature":      `"temperature":0.5`,
		"top_p":            `"top_p":0.5`,
		"seed":             `"seed":1`,
		"presence_penalty": `"presence_penalty":1`,
	} {
		t.Run(param, func(t *testing.T) {
			e := newClaudeEnv(t)
			rec := e.post(t, claudeBody(t, "hello", extra), nil)
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeUnsupportedParameter, param, false)
			e.noEvents(t)
			if n := e.srv.Requests(); n != 0 {
				t.Errorf("requests to Claude = %d, want 0", n)
			}
		})
	}
	t.Run("name", func(t *testing.T) {
		e := newClaudeEnv(t)
		rec := e.post(t, `{"model":"claude","messages":[{"role":"user","content":"x","name":"bob"}]}`, nil)
		wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeUnsupportedParameter,
			"messages[0].name", false)
		if n := e.srv.Requests(); n != 0 {
			t.Errorf("requests to Claude = %d, want 0", n)
		}
	})
}

// Claude is cloud: personal data reaches it only as placeholders (ADR-016, AC6).
func TestClaudeRedaction(t *testing.T) {
	const email = "jane.roe@example.com"
	for _, extra := range []string{"", `"stream":true`} {
		t.Run("extra "+extra, func(t *testing.T) {
			e := newClaudeEnv(t)
			rec := e.post(t, claudeBody(t, "write to "+email+" please", extra), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
			}
			req, ok := e.srv.LastRequest()
			if !ok {
				t.Fatal("Claude got no request")
			}
			if strings.Contains(string(req.Body), email) || !strings.Contains(string(req.Body), "[EMAIL_1]") {
				t.Errorf("request to Claude = %s, want the email as a placeholder", req.Body)
			}
			ev := e.oneEvent(t)
			if ev.PIIRedactions[pii.TypeEmail] != 1 {
				t.Errorf("PIIRedactions = %v, want one email", ev.PIIRedactions)
			}
		})
	}
}

// AC4 on the public route: the key reaches no reply and no log line.
func TestClaudeKeyNotInRepliesOrLogs(t *testing.T) {
	e := newClaudeEnv(t)
	var bodies []string
	for _, scenario := range []string{
		"hello", anthropictest.ScenarioStatus401, anthropictest.ScenarioStatus429, anthropictest.ScenarioStatus529,
		anthropictest.ScenarioErrorBeforeFirst, anthropictest.ScenarioCutAfterFirst, anthropictest.ScenarioToolUse,
	} {
		for _, extra := range []string{"", streamWithUsage} {
			rec := e.post(t, claudeBody(t, scenario, extra), nil)
			bodies = append(bodies, rec.Body.String())
			for k, v := range rec.Header() {
				if strings.Contains(strings.Join(v, ","), claudeKey) {
					t.Errorf("header %s holds the key", k)
				}
			}
		}
	}
	exported := e.exported(t)
	for _, b := range append(bodies, e.logs.String(), exported) {
		if strings.Contains(b, claudeKey) {
			t.Errorf("the key leaked: %s", b)
		}
	}
	if e.logs.Len() == 0 {
		t.Error("no log output captured; the check would prove nothing")
	}
	// The labels were exported, so the check above covered them.
	if !strings.Contains(exported, `gateway_upstream_attempts_total{adapter="anthropic",model="claude"`) {
		t.Errorf("metrics lack the claude attempts; the check would prove nothing:\n%s", exported)
	}
}

// Usage rows of other adapters: a successful attempt stores its counts, including cache
// counts; a failed one and a broken stream store zeros and no source (AC3), even when the
// stream's result holds counts.
func TestUsageRowCounts(t *testing.T) {
	counts := provider.Usage{InputTokens: 11, OutputTokens: 13, CacheWriteTokens: 5, CacheReadTokens: 7}
	withCounts := provider.ChatResult{
		Provider: catalog.ProviderOllama, Model: fakeModel, FinishReason: provider.FinishStop,
		Usage: counts, UsageSource: provider.UsageFromProvider,
	}
	full := store.UsageEvent{
		InputTokens: 11, OutputTokens: 13, CacheWriteTokens: 5, CacheReadTokens: 7, UsageSource: provider.UsageFromProvider,
	}
	cases := map[string]struct {
		s      setup
		extra  string
		want   store.UsageEvent
		prompt int // the reply's prompt_tokens, -1 for none
	}{
		"regular success": {
			s:    setup{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) { return withCounts, nil }},
			want: full, prompt: 23,
		},
		"stream success": {
			s:     setup{stream: &streamScript{recv: words("a"), res: withCounts}},
			extra: streamWithUsage, want: full, prompt: 23,
		},
		"regular failure": {
			s: setup{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
				return withCounts, provider.FromStatus("fake", http.StatusBadRequest, "", "bad")
			}},
			prompt: -1,
		},
		"stream broken after a chunk": {
			s: setup{stream: &streamScript{res: withCounts, recv: wordsThen(func(ctx context.Context) error {
				return provider.Broken(ctx, "fake", errors.New("reset"))
			}, "a")}},
			extra: streamWithUsage, prompt: -1,
		},
		"stream fails to open": {
			s: setup{stream: &streamScript{res: withCounts, open: func(context.Context) error {
				return provider.FromStatus("fake", http.StatusTooManyRequests, "1", "busy")
			}}},
			extra: streamWithUsage, prompt: -1,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, tc.s)
			rec := e.post(t, chatBody(aliasFake, tc.extra), nil)
			if tc.prompt >= 0 && !strings.Contains(rec.Body.String(), `"prompt_tokens":23,"completion_tokens":13,"total_tokens":36`) {
				t.Errorf("body %s, want prompt_tokens 23 with the cache counts", rec.Body)
			}
			ev := e.oneEvent(t)
			if ev.InputTokens != tc.want.InputTokens || ev.OutputTokens != tc.want.OutputTokens ||
				ev.CacheWriteTokens != tc.want.CacheWriteTokens || ev.CacheReadTokens != tc.want.CacheReadTokens ||
				ev.UsageSource != tc.want.UsageSource {
				t.Errorf("usage row = %+v, want counts %+v", ev, tc.want)
			}
		})
	}
}
