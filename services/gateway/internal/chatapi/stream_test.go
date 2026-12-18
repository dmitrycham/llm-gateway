package chatapi_test

import (
	"bufio"
	"bytes"
	"context"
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
	"testing"
	"testing/synctest"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// aliasBroken is the mock model that sends two chunks and then breaks.
const aliasBroken = "mock-broken-stream"

// streamWithUsage is the request body extra of a stream with the usage chunk.
const streamWithUsage = `"stream":true,"stream_options":{"include_usage":true}`

// stopped is the stream result of a fake stream that finished normally.
var stopped = provider.ChatResult{
	Provider: catalog.ProviderOllama, Model: fakeModel, FinishReason: provider.FinishStop,
	Usage: provider.Usage{InputTokens: 3, OutputTokens: 2},
}

// words answers each Recv with the next text, then io.EOF.
func words(texts ...string) func(context.Context, int) (string, error) {
	return wordsThen(func(context.Context) error { return io.EOF }, texts...)
}

// wordsThen answers each Recv with the next text, then with the error of fail.
func wordsThen(fail func(ctx context.Context) error, texts ...string) func(context.Context, int) (string, error) {
	return func(ctx context.Context, i int) (string, error) {
		if i < len(texts) {
			return texts[i], nil
		}
		return "", fail(ctx)
	}
}

type sseChoice struct {
	Index        int                        `json:"index"`
	Delta        map[string]json.RawMessage `json:"delta"`
	FinishReason *string                    `json:"finish_reason"`
}

type sseChunk struct {
	ID      string          `json:"id"`
	Object  string          `json:"object"`
	Created int64           `json:"created"`
	Model   string          `json:"model"`
	Choices []sseChoice     `json:"choices"`
	Usage   json.RawMessage `json:"usage"`
}

// wantKeys checks that the JSON object raw has exactly the keys want.
func wantKeys(t *testing.T, what string, raw []byte, want ...string) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("%s %s is not a JSON object: %v", what, raw, err)
	}
	var got []string
	for k := range m {
		got = append(got, k)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("%s keys = %v, want %v; %s", what, got, want, raw)
	}
}

// frame names one SSE event: "role", "content:<text>", "finish:<reason>",
// "usage:<prompt>/<completion>/<total>" or "[DONE]". It fails the test on an event
// that is none of these, so a list of frames also checks every chunk's shape against
// ChatCompletionChunk.
func frame(t *testing.T, data string) (string, sseChunk) {
	t.Helper()
	if data == "[DONE]" {
		return data, sseChunk{}
	}
	wantKeys(t, "chunk", []byte(data), "id", "object", "created", "model", "choices", "usage")
	var c sseChunk
	dec := json.NewDecoder(strings.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		t.Fatalf("chunk %s: %v", data, err)
	}
	if c.Choices == nil {
		t.Fatalf("chunk %s: choices is null, want a list", data)
	}
	var raw struct {
		Choices []json.RawMessage `json:"choices"`
	}
	if err := json.Unmarshal([]byte(data), &raw); err != nil {
		t.Fatalf("chunk %s: %v", data, err)
	}
	// Every choice has exactly index 0, an object delta and finish_reason: a missing
	// index would decode to 0 and a null delta to an empty map.
	for _, rc := range raw.Choices {
		wantKeys(t, "choice", rc, "index", "delta", "finish_reason")
		var parts map[string]json.RawMessage
		if err := json.Unmarshal(rc, &parts); err != nil {
			t.Fatalf("choice %s: %v", rc, err)
		}
		if string(parts["index"]) != "0" {
			t.Errorf("chunk %s: index = %s, want 0", data, parts["index"])
		}
		if d := bytes.TrimSpace(parts["delta"]); len(d) == 0 || d[0] != '{' {
			t.Errorf("chunk %s: delta = %s, want an object", data, parts["delta"])
		}
	}
	if len(c.Choices) == 0 {
		var u struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
		}
		wantKeys(t, "usage", c.Usage, "prompt_tokens", "completion_tokens", "total_tokens")
		if err := json.Unmarshal(c.Usage, &u); err != nil {
			t.Fatalf("usage %s: %v", c.Usage, err)
		}
		return fmt.Sprintf("usage:%d/%d/%d", u.PromptTokens, u.CompletionTokens, u.TotalTokens), c
	}
	if len(c.Choices) != 1 {
		t.Fatalf("chunk %s: %d choices, want 1", data, len(c.Choices))
	}
	if string(c.Usage) != "null" {
		t.Errorf("chunk %s: usage = %s, want null on a choice chunk", data, c.Usage)
	}
	ch := c.Choices[0]
	if ch.Index != 0 {
		t.Errorf("chunk %s: index = %d, want 0", data, ch.Index)
	}
	content, hasContent := ch.Delta["content"]
	role, hasRole := ch.Delta["role"]
	switch {
	case ch.FinishReason != nil:
		if ch.Delta == nil || len(ch.Delta) != 0 {
			t.Errorf("chunk %s: finish chunk delta = %v, want {}", data, ch.Delta)
		}
		return "finish:" + *ch.FinishReason, c
	case hasRole:
		if len(ch.Delta) != 2 || string(role) != `"assistant"` || string(content) != `""` {
			t.Errorf("chunk %s: role chunk delta, want {\"role\":\"assistant\",\"content\":\"\"}", data)
		}
		return "role", c
	case hasContent && len(ch.Delta) == 1:
		var text string
		if err := json.Unmarshal(content, &text); err != nil || text == "" {
			t.Errorf("chunk %s: content = %s, want a non-empty string", data, content)
		}
		return "content:" + text, c
	}
	t.Fatalf("chunk %s matches no frame", data)
	return "", c
}

// frames checks the SSE reply of a stream for alias and returns its events by name.
// Every chunk must share one ID, created time and object, and name the alias.
func frames(t *testing.T, status int, header http.Header, body, alias string) []string {
	t.Helper()
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", status, body)
	}
	for k, v := range map[string]string{
		"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "X-Accel-Buffering": "no",
		"Content-Length": "",
	} {
		if got := header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if body == "" {
		return nil
	}
	if !strings.HasSuffix(body, "\n\n") {
		t.Errorf("body %q does not end with a blank line", body)
	}
	var (
		names []string
		first sseChunk
	)
	for i, ev := range strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n") {
		data, ok := strings.CutPrefix(ev, "data: ")
		if !ok || strings.Contains(data, "\n") {
			t.Fatalf("event %d = %q, want one data: line", i, ev)
		}
		if len(names) > 0 && names[len(names)-1] == "[DONE]" {
			t.Fatalf("event %q after [DONE]", ev)
		}
		name, c := frame(t, data)
		names = append(names, name)
		if name == "[DONE]" {
			continue
		}
		if first.ID == "" {
			first = c
			if !strings.HasPrefix(c.ID, "chatcmpl-") || len(c.ID) <= len("chatcmpl-") {
				t.Errorf("id = %q, want chatcmpl-<id>", c.ID)
			}
		}
		if c.ID != first.ID || c.Created != first.Created || c.Object != "chat.completion.chunk" || c.Model != alias {
			t.Errorf("chunk %s: want id %q, created %d, object chat.completion.chunk, model %q",
				data, first.ID, first.Created, alias)
		}
	}
	return names
}

// recFrames is frames for a response recorder.
func recFrames(t *testing.T, rec *httptest.ResponseRecorder, alias string) []string {
	t.Helper()
	return frames(t, rec.Code, sent(rec), rec.Body.String(), alias)
}

func wantFrames(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("events = %q,\nwant %q", got, want)
	}
}

func wantOutcome(t *testing.T, ev store.UsageEvent, outcome, code string) {
	t.Helper()
	if ev.Outcome != outcome || ev.ErrorCode != code {
		t.Errorf("usage event = %+v, want %s / %q", ev, outcome, code)
	}
}

// echoFrames are the events of the mock echo answer to chatBody, without [DONE].
var echoFrames = []string{"role", "content:Mock", "content: answer:", "content: hello", "content: there", "finish:stop"}

func TestStream(t *testing.T) {
	e := newEnv(t, setup{})
	before := time.Now().Unix()
	rec := e.post(t, chatBody(aliasEcho, `"stream":true`), nil)
	wantFrames(t, recFrames(t, rec, aliasEcho), append(slices.Clone(echoFrames), "[DONE]"))
	if !rec.Flushed {
		t.Error("stream not flushed")
	}
	if rid := rec.Header().Get(requestid.Header); rid != reqID {
		t.Errorf("X-Request-ID = %q, want %q", rid, reqID)
	}
	_, c := frame(t, strings.TrimPrefix(strings.SplitN(rec.Body.String(), "\n", 2)[0], "data: "))
	if c.Created < before || c.Created > time.Now().Unix() {
		t.Errorf("created = %d, want the current time", c.Created)
	}

	ev := e.oneEvent(t)
	want := store.UsageEvent{
		WorkspaceID:   e.principal.WorkspaceID,
		ApplicationID: uuid.NullUUID{UUID: e.principal.ApplicationID, Valid: true},
		RequestID:     reqID,
		Operation:     chatapi.Operation,
		Provider:      catalog.ProviderMock,
		Model:         mock.ModelEcho,
		Attempt:       1,
		LatencyMs:     ev.LatencyMs,
		Outcome:       store.OutcomeSuccess,
		// The stream's result: two words in, four out, estimated (LGW-56).
		InputTokens:  2,
		OutputTokens: 4,
		UsageSource:  provider.UsageEstimated,
	}
	if !reflect.DeepEqual(ev, want) {
		t.Errorf("usage event = %+v, want %+v", ev, want)
	}

	// Every stream has its own ID.
	rec2 := e.post(t, chatBody(aliasEcho, `"stream":true`), nil)
	recFrames(t, rec2, aliasEcho)
	_, c2 := frame(t, strings.TrimPrefix(strings.SplitN(rec2.Body.String(), "\n", 2)[0], "data: "))
	if c2.ID == c.ID {
		t.Errorf("two streams share the id %q", c.ID)
	}
}

func TestStreamEvents(t *testing.T) {
	cases := map[string]struct {
		alias  string
		extra  string
		script *streamScript
		want   []string
	}{
		"include_usage true": {
			alias: aliasEcho, extra: streamWithUsage,
			// The mock counts words: two in "hello there", four in the answer.
			want: append(slices.Clone(echoFrames), "usage:2/4/6", "[DONE]"),
		},
		"include_usage false": {
			alias: aliasEcho, extra: `"stream":true,"stream_options":{"include_usage":false}`,
			want: append(slices.Clone(echoFrames), "[DONE]"),
		},
		"include_usage null": {
			alias: aliasEcho, extra: `"stream":true,"stream_options":{"include_usage":null}`,
			want: append(slices.Clone(echoFrames), "[DONE]"),
		},
		"empty stream_options": {
			alias: aliasEcho, extra: `"stream":true,"stream_options":{}`,
			want: append(slices.Clone(echoFrames), "[DONE]"),
		},
		"null stream_options": {
			alias: aliasEcho, extra: `"stream":true,"stream_options":null`,
			want: append(slices.Clone(echoFrames), "[DONE]"),
		},
		"length finish with usage": {
			alias: aliasEcho, extra: `"max_tokens":1,` + streamWithUsage,
			want: []string{"role", "content:Mock", "finish:length", "usage:2/1/3", "[DONE]"},
		},
		"fake provider usage": {
			alias: aliasFake, extra: streamWithUsage, script: &streamScript{recv: words("a", "b"), res: stopped},
			want: []string{"role", "content:a", "content:b", "finish:stop", "usage:3/2/5", "[DONE]"},
		},
		// The contract makes usage required, so an unknown one is sent as zeros.
		"unknown usage is zeros": {
			alias: aliasFake, extra: streamWithUsage,
			script: &streamScript{recv: words("a"), res: provider.ChatResult{FinishReason: provider.FinishStop}},
			want:   []string{"role", "content:a", "finish:stop", "usage:0/0/0", "[DONE]"},
		},
		"empty deltas are skipped": {
			alias: aliasFake, extra: `"stream":true`, script: &streamScript{recv: words("", "a", "", "b", ""), res: stopped},
			want: []string{"role", "content:a", "content:b", "finish:stop", "[DONE]"},
		},
		"no content at all": {
			alias: aliasFake, extra: streamWithUsage, script: &streamScript{recv: words(), res: stopped},
			want: []string{"role", "finish:stop", "usage:3/2/5", "[DONE]"},
		},
		"provider finish reason kept": {
			alias: aliasFake, extra: `"stream":true`,
			script: &streamScript{recv: words("a"), res: provider.ChatResult{FinishReason: provider.FinishLength}},
			want:   []string{"role", "content:a", "finish:length", "[DONE]"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{stream: tc.script})
			rec := e.post(t, chatBody(tc.alias, tc.extra), nil)
			wantFrames(t, recFrames(t, rec, tc.alias), tc.want)
			wantOutcome(t, e.oneEvent(t), store.OutcomeSuccess, "")
			if tc.script != nil {
				if recvs, closes := e.fake.stream(t).counts(); closes != 1 {
					t.Errorf("stream closed %d times after %d Recv calls, want once", closes, recvs)
				}
			}
		})
	}
}

// The stream request reaches the adapter like a plain one: catalog model, reasoning
// effort and a deadline.
func TestStreamRequestRouting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{stream: &streamScript{recv: words("a"), res: stopped}})
		start := time.Now()
		rec := e.post(t, chatBody(aliasFake, `"stream":true,"temperature":0.5`),
			map[string]string{chatapi.DeadlineHeader: "700"})
		recFrames(t, rec, aliasFake)
		calls := e.fake.calls()
		if len(calls) != 1 {
			t.Fatalf("adapter calls = %d, want 1", len(calls))
		}
		r := calls[0]
		if r.Model != fakeModel || r.ReasoningEffort != fakeReasoning || r.Temperature == nil || *r.Temperature != 0.5 {
			t.Errorf("adapter request = %+v", r)
		}
		if d := e.fake.deadline(t); !d.Equal(start.Add(700 * time.Millisecond)) {
			t.Errorf("deadline = start + %v, want start + 700ms", d.Sub(start))
		}
	})
}

// spyRecorder is a ResponseRecorder that logs every WriteHeader, Write and Flush call,
// and the body length at each Flush. The first Flush takes firstFlush.
type spyRecorder struct {
	*httptest.ResponseRecorder
	calls      []string
	flushedAt  []int
	firstFlush time.Duration
}

func newSpyRecorder() *spyRecorder { return &spyRecorder{ResponseRecorder: httptest.NewRecorder()} }

func (r *spyRecorder) WriteHeader(code int) {
	r.calls = append(r.calls, "header")
	r.ResponseRecorder.WriteHeader(code)
}

func (r *spyRecorder) Write(p []byte) (int, error) {
	r.calls = append(r.calls, "write")
	return r.ResponseRecorder.Write(p)
}

func (r *spyRecorder) WriteString(s string) (int, error) {
	r.calls = append(r.calls, "write")
	return r.ResponseRecorder.WriteString(s)
}

func (r *spyRecorder) Flush() {
	if len(r.flushedAt) == 0 && r.firstFlush > 0 {
		<-time.After(r.firstFlush)
	}
	r.calls = append(r.calls, "flush")
	r.flushedAt = append(r.flushedAt, r.Body.Len())
	r.ResponseRecorder.Flush()
}

// flushed returns the body up to the last Flush: what the client has seen.
func (r *spyRecorder) flushed() string {
	if len(r.flushedAt) == 0 {
		return ""
	}
	return r.Body.String()[:r.flushedAt[len(r.flushedAt)-1]]
}

// Nothing is committed before the first delta, and each chunk is flushed before the
// next Recv, so the client sees it while the provider is still working.
func TestStreamFlushesEachChunk(t *testing.T) {
	type seen struct {
		flushedEvents int // complete events up to the last Flush
		unflushed     int // bytes written after the last Flush
	}
	var (
		rec *spyRecorder
		got []seen
	)
	texts := []string{"a", "b", "c"}
	e := newEnv(t, setup{stream: &streamScript{res: stopped, recv: func(ctx context.Context, i int) (string, error) {
		f := rec.flushed()
		if f != "" && !strings.HasSuffix(f, "\n\n") {
			t.Errorf("Recv %d: flushed body %q ends inside an event", i, f)
		}
		got = append(got, seen{flushedEvents: strings.Count(f, "\n\n"), unflushed: rec.Body.Len() - len(f)})
		return words(texts...)(ctx, i)
	}}})
	rec = newSpyRecorder()
	e.h.ServeHTTP(rec, chatRequest(t.Context(), chatBody(aliasFake, `"stream":true`), nil))
	wantFrames(t, recFrames(t, rec.ResponseRecorder, aliasFake),
		[]string{"role", "content:a", "content:b", "content:c", "finish:stop", "[DONE]"})
	// Recv 0 runs before the 200; Recv i then follows the flushed role chunk and i deltas.
	want := []seen{{0, 0}, {2, 0}, {3, 0}, {4, 0}}
	if !slices.Equal(got, want) {
		t.Errorf("reply at each Recv = %+v, want %+v", got, want)
	}
	// One flush per event, each right after it.
	var ends []int
	for i, c := range rec.Body.String() {
		if c == '\n' && i > 0 && rec.Body.String()[i-1] == '\n' {
			ends = append(ends, i+1)
		}
	}
	if !slices.Equal(rec.flushedAt, ends) {
		t.Errorf("flushes at body offsets %v, want one at the end of each event %v", rec.flushedAt, ends)
	}
}

// Until the first delta a failure is a normal JSON error with its mapped status.
func TestStreamFailsBeforeFirstByte(t *testing.T) {
	cases := map[string]struct {
		alias      string
		script     *streamScript
		status     int
		typ        string
		code       string
		retryable  bool
		retryAfter string
		usageCode  string
		opened     bool // the adapter returned a stream, which must be closed
	}{
		"mock-error": {
			alias: aliasError, status: http.StatusServiceUnavailable, typ: apierror.TypeAPI,
			code: apierror.CodeProviderUnavailable, retryable: true, usageCode: "provider_unavailable",
		},
		"Stream rate limited": {
			alias: aliasFake, script: &streamScript{open: func(context.Context) error {
				return &provider.Error{
					Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: 2 * time.Second,
					Provider: "fake", Status: http.StatusTooManyRequests, Err: errors.New(providerDetail),
				}
			}},
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "2", usageCode: "rate_limited",
		},
		"Stream plain error": {
			alias: aliasFake, script: &streamScript{open: func(context.Context) error { return errors.New("boom " + providerDetail) }},
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError, usageCode: "provider_error",
		},
		"first Recv rate limited": {
			alias: aliasFake, opened: true,
			script: &streamScript{recv: wordsThen(func(context.Context) error {
				return &provider.Error{
					Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: 1500 * time.Millisecond,
					Provider: "fake", Status: http.StatusTooManyRequests,
				}
			})},
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "2", usageCode: "rate_limited",
		},
		"first Recv broken": {
			alias: aliasFake, opened: true,
			script: &streamScript{recv: wordsThen(func(ctx context.Context) error {
				return provider.Broken(ctx, "fake", errors.New(providerDetail))
			})},
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError, usageCode: "provider_error",
		},
		"first Recv retryable 500": {
			alias: aliasFake, opened: true,
			script: &streamScript{recv: wordsThen(func(context.Context) error {
				return &provider.Error{Class: provider.ClassProviderError, Retryable: true, Provider: "fake", Status: 500}
			})},
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			usageCode: "provider_unavailable",
		},
		"first Recv plain error": {
			alias: aliasFake, opened: true,
			script: &streamScript{recv: wordsThen(func(context.Context) error { return errors.New("boom") })},
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError, usageCode: "provider_error",
		},
		"first Recv until the deadline": {
			alias: aliasFake, opened: true,
			script: &streamScript{recv: wordsThen(func(ctx context.Context) error {
				<-ctx.Done()
				return provider.Broken(ctx, "fake", nil)
			})},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout, usageCode: "timeout",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// The fake clock makes the deadline case exact.
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{stream: tc.script})
				rec := e.post(t, chatBody(tc.alias, streamWithUsage), map[string]string{chatapi.DeadlineHeader: "50"})
				wantError(t, rec, tc.status, tc.typ, tc.code, "", tc.retryable)
				if got := sent(rec).Get("Retry-After"); got != tc.retryAfter {
					t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
				}
				for _, leak := range []string{"secret-provider-detail", "boom", "data:"} {
					if strings.Contains(rec.Body.String(), leak) {
						t.Errorf("body contains %q: %s", leak, rec.Body)
					}
				}
				wantOutcome(t, e.oneEvent(t), store.OutcomeError, tc.usageCode)
				if tc.opened {
					if recvs, closes := e.fake.stream(t).counts(); recvs != 1 || closes != 1 {
						t.Errorf("Recv calls %d, closes %d; want 1 and 1", recvs, closes)
					}
				}
			})
		})
	}
}

// A client that leaves before the first delta gets nothing, and the attempt is cancelled.
func TestStreamClientGoneBeforeFirstByte(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newEnv(t, setup{stream: &streamScript{recv: wordsThen(func(callCtx context.Context) error {
		cancel()
		<-callCtx.Done()
		return provider.Broken(callCtx, "fake", callCtx.Err())
	})}})
	rec := newSpyRecorder()
	e.h.ServeHTTP(rec, chatRequest(ctx, chatBody(aliasFake, `"stream":true`), nil))
	if len(rec.calls) != 0 {
		t.Errorf("writer calls = %q, want none", rec.calls)
	}
	wantOutcome(t, e.oneEvent(t), store.OutcomeCancelled, "cancelled")
}

// A stream that breaks after the first byte ends with what was sent: no error event,
// no [DONE] and no usage chunk, so the client can tell it from a finished one.
func TestStreamBroken(t *testing.T) {
	for _, extra := range []string{`"stream":true`, streamWithUsage} {
		t.Run(extra, func(t *testing.T) {
			e := newEnv(t, setup{})
			rec := e.post(t, chatBody(aliasBroken, extra), nil)
			wantFrames(t, recFrames(t, rec, aliasBroken), []string{"role", "content:Mock", "content: answer:"})
			if strings.Contains(rec.Body.String(), "error") {
				t.Errorf("body has an error event: %s", rec.Body)
			}
			ev := e.oneEvent(t)
			wantOutcome(t, ev, store.OutcomeError, "provider_error")
			if ev.Provider != catalog.ProviderMock || ev.Model != mock.ModelBrokenStream || ev.RequestID != reqID {
				t.Errorf("usage event = %+v", ev)
			}
		})
	}
}

// After the first byte the first cause that ends the stream wins: the class of the Recv
// error, not what the context says afterwards.
func TestStreamEndsAfterFirstByte(t *testing.T) {
	cases := map[string]struct {
		// fail ends the stream at the second Recv; cancel cancels the client's request.
		fail      func(ctx context.Context, cancel context.CancelFunc) error
		outcome   string
		errorCode string
		// ctxErr is the error of the upstream context that fail saw; nil skips the check.
		ctxErr error
	}{
		"client disconnects": {
			fail: func(ctx context.Context, cancel context.CancelFunc) error {
				cancel()
				<-ctx.Done()
				return provider.Broken(ctx, "fake", ctx.Err())
			},
			outcome: store.OutcomeCancelled, errorCode: "cancelled", ctxErr: context.Canceled,
		},
		"provider error, then the client leaves": {
			fail: func(ctx context.Context, cancel context.CancelFunc) error {
				err := provider.Broken(ctx, "fake", errors.New("connection reset"))
				cancel()
				return err
			},
			outcome: store.OutcomeError, errorCode: "provider_error", ctxErr: context.Canceled,
		},
		"cancelled class": {
			fail: func(context.Context, context.CancelFunc) error {
				return &provider.Error{Class: provider.ClassCancelled, Provider: "fake"}
			},
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"plain error wrapping context.Canceled": {
			fail: func(context.Context, context.CancelFunc) error {
				return fmt.Errorf("read: %w", context.Canceled)
			},
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"plain error": {
			fail:    func(context.Context, context.CancelFunc) error { return errors.New("boom") },
			outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"plain error wrapping context.DeadlineExceeded": {
			fail: func(context.Context, context.CancelFunc) error {
				return fmt.Errorf("read: %w", context.DeadlineExceeded)
			},
			outcome: store.OutcomeError, errorCode: "timeout",
		},
		"timeout class": {
			fail: func(context.Context, context.CancelFunc) error {
				return &provider.Error{Class: provider.ClassTimeout, Provider: "fake"}
			},
			outcome: store.OutcomeError, errorCode: "timeout",
		},
		"retryable provider error": {
			fail: func(context.Context, context.CancelFunc) error {
				return &provider.Error{Class: provider.ClassProviderError, Retryable: true, Provider: "fake", Status: 500}
			},
			outcome: store.OutcomeError, errorCode: "provider_unavailable",
		},
		"rate limited": {
			fail: func(context.Context, context.CancelFunc) error {
				return &provider.Error{Class: provider.ClassRateLimited, Retryable: true, Provider: "fake", Status: 429}
			},
			outcome: store.OutcomeError, errorCode: "rate_limited",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var ctxErr error
			e := newEnv(t, setup{stream: &streamScript{res: stopped, recv: wordsThen(func(callCtx context.Context) error {
				err := tc.fail(callCtx, cancel)
				ctxErr = callCtx.Err()
				return err
			}, "a")}})
			rec := e.postCtx(ctx, t, chatBody(aliasFake, streamWithUsage), nil)

			wantFrames(t, recFrames(t, rec, aliasFake), []string{"role", "content:a"})
			wantOutcome(t, e.oneEvent(t), tc.outcome, tc.errorCode) // the insert context is live too
			if tc.ctxErr != nil && !errors.Is(ctxErr, tc.ctxErr) {
				t.Errorf("upstream context error = %v, want %v", ctxErr, tc.ctxErr)
			}
			if recvs, closes := e.fake.stream(t).counts(); recvs != 2 || closes != 1 {
				t.Errorf("Recv calls %d, closes %d; want 2 and 1", recvs, closes)
			}
		})
	}
}

// The request budget also bounds the stream: when it runs out mid-stream the stream
// ends without [DONE] and the attempt is a timeout. The fake clock makes it exact.
func TestStreamDeadline(t *testing.T) {
	cases := map[string]struct {
		s      setup
		alias  string
		header string // X-Request-Deadline-Ms; "" for none
		want   []string
	}{
		// The mock sends a chunk every 20ms, so two arrive within 50ms.
		"header budget": {
			s: setup{chunkDelay: 20 * time.Millisecond}, alias: aliasEcho, header: "50",
			want: []string{"role", "content:Mock", "content: answer:"},
		},
		"maximum deadline": {
			s: setup{chunkDelay: 20 * time.Millisecond, maxDeadline: 50 * time.Millisecond}, alias: aliasEcho,
			want: []string{"role", "content:Mock", "content: answer:"},
		},
		"fake provider breaks at the deadline": {
			s: setup{stream: &streamScript{recv: wordsThen(func(ctx context.Context) error {
				<-ctx.Done()
				return provider.Broken(ctx, "fake", nil)
			}, "a")}},
			alias: aliasFake, header: "50", want: []string{"role", "content:a"},
		},
		"fake provider returns the context error": {
			s: setup{stream: &streamScript{recv: wordsThen(func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			}, "a")}},
			alias: aliasFake, header: "50", want: []string{"role", "content:a"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, tc.s)
				var header map[string]string
				if tc.header != "" {
					header = map[string]string{chatapi.DeadlineHeader: tc.header}
				}
				rec := e.post(t, chatBody(tc.alias, streamWithUsage), header)
				wantFrames(t, recFrames(t, rec, tc.alias), tc.want)
				ev := e.oneEvent(t)
				wantOutcome(t, ev, store.OutcomeError, "timeout")
				if ev.LatencyMs != 50 {
					t.Errorf("latency_ms = %d, want the 50ms budget", ev.LatencyMs)
				}
			})
		})
	}
}

// opWriter is a ResponseWriter with write-deadline and FlushError support, as
// http.Server's is. It logs every call, and fails the failWrite-th Write or the
// failFlush-th flush (counting from 1) with err. From the slowFrom-th Write on, each
// Write takes slowBy, like a client that reads slowly. The first Write adds "reply" to
// order.
type opWriter struct {
	slowFrom  int
	slowBy    time.Duration
	order     *orderLog
	header    http.Header
	sent      http.Header
	status    int
	body      strings.Builder
	ops       []string // "header", "deadline", "clear", "write", "flush"; a failed call ends in "!"
	deadlines []time.Time
	writes    int
	flushes   int
	failWrite int
	failFlush int
	err       error
}

func newOpWriter() *opWriter { return &opWriter{header: http.Header{}} }

func (w *opWriter) Header() http.Header { return w.header }

func (w *opWriter) WriteHeader(code int) {
	if w.sent == nil {
		w.ops = append(w.ops, "header")
		w.status = code
		w.sent = w.header.Clone()
	}
}

func (w *opWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	w.writes++
	if w.writes == 1 {
		w.order.add("reply")
	}
	if w.slowFrom > 0 && w.writes >= w.slowFrom {
		<-time.After(w.slowBy)
	}
	if w.writes == w.failWrite {
		w.ops = append(w.ops, "write!")
		return 0, w.err
	}
	w.ops = append(w.ops, "write")
	return w.body.Write(p)
}

func (w *opWriter) FlushError() error {
	w.flushes++
	if w.flushes == w.failFlush {
		w.ops = append(w.ops, "flush!")
		return w.err
	}
	w.ops = append(w.ops, "flush")
	return nil
}

func (w *opWriter) SetWriteDeadline(d time.Time) error {
	if d.IsZero() {
		w.ops = append(w.ops, "clear")
		return nil
	}
	w.ops = append(w.ops, "deadline")
	w.deadlines = append(w.deadlines, d)
	return nil
}

func (w *opWriter) last() string {
	if len(w.ops) == 0 {
		return ""
	}
	return w.ops[len(w.ops)-1]
}

// Each event gets its own write deadline of now + 2s, which is cleared after its flush,
// so a provider that is slow to send the next chunk is never blamed on the client.
func TestStreamWriteDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newOpWriter()
		var atRecv []string
		e := newEnv(t, setup{stream: &streamScript{res: stopped,
			recv: func(ctx context.Context, i int) (string, error) {
				atRecv = append(atRecv, w.last())
				// The provider takes longer than the write deadline between chunks.
				<-time.After(3 * time.Second)
				return words("a", "b")(ctx, i)
			}}})
		start := time.Now()
		e.h.ServeHTTP(w, chatRequest(t.Context(), chatBody(aliasFake, streamWithUsage), nil))

		wantFrames(t, frames(t, w.status, w.sent, w.body.String(), aliasFake),
			[]string{"role", "content:a", "content:b", "finish:stop", "usage:3/2/5", "[DONE]"})
		want := []string{"header"}
		for range 6 {
			want = append(want, "deadline", "write", "flush", "clear")
		}
		if !slices.Equal(w.ops, want) {
			t.Errorf("writer calls = %q,\nwant %q", w.ops, want)
		}
		// Recv 0 runs before the reply; every later Recv runs with no deadline set.
		if wantAt := []string{"", "clear", "clear"}; !slices.Equal(atRecv, wantAt) {
			t.Errorf("last writer call at each Recv = %q, want %q", atRecv, wantAt)
		}
		// Recv i returns at start + 3s * (i+1): the role chunk and "a" follow Recv 0, "b"
		// follows Recv 1, and the last three events follow the io.EOF of Recv 2.
		var got []time.Duration
		for _, d := range w.deadlines {
			got = append(got, d.Sub(start))
		}
		wantDeadlines := []time.Duration{5 * time.Second, 5 * time.Second, 8 * time.Second,
			11 * time.Second, 11 * time.Second, 11 * time.Second}
		if !slices.Equal(got, wantDeadlines) {
			t.Errorf("write deadlines = start + %v, want start + %v (now + 2s at each event)", got, wantDeadlines)
		}
		wantOutcome(t, e.oneEvent(t), store.OutcomeSuccess, "")
	})
}

// A write or flush that fails means the client is gone: the stream stops at once and the
// attempt is cancelled, whichever event failed.
func TestStreamWriteFailure(t *testing.T) {
	// Events: 1 role, 2 "a", 3 "b", 4 finish, 5 usage, 6 [DONE]. want lists what the
	// writer holds; after a failed flush that includes the unflushed event.
	// Recv 0 ("a") runs before event 1, Recv 1 ("b") after event 2, and Recv 2 (io.EOF)
	// after event 3, so recvs is the number of Recv calls before the failed event.
	cases := map[string]struct {
		failWrite, failFlush int
		err                  error
		want                 []string // events the client got
		recvs                int
	}{
		"role chunk write":         {failWrite: 1, err: io.ErrClosedPipe, recvs: 1},
		"role chunk flush":         {failFlush: 1, err: io.ErrClosedPipe, want: []string{"role"}, recvs: 1},
		"content write":            {failWrite: 3, err: io.ErrClosedPipe, want: []string{"role", "content:a"}, recvs: 2},
		"content flush":            {failFlush: 2, err: io.ErrClosedPipe, want: []string{"role", "content:a"}, recvs: 1},
		"content deadline expired": {failWrite: 2, err: os.ErrDeadlineExceeded, want: []string{"role"}, recvs: 1},
		"finish chunk write": {
			failWrite: 4, err: os.ErrDeadlineExceeded, want: []string{"role", "content:a", "content:b"}, recvs: 3,
		},
		"usage chunk write": {
			failWrite: 5, err: io.ErrClosedPipe, want: []string{"role", "content:a", "content:b", "finish:stop"}, recvs: 3,
		},
		// [DONE] was written but never reached the client.
		"[DONE] flush": {
			failFlush: 6, err: io.ErrClosedPipe,
			want:  []string{"role", "content:a", "content:b", "finish:stop", "usage:3/2/5", "[DONE]"},
			recvs: 3,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newOpWriter()
				w.failWrite, w.failFlush, w.err = tc.failWrite, tc.failFlush, tc.err
				e := newEnv(t, setup{stream: &streamScript{recv: words("a", "b"), res: stopped}})
				e.h.ServeHTTP(w, chatRequest(t.Context(), chatBody(aliasFake, streamWithUsage), nil))

				wantFrames(t, frames(t, w.status, w.sent, w.body.String(), aliasFake), tc.want)
				if l := w.last(); !strings.HasSuffix(l, "!") {
					t.Errorf("writer calls = %q, want none after the failed one", w.ops)
				}
				wantOutcome(t, e.oneEvent(t), store.OutcomeCancelled, "cancelled")
				s := e.fake.stream(t)
				if recvs, closes := s.counts(); recvs != tc.recvs || closes != 1 {
					t.Errorf("Recv calls %d, closes %d; want %d and 1: no reading after the failed write",
						recvs, closes, tc.recvs)
				}
				if s.ctx.Err() == nil {
					t.Error("upstream context still live after the handler returned")
				}
			})
		})
	}
}

// logRecord is one line of the handler's JSON log.
type logRecord map[string]any

func attemptLogs(t *testing.T, logs *bytes.Buffer) []logRecord {
	t.Helper()
	var out []logRecord
	sc := bufio.NewScanner(logs)
	for sc.Scan() {
		var r logRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("log line %q: %v", sc.Text(), err)
		}
		if r["msg"] == "provider attempt" {
			out = append(out, r)
		}
	}
	return out
}

// The attempt log and the request span carry the time from arrival to the first flushed
// chunk; an attempt that sent no chunk has none. The interval must span the key lookup
// (30ms, after chatapi.Arrival), the wait for the first delta (the mock's 20ms) and the
// first flush (7ms): 57ms. A timer that starts in the handler or stops before the flush
// reads less.
func TestStreamTimeToFirstChunk(t *testing.T) {
	cases := map[string]struct {
		alias string
		extra string
		want  float64 // milliseconds; -1 means absent
	}{
		"stream":             {alias: aliasEcho, extra: `"stream":true`, want: 57},
		"broken stream":      {alias: aliasBroken, extra: `"stream":true`, want: 57},
		"failed before byte": {alias: aliasError, extra: `"stream":true`, want: -1},
		"plain completion":   {alias: aliasEcho, want: -1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				spans := tracetest.NewSpanRecorder()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
				ctx, span := tp.Tracer("test").Start(t.Context(), "request")
				e := newEnv(t, setup{
					arrival: true, lookupDelay: 30 * time.Millisecond, chunkDelay: 20 * time.Millisecond, logs: &logs,
				})
				rec := newSpyRecorder()
				rec.firstFlush = 7 * time.Millisecond
				e.h.ServeHTTP(rec, chatRequest(ctx, chatBody(tc.alias, tc.extra), nil))
				span.End()

				recs := attemptLogs(t, &logs)
				if len(recs) != 1 {
					t.Fatalf("attempt log lines = %d, want 1; log %s", len(recs), logs.String())
				}
				got, ok := recs[0]["time_to_first_chunk_ms"]
				switch {
				case tc.want < 0 && ok:
					t.Errorf("time_to_first_chunk_ms = %v, want none", got)
				case tc.want >= 0 && got != tc.want:
					t.Errorf("time_to_first_chunk_ms = %v (present %v), want %v", got, ok, tc.want)
				}

				ended := spans.Ended()
				if len(ended) != 1 {
					t.Fatalf("ended spans = %d, want 1", len(ended))
				}
				var attr *int64
				for _, kv := range ended[0].Attributes() {
					if string(kv.Key) == chatapi.TTFCSpanAttribute {
						v := kv.Value.AsInt64()
						attr = &v
					}
				}
				switch {
				case tc.want < 0 && attr != nil:
					t.Errorf("span %s = %d, want none", chatapi.TTFCSpanAttribute, *attr)
				case tc.want >= 0 && (attr == nil || float64(*attr) != tc.want):
					t.Errorf("span %s = %v, want %v", chatapi.TTFCSpanAttribute, attr, tc.want)
				}
			})
		})
	}
	if chatapi.TTFCSpanAttribute != "gateway.time_to_first_chunk_ms" {
		t.Errorf("TTFCSpanAttribute = %q", chatapi.TTFCSpanAttribute)
	}
}

// step is one Recv answer, returned after wait. The wait ignores the context, like a
// provider that has the answer buffered.
type step struct {
	wait time.Duration
	text string
	err  error
}

func steps(ss ...step) func(context.Context, int) (string, error) {
	return func(_ context.Context, i int) (string, error) {
		<-time.After(ss[i].wait)
		return ss[i].text, ss[i].err
	}
}

// Every write deadline is capped at the call deadline + 2s, so a slow reader cannot
// keep the stream past the shutdown drain. Only events sent after the call deadline
// (the tail after an io.EOF) can reach the cap.
func TestStreamWriteDeadlineCap(t *testing.T) {
	const s = time.Second
	cases := map[string]struct {
		header string // X-Request-Deadline-Ms; "" means the 10s maximum
		recv   func(context.Context, int) (string, error)
		w      *opWriter
		want   []string
		// deadlines are the write deadlines from the start of the request.
		deadlines []time.Duration
	}{
		// "b" at 9.5s keeps now + 2s; the tail after the 10.5s io.EOF is capped at 12s.
		"io.EOF after the deadline": {
			recv:      steps(step{text: "a"}, step{wait: 9500 * time.Millisecond, text: "b"}, step{wait: s, err: io.EOF}),
			w:         newOpWriter(),
			want:      []string{"role", "content:a", "content:b", "finish:stop", "usage:3/2/5", "[DONE]"},
			deadlines: []time.Duration{2 * s, 2 * s, 11500 * time.Millisecond, 12 * s, 12 * s, 12 * s},
		},
		// io.EOF at 9.5s: the finish chunk keeps now + 2s, but its write takes 1s, and so
		// does the next one, so usage and [DONE] go out after the deadline.
		"io.EOF before the deadline, slow client": {
			recv: steps(step{text: "a"}, step{wait: 9500 * time.Millisecond, err: io.EOF}),
			w: func() *opWriter {
				w := newOpWriter()
				w.slowFrom, w.slowBy = 3, s
				return w
			}(),
			want:      []string{"role", "content:a", "finish:stop", "usage:3/2/5", "[DONE]"},
			deadlines: []time.Duration{2 * s, 2 * s, 11500 * time.Millisecond, 12 * s, 12 * s},
		},
		// The cap follows the call deadline, not the maximum.
		"header budget": {
			header:    "1000",
			recv:      steps(step{text: "a"}, step{wait: 1500 * time.Millisecond, err: io.EOF}),
			w:         newOpWriter(),
			want:      []string{"role", "content:a", "finish:stop", "usage:3/2/5", "[DONE]"},
			deadlines: []time.Duration{2 * s, 2 * s, 3 * s, 3 * s, 3 * s},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{stream: &streamScript{recv: tc.recv, res: stopped}})
				var header map[string]string
				if tc.header != "" {
					header = map[string]string{chatapi.DeadlineHeader: tc.header}
				}
				start := time.Now()
				e.h.ServeHTTP(tc.w, chatRequest(t.Context(), chatBody(aliasFake, streamWithUsage), header))

				wantFrames(t, frames(t, tc.w.status, tc.w.sent, tc.w.body.String(), aliasFake), tc.want)
				var got []time.Duration
				for _, d := range tc.w.deadlines {
					got = append(got, d.Sub(start))
				}
				if !slices.Equal(got, tc.deadlines) {
					t.Errorf("write deadlines = start + %v, want start + %v", got, tc.deadlines)
				}
				// The tail after io.EOF completes the stream even past the deadline.
				wantOutcome(t, e.oneEvent(t), store.OutcomeSuccess, "")
			})
		})
	}
}

// Once the call deadline has passed or the client has left, text that Recv still
// returns is not sent. An io.EOF after the deadline still completes the stream.
func TestStreamStopsWhenContextEnds(t *testing.T) {
	cases := map[string]struct {
		// after answers the second Recv; cancel cancels the client's request.
		after     func(ctx context.Context, cancel context.CancelFunc) (string, error)
		want      []string
		outcome   string
		errorCode string
	}{
		"buffered text after the deadline": {
			after: func(ctx context.Context, _ context.CancelFunc) (string, error) {
				<-ctx.Done()
				return "late", nil
			},
			want:    []string{"role", "content:a"},
			outcome: store.OutcomeError, errorCode: "timeout",
		},
		"buffered text after the client left": {
			after: func(ctx context.Context, cancel context.CancelFunc) (string, error) {
				cancel()
				<-ctx.Done()
				return "late", nil
			},
			want:    []string{"role", "content:a"},
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"io.EOF after the deadline": {
			after: func(ctx context.Context, _ context.CancelFunc) (string, error) {
				<-ctx.Done()
				return "", io.EOF
			},
			want:    []string{"role", "content:a", "finish:stop", "usage:3/2/5", "[DONE]"},
			outcome: store.OutcomeSuccess,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				e := newEnv(t, setup{stream: &streamScript{res: stopped, recv: func(callCtx context.Context, i int) (string, error) {
					if i == 0 {
						return "a", nil
					}
					if i == 1 {
						return tc.after(callCtx, cancel)
					}
					t.Errorf("Recv %d after the context ended", i)
					return "", io.EOF
				}}})
				rec := e.postCtx(ctx, t, chatBody(aliasFake, streamWithUsage), map[string]string{chatapi.DeadlineHeader: "50"})

				wantFrames(t, recFrames(t, rec, aliasFake), tc.want)
				if strings.Contains(rec.Body.String(), "late") {
					t.Errorf("body has the text returned after the context ended: %s", rec.Body)
				}
				wantOutcome(t, e.oneEvent(t), tc.outcome, tc.errorCode)
				if recvs, closes := e.fake.stream(t).counts(); recvs != 2 || closes != 1 {
					t.Errorf("Recv calls %d, closes %d; want 2 and 1", recvs, closes)
				}
			})
		})
	}
}

// The provider stream is closed, exactly once, before the usage insert, however the
// stream ends; after a failed first Recv it is also closed before the error reply.
func TestStreamClosedBeforeUsage(t *testing.T) {
	cases := map[string]struct {
		recv      func(context.Context, int) (string, error)
		failWrite int
		want      []string
	}{
		"success": {recv: words("a"), want: []string{"reply", "close", "insert"}},
		// The client is still connected, so nothing but Close stops the provider.
		"write failure": {recv: words("a", "b"), failWrite: 2, want: []string{"reply", "close", "insert"}},
		"broken stream": {
			recv: wordsThen(func(ctx context.Context) error { return provider.Broken(ctx, "fake", nil) }, "a"),
			want: []string{"reply", "close", "insert"},
		},
		"deadline mid-stream": {
			recv: wordsThen(func(ctx context.Context) error {
				<-ctx.Done()
				return provider.Broken(ctx, "fake", nil)
			}, "a"),
			want: []string{"reply", "close", "insert"},
		},
		"failed first Recv": {
			recv: wordsThen(func(ctx context.Context) error { return provider.Broken(ctx, "fake", nil) }),
			want: []string{"close", "reply", "insert"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				order := &orderLog{}
				w := newOpWriter()
				w.order, w.failWrite, w.err = order, tc.failWrite, io.ErrClosedPipe
				e := newEnv(t, setup{order: order, stream: &streamScript{recv: tc.recv, res: stopped, order: order}})
				e.h.ServeHTTP(w, chatRequest(t.Context(), chatBody(aliasFake, streamWithUsage),
					map[string]string{chatapi.DeadlineHeader: "50"}))

				if got := order.list(); !slices.Equal(got, tc.want) {
					t.Errorf("calls = %q, want %q", got, tc.want)
				}
				e.oneEvent(t)
			})
		})
	}
}

// A first delta that arrives after the budget ended or the client left is not sent:
// nothing is committed yet, so the reply is the normal pre-byte one. An io.EOF is a
// complete answer, so it still completes the stream.
func TestStreamFirstDeltaAfterContextEnds(t *testing.T) {
	cases := map[string]struct {
		// first answers the first Recv; cancel cancels the client's request.
		first     func(ctx context.Context, cancel context.CancelFunc) (string, error)
		check     func(t *testing.T, rec *spyRecorder)
		outcome   string
		errorCode string
	}{
		"text after the deadline": {
			first: func(ctx context.Context, _ context.CancelFunc) (string, error) {
				<-ctx.Done()
				return "late", nil
			},
			check: func(t *testing.T, rec *spyRecorder) {
				t.Helper()
				// The attempt was sent and may be billed, so the timeout is not retryable.
				wantError(t, rec.ResponseRecorder, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout,
					"", false)
			},
			outcome: store.OutcomeError, errorCode: "timeout",
		},
		"text after the client left": {
			first: func(ctx context.Context, cancel context.CancelFunc) (string, error) {
				cancel()
				<-ctx.Done()
				return "late", nil
			},
			check: func(t *testing.T, rec *spyRecorder) {
				t.Helper()
				if len(rec.calls) != 0 {
					t.Errorf("writer calls = %q, want none", rec.calls)
				}
			},
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"io.EOF after the deadline": {
			first: func(ctx context.Context, _ context.CancelFunc) (string, error) {
				<-ctx.Done()
				return "", io.EOF
			},
			check: func(t *testing.T, rec *spyRecorder) {
				t.Helper()
				wantFrames(t, recFrames(t, rec.ResponseRecorder, aliasFake), []string{"role", "finish:stop", "[DONE]"})
			},
			outcome: store.OutcomeSuccess,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				order := &orderLog{}
				e := newEnv(t, setup{order: order, stream: &streamScript{res: stopped, order: order,
					recv: func(callCtx context.Context, i int) (string, error) {
						if i == 0 {
							return tc.first(callCtx, cancel)
						}
						t.Errorf("Recv %d after the first", i)
						return "", io.EOF
					}}})
				rec := newSpyRecorder()
				e.h.ServeHTTP(rec, chatRequest(ctx, chatBody(aliasFake, `"stream":true`),
					map[string]string{chatapi.DeadlineHeader: "50"}))

				tc.check(t, rec)
				if tc.outcome != store.OutcomeSuccess {
					for _, bad := range []string{"data:", "late"} {
						if strings.Contains(rec.Body.String(), bad) {
							t.Errorf("body contains %q: %s", bad, rec.Body)
						}
					}
					if ct := sent(rec.ResponseRecorder).Get("Content-Type"); ct == "text/event-stream" {
						t.Error("SSE headers sent for a pre-byte failure")
					}
				}
				wantOutcome(t, e.oneEvent(t), tc.outcome, tc.errorCode)
				if recvs, _ := e.fake.stream(t).counts(); recvs != 1 {
					t.Errorf("Recv calls = %d, want 1", recvs)
				}
				if got := order.list(); !slices.Equal(got, []string{"close", "insert"}) {
					t.Errorf("calls = %q, want the stream closed once, before the usage insert", got)
				}
			})
		})
	}
}
