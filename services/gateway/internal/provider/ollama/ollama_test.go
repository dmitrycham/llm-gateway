package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

const model = "qwen3.5:4b"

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

func (l *memListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 11434} }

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

// fake serves h as the Ollama chat endpoint; it fails the test on any other path.
func fake(t *testing.T, h http.HandlerFunc) *Adapter {
	t.Helper()
	l := newMemListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != chatPath {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	// The trailing slash must not double up in the request path.
	return New("http://ollama.test/", &http.Transport{DialContext: l.dial})
}

func chatReq() provider.ChatRequest {
	return provider.ChatRequest{
		Model: model,
		Messages: []provider.Message{
			{Role: provider.RoleDeveloper, Content: "be brief"},
			{Role: provider.RoleUser, Content: "hi", Name: "ann"},
		},
	}
}

// sse writes events as data lines and flushes after each one.
func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	f, _ := w.(http.Flusher)
	for _, e := range events {
		fmt.Fprintf(w, "data: %s\n\n", e)
		if f != nil {
			f.Flush()
		}
	}
}

func chunk(content string, finish *string) string {
	b, _ := json.Marshal(map[string]any{
		"object":  "chat.completion.chunk",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content}, "finish_reason": finish}},
	})
	return string(b)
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

func TestRequestMapping(t *testing.T) {
	var bodies []map[string]any
	a := fake(t, func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Errorf("decode: %v", err)
		}
		bodies = append(bodies, m)
		if m["stream"] == true {
			sse(w, chunk("x", ptr("stop")), "[DONE]")
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`)
	})

	plain := chatReq()
	plain.MaxOutputTokens = ptr(50)
	plain.Temperature = ptr(0.0) // zero is set, so it must be sent
	plain.Stop = []string{"END"}
	plain.Seed = ptr(int64(42))
	plain.ReasoningEffort = "none"
	if _, err := a.Generate(t.Context(), plain); err != nil {
		t.Fatal(err)
	}
	s, err := a.Stream(t.Context(), chatReq())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := drain(t, s); !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	s.Close()

	got := bodies[0]
	msgs := got["messages"].([]any)
	if r := msgs[0].(map[string]any)["role"]; r != "system" {
		t.Errorf("developer role sent as %v, want system", r)
	}
	if n := msgs[1].(map[string]any)["name"]; n != "ann" {
		t.Errorf("name = %v", n)
	}
	want := map[string]any{
		"model": model, "stream": false, "max_tokens": 50.0, "temperature": 0.0, "seed": 42.0,
		"reasoning_effort": "none",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	for _, k := range []string{"top_p", "presence_penalty", "frequency_penalty", "stream_options"} {
		if _, ok := got[k]; ok {
			t.Errorf("unset field %s was sent", k)
		}
	}

	opts, _ := bodies[1]["stream_options"].(map[string]any)
	if opts["include_usage"] != true {
		t.Errorf("stream request lacks include_usage: %v", bodies[1])
	}
	for _, k := range []string{"max_tokens", "temperature", "stop", "seed", "reasoning_effort"} {
		if _, ok := bodies[1][k]; ok {
			t.Errorf("unset field %s was sent on the stream request", k)
		}
	}
}

func TestGenerate(t *testing.T) {
	a := fake(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":"c1","object":"chat.completion","model":"qwen3.5:4b",
			"choices":[{"index":0,"message":{"role":"assistant","content":"Hello!","reasoning":"secret"},"finish_reason":"length"}],
			"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}}`)
	})
	res, err := a.Generate(t.Context(), chatReq())
	if err != nil {
		t.Fatal(err)
	}
	if res.Content != "Hello!" || res.FinishReason != provider.FinishLength || res.Provider != "ollama" || res.Model != model {
		t.Errorf("result = %+v", res)
	}
	if res.UsageSource != provider.UsageFromProvider || res.Usage.InputTokens != 12 || res.Usage.OutputTokens != 3 {
		t.Errorf("usage = %+v (%s)", res.Usage, res.UsageSource)
	}
}

func TestGenerateWithoutUsage(t *testing.T) {
	a := fake(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	})
	res, err := a.Generate(t.Context(), chatReq())
	if err != nil {
		t.Fatal(err)
	}
	if res.UsageSource != provider.UsageUnknown || res.Usage != (provider.Usage{}) {
		t.Errorf("usage = %+v (%s), want unknown", res.Usage, res.UsageSource)
	}
}

func TestGenerateBadResponses(t *testing.T) {
	for name, body := range map[string]string{
		"not json":       `<html>`,
		"no choices":     `{"choices":[]}`,
		"tool_calls end": `{"choices":[{"message":{"content":""},"finish_reason":"tool_calls"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			a := fake(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) })
			_, err := a.Generate(t.Context(), chatReq())
			if e := asErr(t, err); e.Class != provider.ClassProviderError || e.Retryable {
				t.Errorf("error = %+v, want a non-retryable provider_error", e)
			}
		})
	}
}

func TestStream(t *testing.T) {
	a := fake(t, func(w http.ResponseWriter, _ *http.Request) {
		sse(w,
			`{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			`{"choices":[{"index":0,"delta":{"reasoning":"thinking hard"},"finish_reason":null}]}`,
			chunk("Hel", nil),
			chunk("lo", nil),
			chunk("", ptr("stop")),
			`{"choices":[],"usage":{"prompt_tokens":9,"completion_tokens":2}}`,
			"[DONE]",
		)
	})
	s, err := a.Stream(t.Context(), chatReq())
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
	if strings.Join(chunks, "|") != "Hel|lo" {
		t.Errorf("chunks = %q, want content only (no reasoning, no empty deltas)", chunks)
	}
	res := s.Result()
	if res.Content != "Hello" || res.FinishReason != provider.FinishStop {
		t.Errorf("result = %+v", res)
	}
	if res.UsageSource != provider.UsageFromProvider || res.Usage.InputTokens != 9 || res.Usage.OutputTokens != 2 {
		t.Errorf("usage = %+v (%s)", res.Usage, res.UsageSource)
	}
}

func TestStreamBroken(t *testing.T) {
	cases := map[string][]string{
		"cut before [DONE]":        {chunk("Hel", nil)},
		"finish but no [DONE]":     {chunk("Hel", ptr("stop"))},
		"[DONE] without finish":    {chunk("Hel", nil), "[DONE]"},
		"error event (openai)":     {chunk("Hel", nil), `{"error":{"message":"model crashed"}}`},
		"error event (native)":     {chunk("Hel", nil), `{"error":"model crashed"}`},
		"garbage event":            {chunk("Hel", nil), `{not json`},
		"unexpected finish reason": {chunk("Hel", ptr("tool_calls")), "[DONE]"},
	}
	for name, events := range cases {
		t.Run(name, func(t *testing.T) {
			a := fake(t, func(w http.ResponseWriter, _ *http.Request) { sse(w, events...) })
			s, err := a.Stream(t.Context(), chatReq())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			_, err = drain(t, s)
			if !errors.Is(err, provider.ErrStreamBroken) {
				t.Fatalf("stream ended with %v, want ErrStreamBroken", err)
			}
			if e := asErr(t, err); e.Class != provider.ClassProviderError || e.Retryable {
				t.Errorf("error = %+v", e)
			}
			if strings.HasPrefix(name, "error event") && !strings.Contains(err.Error(), "model crashed") {
				t.Errorf("error %q lacks the provider message", err)
			}
		})
	}
}

func TestStatusMapping(t *testing.T) {
	cases := []struct {
		status    int
		body      string
		header    string
		class     provider.Class
		retryable bool
		text      string
	}{
		{404, `{"error":{"message":"model \"qwen3.5:4b\" not found, try pulling it first","type":"api_error"}}`, "", provider.ClassProviderError, false, `model "qwen3.5:4b": model`},
		{429, `{"error":"busy"}`, "2", provider.ClassRateLimited, true, "busy"},
		{500, `oops`, "", provider.ClassProviderError, true, "Internal Server Error"},
		{400, `{"error":{"message":"bad"}}`, "", provider.ClassProviderError, false, "bad"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint(c.status), func(t *testing.T) {
			a := fake(t, func(w http.ResponseWriter, _ *http.Request) {
				if c.header != "" {
					w.Header().Set("Retry-After", c.header)
				}
				w.WriteHeader(c.status)
				fmt.Fprint(w, c.body)
			})
			for _, call := range []func() error{
				func() error { _, err := a.Generate(t.Context(), chatReq()); return err },
				func() error { _, err := a.Stream(t.Context(), chatReq()); return err },
			} {
				e := asErr(t, call())
				if e.Class != c.class || e.Retryable != c.retryable || e.Status != c.status || !strings.Contains(e.Error(), c.text) {
					t.Errorf("error = %+v (%q)", e, e.Error())
				}
			}
			if c.status == 429 {
				_, err := a.Generate(t.Context(), chatReq())
				if asErr(t, err).RetryAfter != 2*time.Second {
					t.Errorf("RetryAfter = %v", asErr(t, err).RetryAfter)
				}
			}
		})
	}
}

func TestConnectionRefused(t *testing.T) {
	l := newMemListener()
	l.Close() // nothing accepts connections
	_, err := New("http://ollama.test", &http.Transport{DialContext: l.dial}).Generate(t.Context(), chatReq())
	if e := asErr(t, err); e.Class != provider.ClassProviderUnavailable || !e.Retryable {
		t.Errorf("error = %+v, want a retryable provider_unavailable", e)
	}
}

// The request deadline bounds the call, and the provider sees the request cancelled,
// so a local model stops generating for a client that has gone.
func TestDeadline(t *testing.T) {
	gone := make(chan struct{}, 2)
	a := fake(t, func(w http.ResponseWriter, r *http.Request) {
		// Like a real server, read the body first: net/http notices a client that has
		// gone only once the request body is consumed.
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get("Accept") == "text/event-stream" {
			sse(w, chunk("Hel", nil)) // headers and one chunk, then stall
		}
		<-r.Context().Done()
		gone <- struct{}{}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := a.Generate(ctx, chatReq())
	if e := asErr(t, err); e.Class != provider.ClassTimeout || !e.Retryable {
		t.Errorf("plain past the deadline = %+v, want timeout", e)
	}

	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	s, err := a.Stream(ctx, chatReq())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	text, err := drain(t, s)
	if text != "Hel" || !errors.Is(err, provider.ErrStreamBroken) || asErr(t, err).Class != provider.ClassTimeout {
		t.Errorf("stream past the deadline: text %q, err %v; want a broken stream with class timeout", text, err)
	}

	for range 2 {
		select {
		case <-gone:
		case <-time.After(5 * time.Second):
			t.Fatal("the provider never saw the request cancelled")
		}
	}
}

// Close mid-stream cancels the request, and Recv then reports the stream as closed.
func TestCloseMidStream(t *testing.T) {
	gone := make(chan struct{})
	a := fake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		sse(w, chunk("Hel", nil))
		<-r.Context().Done()
		close(gone)
	})
	s, err := a.Stream(t.Context(), chatReq())
	if err != nil {
		t.Fatal(err)
	}
	if c, err := s.Recv(); err != nil || c != "Hel" {
		t.Fatalf("Recv = %q, %v", c, err)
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
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider never saw the request cancelled")
	}
}

const embedModel = "nomic-embed-text"

// fakeEmbed serves h as the Ollama embeddings endpoint; it fails the test on any other path.
func fakeEmbed(t *testing.T, h http.HandlerFunc) *Adapter {
	t.Helper()
	l := newMemListener()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != embeddingsPath {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return New("http://ollama.test/", &http.Transport{DialContext: l.dial})
}

func embedReq(texts ...string) provider.EmbeddingRequest {
	return provider.EmbeddingRequest{
		Model:      embedModel,
		Texts:      texts,
		Dimensions: 3,
		Operation:  "embed_document",
	}
}

func TestEmbedRequestAndHappyPath(t *testing.T) {
	var gotBody map[string]any
	var gotContentType, gotAccept string
	a := fakeEmbed(t, func(w http.ResponseWriter, r *http.Request) {
		gotContentType = r.Header.Get("Content-Type")
		gotAccept = r.Header.Get("Accept")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode request: %v", err)
		}
		fmt.Fprint(w, `{"object":"list","model":"nomic-embed-text","data":[`+
			`{"object":"embedding","index":0,"embedding":[0.1,0.2,0.3]},`+
			`{"object":"embedding","index":1,"embedding":[0.4,0.5,0.6]}`+
			`],"usage":{"prompt_tokens":14,"total_tokens":14}}`)
	})

	res, err := a.Embed(t.Context(), embedReq("hello", "world"))
	if err != nil {
		t.Fatal(err)
	}
	if gotContentType != "application/json" || gotAccept != "" {
		t.Errorf("headers Content-Type=%q Accept=%q, want application/json and empty", gotContentType, gotAccept)
	}
	if gotBody["model"] != embedModel {
		t.Errorf("request model = %v, want %q", gotBody["model"], embedModel)
	}
	if inputs, ok := gotBody["input"].([]any); !ok || len(inputs) != 2 || inputs[0] != "hello" || inputs[1] != "world" {
		t.Errorf("request input = %#v, want [hello world]", gotBody["input"])
	}
	if res.Provider != "ollama" || res.Model != embedModel || res.Dimensions != 3 {
		t.Errorf("result metadata = %+v", res)
	}
	if res.UsageSource != provider.UsageFromProvider || res.Usage.InputTokens != 14 || res.Usage.OutputTokens != 0 {
		t.Errorf("usage = %+v (%s), want input=14 output=0 provider", res.Usage, res.UsageSource)
	}
	if len(res.Vectors) != 2 || !slices.Equal(res.Vectors[0], []float64{0.1, 0.2, 0.3}) || !slices.Equal(res.Vectors[1], []float64{0.4, 0.5, 0.6}) {
		t.Errorf("vectors = %v", res.Vectors)
	}
}

func TestEmbedReordersOutOfOrderIndices(t *testing.T) {
	a := fakeEmbed(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[`+
			`{"index":2,"embedding":[7,8,9]},`+
			`{"index":0,"embedding":[1,2,3]},`+
			`{"index":1,"embedding":[4,5,6]}`+
			`]}`)
	})

	res, err := a.Embed(t.Context(), embedReq("a", "b", "c"))
	if err != nil {
		t.Fatal(err)
	}
	want := [][]float64{{1, 2, 3}, {4, 5, 6}, {7, 8, 9}}
	if len(res.Vectors) != len(want) {
		t.Fatalf("got %d vectors, want %d", len(res.Vectors), len(want))
	}
	for i := range want {
		if !slices.Equal(res.Vectors[i], want[i]) {
			t.Errorf("vector[%d] = %v, want %v", i, res.Vectors[i], want[i])
		}
	}
	if res.UsageSource != provider.UsageUnknown || res.Usage != (provider.Usage{}) {
		t.Errorf("usage = %+v (%s), want zero/unknown when omitted", res.Usage, res.UsageSource)
	}
}

func TestEmbedInfersDimensionsWhenUnset(t *testing.T) {
	a := fakeEmbed(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0.5,-0.5]}]}`)
	})
	res, err := a.Embed(t.Context(), provider.EmbeddingRequest{
		Model: embedModel, Texts: []string{"one"}, Dimensions: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dimensions != 2 {
		t.Errorf("Dimensions = %d, want 2", res.Dimensions)
	}
}

func TestEmbedZeroCoordinateValid(t *testing.T) {
	a := fakeEmbed(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"index":0,"embedding":[0,0.2]}]}`)
	})
	res, err := a.Embed(t.Context(), provider.EmbeddingRequest{
		Model: embedModel, Texts: []string{"one"}, Dimensions: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Vectors) != 1 || !slices.Equal(res.Vectors[0], []float64{0, 0.2}) {
		t.Errorf("vectors = %v, want [[0 0.2]]", res.Vectors)
	}
}

func TestEmbedBadResponses(t *testing.T) {
	cases := map[string]struct {
		dims int
		body string
	}{
		"not json":           {dims: 3, body: `<html>`},
		"too few vectors":    {dims: 3, body: `{"data":[{"index":0,"embedding":[1,2,3]}]}`},
		"too many vectors":   {dims: 3, body: `{"data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[4,5,6]},{"index":2,"embedding":[7,8,9]}]}`},
		"duplicate index":    {dims: 3, body: `{"data":[{"index":0,"embedding":[1,2,3]},{"index":0,"embedding":[4,5,6]}]}`},
		"negative index":     {dims: 3, body: `{"data":[{"index":-1,"embedding":[1,2,3]},{"index":1,"embedding":[4,5,6]}]}`},
		"index out of range": {dims: 3, body: `{"data":[{"index":0,"embedding":[1,2,3]},{"index":2,"embedding":[4,5,6]}]}`},
		"dimension mismatch": {dims: 3, body: `{"data":[{"index":0,"embedding":[1,2]},{"index":1,"embedding":[4,5,6]}]}`},
		"inconsistent dims":  {dims: 0, body: `{"data":[{"index":0,"embedding":[1,2,3]},{"index":1,"embedding":[4,5]}]}`},
		"empty vector":       {dims: 3, body: `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[4,5,6]}]}`},
		"empty vector unset": {dims: 0, body: `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[4,5,6]}]}`},
		"null coordinate":    {dims: 3, body: `{"data":[{"index":0,"embedding":[null,0.2,0.3]},{"index":1,"embedding":[0.4,0.5,0.6]}]}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := fakeEmbed(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tc.body) })
			req := embedReq("a", "b")
			req.Dimensions = tc.dims
			_, err := a.Embed(t.Context(), req)
			if e := asErr(t, err); e.Class != provider.ClassProviderError || e.Retryable {
				t.Errorf("error = %+v, want non-retryable provider_error", e)
			}
		})
	}
}

func TestEmbedStatusMapping(t *testing.T) {
	cases := []struct {
		status     int
		body       string
		header     string
		class      provider.Class
		retryable  bool
		retryAfter time.Duration
		text       string
	}{
		{404, `{"error":{"message":"model not found"}}`, "", provider.ClassProviderError, false, 0, `model "nomic-embed-text": model not found`},
		{429, `{"error":"busy"}`, "3", provider.ClassRateLimited, true, 3 * time.Second, "busy"},
		{500, `oops`, "", provider.ClassProviderError, true, 0, "Internal Server Error"},
		{503, `{"error":"loading model"}`, "", provider.ClassProviderError, true, 0, "loading model"},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint(c.status), func(t *testing.T) {
			a := fakeEmbed(t, func(w http.ResponseWriter, _ *http.Request) {
				if c.header != "" {
					w.Header().Set("Retry-After", c.header)
				}
				w.WriteHeader(c.status)
				fmt.Fprint(w, c.body)
			})
			_, err := a.Embed(t.Context(), embedReq("hello"))
			e := asErr(t, err)
			if e.Class != c.class || e.Retryable != c.retryable || e.Status != c.status || !strings.Contains(e.Error(), c.text) {
				t.Errorf("error = %+v (%q)", e, e.Error())
			}
			if e.RetryAfter != c.retryAfter {
				t.Errorf("RetryAfter = %v, want %v", e.RetryAfter, c.retryAfter)
			}
		})
	}
}

func TestEmbedTransportAndTimeoutErrors(t *testing.T) {
	t.Run("connection refused", func(t *testing.T) {
		l := newMemListener()
		l.Close()
		_, err := New("http://ollama.test", &http.Transport{DialContext: l.dial}).Embed(t.Context(), embedReq("hello"))
		if e := asErr(t, err); e.Class != provider.ClassProviderUnavailable || !e.Retryable {
			t.Errorf("error = %+v, want retryable provider_unavailable", e)
		}
	})

	t.Run("cancelled in flight", func(t *testing.T) {
		entered := make(chan struct{})
		gone := make(chan struct{})
		a := fakeEmbed(t, func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			close(entered)
			<-r.Context().Done()
			close(gone)
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := a.Embed(ctx, embedReq("hello"))
			errCh <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the provider never received the embedding request")
		}
		cancel()
		if e := asErr(t, <-errCh); e.Class != provider.ClassCancelled || e.Retryable {
			t.Errorf("error = %+v, want non-retryable cancelled", e)
		}
		select {
		case <-gone:
		case <-time.After(5 * time.Second):
			t.Fatal("the provider never saw the embedding request cancelled")
		}
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		a := fakeEmbed(t, func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		})
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		_, err := a.Embed(ctx, embedReq("hello"))
		if e := asErr(t, err); e.Class != provider.ClassTimeout || !e.Retryable {
			t.Errorf("error = %+v, want retryable timeout", e)
		}
	})
}
