package internalapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const (
	keyHashHeader     = internalapi.IdempotencyKeyHashHeader
	requestHashHeader = internalapi.IdempotencyRequestHashHeader
)

// Two valid header values: 64 lowercase hex characters.
var (
	testKeyHash     = strings.Repeat("ab12", 16)
	testRequestHash = strings.Repeat("cd34", 16)
)

// stubChat records every request and the time left on its context, then runs fn, or
// answers "stub answer" when fn is nil.
type stubChat struct {
	mu        sync.Mutex
	fn        func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error)
	reqs      []provider.ChatRequest
	remaining []time.Duration
}

func (s *stubChat) Generate(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	if d, ok := ctx.Deadline(); ok {
		s.remaining = append(s.remaining, time.Until(d))
	}
	fn := s.fn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return provider.ChatResult{
		Content: "stub answer", Provider: catalog.ProviderOllama, Model: req.Model,
		Usage: provider.Usage{InputTokens: 3, OutputTokens: 2}, UsageSource: provider.UsageFromProvider,
		FinishReason: provider.FinishStop,
	}, nil
}

func (s *stubChat) Stream(context.Context, provider.ChatRequest) (provider.ChatStream, error) {
	return nil, errors.New("stubChat: the internal route must not stream")
}

func (s *stubChat) calls() []provider.ChatRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

// localEntry is a local model whose alias, provider model and reasoning effort all differ.
func localEntry() catalog.Entry {
	return catalog.Entry{
		Alias: "local-chat", Provider: catalog.ProviderOllama, ProviderModel: "local-model:7b",
		Capabilities: []string{"temperature"}, ReasoningEffort: "low",
	}
}

func cloudEntry() catalog.Entry {
	return catalog.Entry{
		Alias: "cloud-chat", Provider: catalog.ProviderOllama, ProviderModel: "cloud-model",
		Capabilities: []string{"temperature"}, Locality: catalog.LocalityCloud,
	}
}

// chatEnv is the handler behind the same middleware as on the internal listener, with both
// operations on one entry served by stub.
type chatEnv struct {
	h    http.Handler
	stub *stubChat
	rec  *fakeRecorder
	obs  *fakeObserver
	logs *bytes.Buffer
}

func newChatEnv(entry catalog.Entry, stub *stubChat) *chatEnv {
	e := &chatEnv{stub: stub, rec: &fakeRecorder{}, obs: &fakeObserver{}, logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	route := provider.Route{Entry: entry, Adapter: stub}
	e.h = chatChain(internalapi.NewChat(internalapi.ChatConfig{
		Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
	}, e.rec, e.obs, logger))
	return e
}

func chatChain(h http.Handler) http.Handler {
	return internalapi.Arrival(requestid.Middleware(h))
}

func serve(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func newChatRequest(ctx context.Context, body string) *http.Request {
	req := newValidRequest(ctx, body)
	req.URL.Path = "/internal/v1/chat/completions"
	return req
}

// internalChatBody is a valid body for operation; extra is added to the top level.
func internalChatBody(operation, extra string) string {
	b := fmt.Sprintf(`{"operation":%q,"messages":[{"role":"user","content":"hello there"}],"max_output_tokens":64`, operation)
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

// internalChatBodyMessages are the messages of internalChatBody.
var internalChatBodyMessages = []provider.Message{{Role: provider.RoleUser, Content: "hello there"}}

// messagesJSON is msgs as the messages field of either chat API.
func messagesJSON(t *testing.T, msgs []provider.Message) string {
	t.Helper()
	ms := make([]map[string]string, len(msgs))
	for i, m := range msgs {
		ms[i] = map[string]string{"role": m.Role, "content": m.Content}
	}
	b, err := json.Marshal(ms)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// assertNoAttempt checks that a refused request made no provider call and left no record.
func (e *chatEnv) assertNoAttempt(t *testing.T) {
	t.Helper()
	if n := len(e.stub.calls()); n != 0 {
		t.Errorf("provider calls = %d, want 0", n)
	}
	if n := len(e.rec.all()); n != 0 {
		t.Errorf("RecordAttempt calls = %d, want 0", n)
	}
	if n := len(e.obs.all()); n != 0 {
		t.Errorf("ObserveAttempt calls = %d, want 0", n)
	}
}

// wantAttempt is the one attempt assertAttempt expects. sent are the messages as the
// provider got them; redactions nil means SQL NULL, which differs from an empty map.
type wantAttempt struct {
	operation  string
	entry      catalog.Entry
	locality   string
	outcome    string
	errorCode  string
	sent       []provider.Message
	redactions pii.Counts
	// usage and usageSource are the counts the usage row must carry: the adapter's on
	// success, zeros and "" (stored as unknown) on any failure.
	usage       provider.Usage
	usageSource string
}

// stubUsage is the usage of the default stubChat answer.
var stubUsage = provider.Usage{InputTokens: 3, OutputTokens: 2}

// tokens converts a test count to the int32 of the usage row.
func tokens(n int) int32 { return store.ClampTokens(n) }

// assertAttempt checks that the request left exactly one usage row, audit event and metric.
func (e *chatEnv) assertAttempt(t *testing.T, want wantAttempt) {
	t.Helper()
	attempts := e.rec.all()
	if len(attempts) != 1 {
		t.Fatalf("RecordAttempt calls = %d, want 1", len(attempts))
	}
	got := attempts[0]
	if got.ctxErr != nil {
		t.Errorf("RecordAttempt ran with a done context: %v", got.ctxErr)
	}
	ws := uuid.MustParse(testWorkspaceID)
	// ApplicationID stays zero (SQL NULL): an internal call has no application.
	wantUsage := store.UsageEvent{
		WorkspaceID: ws, RequestID: testRequestID, Operation: want.operation,
		Provider: want.entry.Provider, Model: want.entry.ProviderModel, Attempt: 1,
		LatencyMs: got.usage.LatencyMs, Outcome: want.outcome, ErrorCode: want.errorCode,
		PIIRedactions: want.redactions,
		InputTokens:   tokens(want.usage.InputTokens), OutputTokens: tokens(want.usage.OutputTokens),
		CacheWriteTokens: tokens(want.usage.CacheWriteTokens), CacheReadTokens: tokens(want.usage.CacheReadTokens),
		UsageSource: want.usageSource,
	}
	// DeepEqual also tells nil PIIRedactions from {}.
	if !reflect.DeepEqual(got.usage, wantUsage) {
		t.Errorf("usage event = %+v,\nwant %+v", got.usage, wantUsage)
	}
	wantAudit := store.AuditEvent{
		WorkspaceID: ws, RequestID: testRequestID, Operation: want.operation,
		ModelAlias: want.entry.Alias, Locality: want.locality, Provider: want.entry.Provider,
		Model: want.entry.ProviderModel, Attempt: 1, PIIMode: pii.ModeRedact,
		Outcome: want.outcome, ErrorCode: want.errorCode, PromptSHA256: provider.PromptHash(want.sent),
	}
	if !reflect.DeepEqual(got.audit, wantAudit) {
		t.Errorf("audit event = %+v,\nwant %+v", got.audit, wantAudit)
	}
	result := want.errorCode
	if want.outcome == store.OutcomeSuccess {
		result = metrics.ResultSuccess
	}
	wantObserved := []observedAttempt{{model: want.entry.Alias, adapter: want.entry.Provider, result: result}}
	if observed := e.obs.all(); !slices.Equal(observed, wantObserved) {
		t.Errorf("ObserveAttempt = %+v, want %+v", observed, wantObserved)
	}
}

// decodeExact decodes JSON without rounding numbers.
func decodeExact(t *testing.T, data []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode %q: %v", data, err)
	}
	return v
}

func TestInternalChatHappyPaths(t *testing.T) {
	fields := []string{
		"content", "finish_reason", "latency_ms", "model", "provider", "replayed", "request_id", "usage", "usage_source",
	}
	withMetadata := slices.Sorted(slices.Values(append(slices.Clone(fields), "client_metadata")))
	cases := map[string]struct {
		operation string
		requestID string
		metadata  string // "" when not sent
		fields    []string
	}{
		"condense": {operation: "condense", requestID: testRequestID, fields: fields},
		"generate": {operation: "generate", requestID: testRequestID, fields: fields},
		"generate with client_metadata": {
			operation: "generate", requestID: testRequestID, fields: withMetadata,
			// 2^53 + 1 is the first integer float64 cannot hold.
			metadata: `{"n": 9007199254740993, "f": 1.10, "s": "<a> & é 日本", "nested": {"list": [null, true]}}`,
		},
		"generate with empty client_metadata": {
			operation: "generate", requestID: testRequestID, metadata: `{}`, fields: withMetadata,
		},
		"ULID request ID": {operation: "condense", requestID: testULID, fields: fields},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec, obs := &fakeRecorder{}, &fakeObserver{}
			entry := catalog.Entry{Alias: "default-chat", Provider: catalog.ProviderMock, ProviderModel: mock.ModelEcho}
			route := provider.Route{Entry: entry, Adapter: mock.New(0)}
			h := chatChain(internalapi.NewChat(internalapi.ChatConfig{
				Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
			}, rec, obs, slog.New(slog.DiscardHandler)))

			body := `{"operation":"` + tc.operation + `","max_output_tokens":64,"messages":[` +
				`{"role":"system","content":"be brief"},{"role":"user","content":"two plus two"}]`
			if tc.metadata != "" {
				body += `,"client_metadata":` + tc.metadata
			}
			req := newChatRequest(t.Context(), body+"}")
			req.Header.Set(requestid.Header, tc.requestID)
			rr := serve(h, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
			if got := rr.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			if got := rr.Header().Get(requestid.Header); got != tc.requestID {
				t.Errorf("X-Request-ID = %q, want %q", got, tc.requestID)
			}
			var resp map[string]json.RawMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if got := slices.Sorted(maps.Keys(resp)); !slices.Equal(got, tc.fields) {
				t.Errorf("response fields = %q, want %q", got, tc.fields)
			}
			// The raw JSON also pins the types: a quoted number would not match.
			for field, want := range map[string]string{
				"content":       `"Mock answer: two plus two"`,
				"finish_reason": `"stop"`,
				"provider":      `"mock"`,
				"model":         `"echo"`, // the provider model, not the alias
				// The cache counts are always sent; the mock has none.
				"usage":        `{"input_tokens":5,"output_tokens":5,"cache_write_tokens":0,"cache_read_tokens":0}`,
				"usage_source": `"estimated"`,
				"replayed":     `false`,
				"request_id":   `"` + tc.requestID + `"`,
			} {
				if got := string(resp[field]); got != want {
					t.Errorf("%s = %s, want %s", field, got, want)
				}
			}
			var latency int64
			if err := json.Unmarshal(resp["latency_ms"], &latency); err != nil || latency < 0 {
				t.Errorf("latency_ms = %s (%v), want an integer of at least 0", resp["latency_ms"], err)
			}
			if tc.metadata != "" {
				got, want := decodeExact(t, resp["client_metadata"]), decodeExact(t, []byte(tc.metadata))
				if !reflect.DeepEqual(got, want) {
					t.Errorf("client_metadata = %v, want %v", got, want)
				}
			}

			attempts := rec.all()
			if len(attempts) != 1 {
				t.Fatalf("RecordAttempt calls = %d, want 1", len(attempts))
			}
			u, a := attempts[0].usage, attempts[0].audit
			if u.Operation != tc.operation || u.ApplicationID.Valid || u.RequestID != tc.requestID || u.Outcome != store.OutcomeSuccess {
				t.Errorf("usage event = %+v", u)
			}
			// The mock counts words: 2 + 3 in, 5 out, marked as estimated.
			if u.InputTokens != 5 || u.OutputTokens != 5 || u.CacheWriteTokens != 0 || u.CacheReadTokens != 0 ||
				u.UsageSource != provider.UsageEstimated {
				t.Errorf("usage row counts = %+v, want 5/5/0/0 estimated", u)
			}
			if a.Operation != tc.operation || a.ApplicationID.Valid || a.RequestID != tc.requestID || a.Outcome != store.OutcomeSuccess {
				t.Errorf("audit event = %+v", a)
			}
		})
	}
}

// Each operation goes to its own configured model, and the catalog and request settings
// reach the adapter.
func TestInternalChatRoutesByOperation(t *testing.T) {
	zero, warm := 0.0, 0.7
	condense := catalog.Entry{
		Alias: "small", Provider: catalog.ProviderOllama, ProviderModel: "small-model",
		Capabilities: []string{"temperature"}, ReasoningEffort: "none",
	}
	generate := catalog.Entry{
		Alias: "large", Provider: catalog.ProviderOllama, ProviderModel: "large-model",
		Capabilities: []string{"temperature"}, ReasoningEffort: "high",
	}
	cases := map[string]struct {
		operation   string
		extra       string
		temperature *float64
		entry       catalog.Entry
	}{
		"condense, temperature unset": {operation: "condense", entry: condense},
		"condense, temperature 0":     {operation: "condense", extra: `"temperature":0`, temperature: &zero, entry: condense},
		"generate, temperature unset": {operation: "generate", entry: generate},
		"generate, temperature 0.7":   {operation: "generate", extra: `"temperature":0.7`, temperature: &warm, entry: generate},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stubs := map[string]*stubChat{"condense": {}, "generate": {}}
			e := &chatEnv{stub: stubs[tc.operation], rec: &fakeRecorder{}, obs: &fakeObserver{}}
			e.h = chatChain(internalapi.NewChat(internalapi.ChatConfig{
				Condense:    provider.Route{Entry: condense, Adapter: stubs["condense"]},
				Generate:    provider.Route{Entry: generate, Adapter: stubs["generate"]},
				MaxDeadline: 10 * time.Second,
			}, e.rec, e.obs, slog.New(slog.DiscardHandler)))

			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(tc.operation, tc.extra)))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
			total := len(stubs["condense"].calls()) + len(stubs["generate"].calls())
			calls := e.stub.calls()
			if len(calls) != 1 || total != 1 {
				t.Fatalf("calls to the %s model = %d, to both = %d; want 1 and 1", tc.operation, len(calls), total)
			}
			maxTokens := 64
			// DeepEqual follows the pointers, and every field left out here must be unset.
			want := provider.ChatRequest{
				Model: tc.entry.ProviderModel, Messages: internalChatBodyMessages, MaxOutputTokens: &maxTokens,
				Temperature: tc.temperature, ReasoningEffort: tc.entry.ReasoningEffort, Operation: tc.operation,
			}
			if !reflect.DeepEqual(calls[0], want) {
				t.Errorf("adapter request = %+v,\nwant %+v", calls[0], want)
			}
			e.assertAttempt(t, wantAttempt{
				operation: tc.operation, entry: tc.entry, locality: catalog.LocalityLocal,
				outcome: store.OutcomeSuccess, sent: internalChatBodyMessages,
				usage: stubUsage, usageSource: provider.UsageFromProvider,
			})
		})
	}
}

func TestInternalChatIdempotencyHeaders(t *testing.T) {
	upper := strings.ToUpper(testKeyHash)
	cases := map[string]struct {
		key, request []string // the values of each header; nil when not sent
		operation    string   // generate when empty
		param        string   // "" when the request is accepted
	}{
		"none":                      {},
		"none, condense":            {operation: "condense"},
		"both valid":                {key: []string{testKeyHash}, request: []string{testRequestHash}},
		"both valid and equal":      {key: []string{testKeyHash}, request: []string{testKeyHash}},
		"both valid, condense":      {key: []string{testKeyHash}, request: []string{testRequestHash}, operation: "condense", param: keyHashHeader},
		"only key":                  {key: []string{testKeyHash}, param: requestHashHeader},
		"only key, condense":        {key: []string{testKeyHash}, operation: "condense", param: requestHashHeader},
		"only request":              {request: []string{testRequestHash}, param: keyHashHeader},
		"only a malformed key":      {key: []string{"nope"}, param: requestHashHeader},
		"only a malformed request":  {request: []string{"nope"}, param: keyHashHeader},
		"only an empty key":         {key: []string{""}, param: requestHashHeader},
		"empty key":                 {key: []string{""}, request: []string{testRequestHash}, param: keyHashHeader},
		"empty request":             {key: []string{testKeyHash}, request: []string{""}, param: requestHashHeader},
		"both empty":                {key: []string{""}, request: []string{""}, param: keyHashHeader},
		"uppercase key":             {key: []string{upper}, request: []string{testRequestHash}, param: keyHashHeader},
		"uppercase request":         {key: []string{testKeyHash}, request: []string{upper}, param: requestHashHeader},
		"63 characters":             {key: []string{testKeyHash[:63]}, request: []string{testRequestHash}, param: keyHashHeader},
		"65 characters":             {key: []string{testKeyHash}, request: []string{testRequestHash + "0"}, param: requestHashHeader},
		"not hex at the end":        {key: []string{testKeyHash[:63] + "g"}, request: []string{testRequestHash}, param: keyHashHeader},
		"not hex in the middle":     {key: []string{testKeyHash[:31] + "z" + testKeyHash[32:]}, request: []string{testRequestHash}, param: keyHashHeader},
		"key sent twice":            {key: []string{testKeyHash, testKeyHash}, request: []string{testRequestHash}, param: keyHashHeader},
		"request sent twice":        {key: []string{testKeyHash}, request: []string{testRequestHash, testRequestHash}, param: requestHashHeader},
		"key sent twice, one empty": {key: []string{testKeyHash, ""}, request: []string{testRequestHash}, param: keyHashHeader},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			op := tc.operation
			if op == "" {
				op = "generate"
			}
			req := newChatRequest(t.Context(), internalChatBody(op, ""))
			for _, v := range tc.key {
				req.Header.Add(keyHashHeader, v)
			}
			for _, v := range tc.request {
				req.Header.Add(requestHashHeader, v)
			}
			rr := serve(e.h, req)

			if tc.param == "" {
				if rr.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
				}
				if n := len(e.stub.calls()); n != 1 {
					t.Errorf("provider calls = %d, want 1", n)
				}
				return
			}
			assertAPIError(t, rr, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeInvalidRequest, false, tc.param)
			e.assertNoAttempt(t)
			for _, v := range slices.Concat(tc.key, tc.request) {
				if v != "" && strings.Contains(rr.Body.String(), v) {
					t.Errorf("error body repeats the header value %q: %s", v, rr.Body)
				}
			}
		})
	}
}

// Until LGW-60 nothing is stored: the same pair sent again makes a second call and is not
// reported as a replay.
func TestInternalChatIdempotencyNotStored(t *testing.T) {
	e := newChatEnv(localEntry(), &stubChat{})
	for i := range 2 {
		req := newChatRequest(t.Context(), internalChatBody("generate", ""))
		req.Header.Set(keyHashHeader, testKeyHash)
		req.Header.Set(requestHashHeader, testRequestHash)
		rr := serve(e.h, req)
		var resp struct {
			Replayed *bool `json:"replayed"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatalf("request %d: decode %q: %v", i, rr.Body, err)
		}
		if rr.Code != http.StatusOK || resp.Replayed == nil || *resp.Replayed {
			t.Errorf("request %d: status %d, body %s; want 200 with replayed false", i, rr.Code, rr.Body)
		}
	}
	if calls, records := len(e.stub.calls()), len(e.rec.all()); calls != 2 || records != 2 {
		t.Errorf("provider calls = %d, records = %d; want 2 and 2", calls, records)
	}
}

// When a request breaks several rules, the first check wins.
func TestInternalChatCheckOrder(t *testing.T) {
	valid := map[string]string{keyHashHeader: testKeyHash, requestHashHeader: testRequestHash}
	with := func(extra map[string]string) map[string]string {
		h := maps.Clone(valid)
		maps.Copy(h, extra)
		return h
	}
	cases := map[string]struct {
		header    map[string]string
		body      string
		status    int
		typ       string
		code      string
		retryable bool
		param     string
	}{
		"required header before hash header": {
			header: with(map[string]string{internalapi.WorkspaceIDHeader: "x", keyHashHeader: "x"}),
			body:   internalChatBody("generate", ""),
			status: http.StatusBadRequest, typ: apierror.TypeInvalidRequest, code: apierror.CodeInvalidRequest,
			param: internalapi.WorkspaceIDHeader,
		},
		"hash header before deadline 0": {
			header: with(map[string]string{internalapi.DeadlineHeader: "0", keyHashHeader: "x"}),
			body:   internalChatBody("generate", ""),
			status: http.StatusBadRequest, typ: apierror.TypeInvalidRequest, code: apierror.CodeInvalidRequest,
			param: keyHashHeader,
		},
		"hash header before body": {
			header: with(map[string]string{requestHashHeader: "x"}), body: `{not json`,
			status: http.StatusBadRequest, typ: apierror.TypeInvalidRequest, code: apierror.CodeInvalidRequest,
			param: requestHashHeader,
		},
		"deadline 0 before body": {
			header: map[string]string{internalapi.DeadlineHeader: "0"}, body: `{not json`,
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout, retryable: true,
		},
		"deadline 0 before hash headers on condense": {
			header: with(map[string]string{internalapi.DeadlineHeader: "0"}), body: internalChatBody("condense", ""),
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout, retryable: true,
		},
		"body before hash headers on condense": {
			header: valid, body: `{"operation":"condense","messages":[],"max_output_tokens":64}`,
			status: http.StatusUnprocessableEntity, typ: apierror.TypeInvalidRequest, code: apierror.CodeValidationFailed,
			param: "messages",
		},
		"client_metadata before hash headers on condense": {
			header: valid, body: internalChatBody("condense", `"client_metadata":{}`),
			status: http.StatusUnprocessableEntity, typ: apierror.TypeInvalidRequest, code: apierror.CodeValidationFailed,
			param: "client_metadata",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			req := newChatRequest(t.Context(), tc.body)
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			assertAPIError(t, serve(e.h, req), tc.status, tc.typ, tc.code, tc.retryable, tc.param)
			e.assertNoAttempt(t)
		})
	}
}

func TestInternalChatRequiredHeaders(t *testing.T) {
	cases := map[string]struct {
		header string
		value  string // "" deletes the header
	}{
		"missing X-Request-ID":            {requestid.Header, ""},
		"invalid X-Request-ID":            {requestid.Header, "not-a-uuid-or-ulid"},
		"missing X-Workspace-ID":          {internalapi.WorkspaceIDHeader, ""},
		"invalid X-Workspace-ID":          {internalapi.WorkspaceIDHeader, "not-a-uuid"},
		"unhyphenated X-Workspace-ID":     {internalapi.WorkspaceIDHeader, strings.ReplaceAll(testWorkspaceID, "-", "")},
		"missing X-Request-Deadline-Ms":   {internalapi.DeadlineHeader, ""},
		"negative X-Request-Deadline-Ms":  {internalapi.DeadlineHeader, "-10"},
		"fraction X-Request-Deadline-Ms":  {internalapi.DeadlineHeader, "1.5"},
		"with a unit X-Request-Deadline":  {internalapi.DeadlineHeader, "5s"},
		"underflowing X-Request-Deadline": {internalapi.DeadlineHeader, "-999999999999999999999999999"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			req := newChatRequest(t.Context(), internalChatBody("generate", ""))
			req.Header.Del(tc.header)
			if tc.value != "" {
				req.Header.Set(tc.header, tc.value)
			}
			assertAPIError(t, serve(e.h, req), http.StatusBadRequest, apierror.TypeInvalidRequest,
				apierror.CodeInvalidRequest, false, tc.header)
			e.assertNoAttempt(t)
		})
	}
}

func TestInternalChatDeadline(t *testing.T) {
	// newChatEnv sets a maximum of 10s.
	cases := map[string]struct {
		header string
		want   time.Duration
	}{
		"below the maximum": {"5000", 5 * time.Second},
		"at the maximum":    {"10000", 10 * time.Second},
		"above the maximum": {"60000", 10 * time.Second},
		"int64 overflow":    {"999999999999999999999999999", 10 * time.Second},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newChatEnv(localEntry(), &stubChat{})
				req := newChatRequest(t.Context(), internalChatBody("generate", ""))
				req.Header.Set(internalapi.DeadlineHeader, tc.header)
				if rr := serve(e.h, req); rr.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
				}
				if got := e.stub.remaining; len(got) != 1 || got[0] != tc.want {
					t.Errorf("time left at the provider call = %v, want [%v]", got, tc.want)
				}
			})
		})
	}
}

// delayed puts a pause between Arrival and h, like slow middleware or a slow body.
func delayed(h http.Handler, d time.Duration) http.Handler {
	return internalapi.Arrival(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-time.After(d)
		requestid.Middleware(h).ServeHTTP(w, r)
	}))
}

// The budget counts from arrival: one spent before the call is a retryable 504 without a
// call, also for a cloud model, whose messages are redacted first.
func TestInternalChatDeadlineExpiredBeforeCall(t *testing.T) {
	for name, entry := range map[string]catalog.Entry{"local": localEntry(), "cloud": cloudEntry()} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &chatEnv{stub: &stubChat{}, rec: &fakeRecorder{}, obs: &fakeObserver{}}
				route := provider.Route{Entry: entry, Adapter: e.stub}
				h := delayed(internalapi.NewChat(internalapi.ChatConfig{
					Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
				}, e.rec, e.obs, slog.New(slog.DiscardHandler)), 100*time.Millisecond)

				req := newChatRequest(t.Context(), internalChatBody("generate", ""))
				req.Header.Set(internalapi.DeadlineHeader, "50")
				assertAPIError(t, serve(h, req), http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, true, "")
				e.assertNoAttempt(t)
			})
		})
	}
}

// The response latency counts from arrival; the usage row holds the provider call alone.
func TestInternalChatLatency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
			<-time.After(50 * time.Millisecond)
			return provider.ChatResult{Content: "ok", Model: req.Model, FinishReason: provider.FinishStop}, nil
		}}
		rec := &fakeRecorder{}
		route := provider.Route{Entry: localEntry(), Adapter: stub}
		h := delayed(internalapi.NewChat(internalapi.ChatConfig{
			Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
		}, rec, &fakeObserver{}, slog.New(slog.DiscardHandler)), 100*time.Millisecond)

		rr := serve(h, newChatRequest(t.Context(), internalChatBody("generate", "")))
		var resp struct {
			LatencyMs int64 `json:"latency_ms"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || rr.Code != http.StatusOK {
			t.Fatalf("status = %d, body %s (%v)", rr.Code, rr.Body, err)
		}
		if resp.LatencyMs != 150 {
			t.Errorf("latency_ms = %d, want 150", resp.LatencyMs)
		}
		if attempts := rec.all(); len(attempts) != 1 || attempts[0].usage.LatencyMs != 50 {
			t.Errorf("recorded attempts = %+v, want one with LatencyMs 50", attempts)
		}
	})
}

func TestInternalChatBodyRejected(t *testing.T) {
	messages := func(v string) string {
		return `{"operation":"generate","max_output_tokens":64,"messages":` + v + `}`
	}
	tokens := func(v string) string {
		return `{"operation":"generate","messages":[{"role":"user","content":"hi"}],"max_output_tokens":` + v + `}`
	}
	operation := func(v string) string {
		return `{"messages":[{"role":"user","content":"hi"}],"max_output_tokens":64,"operation":` + v + `}`
	}
	temperature := func(v string) string { return internalChatBody("generate", `"temperature":`+v) }
	metadata := func(v string) string { return internalChatBody("generate", `"client_metadata":`+v) }
	long := strings.Repeat("x", 100)

	// Not a JSON object, or too large: 400 without a param.
	badRequests := map[string]string{
		"empty body":      ``,
		"invalid JSON":    `{not json`,
		"trailing data":   internalChatBody("generate", "") + `{}`,
		"JSON array":      `[` + internalChatBody("generate", "") + `]`,
		"JSON null":       `null`,
		"JSON string":     `"generate"`,
		"body over 1 MiB": messages(`[{"role":"user","content":"` + strings.Repeat("a", 1<<20) + `"}]`),
	}
	for name, body := range badRequests {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			assertAPIError(t, serve(e.h, newChatRequest(t.Context(), body)), http.StatusBadRequest,
				apierror.TypeInvalidRequest, apierror.CodeInvalidRequest, false, "")
			e.assertNoAttempt(t)
		})
	}

	// A broken field rule: 422 with its param.
	invalid := map[string]struct {
		body  string
		param string
	}{
		"unknown field model":        {internalChatBody("generate", `"model":"gpt"`), "model"},
		"unknown field stream":       {internalChatBody("generate", `"stream":false`), "stream"},
		"unknown field, other case":  {internalChatBody("generate", `"Temperature":1`), "Temperature"},
		"empty field name":           {internalChatBody("generate", `"":1`), `""`},
		"long unknown field clipped": {internalChatBody("generate", `"`+long+`":1`), long[:64] + "…"},

		"missing operation":     {`{"messages":[{"role":"user","content":"hi"}],"max_output_tokens":64}`, "operation"},
		"null operation":        {operation(`null`), "operation"},
		"operation not string":  {operation(`1`), "operation"},
		"empty operation":       {operation(`""`), "operation"},
		"embeddings operation":  {operation(`"embed_query"`), "operation"},
		"operation, other case": {operation(`"Generate"`), "operation"},

		"missing messages":          {`{"operation":"generate","max_output_tokens":64}`, "messages"},
		"null messages":             {messages(`null`), "messages"},
		"messages not a list":       {messages(`"hi"`), "messages"},
		"empty messages":            {messages(`[]`), "messages"},
		"message not an object":     {messages(`["hi"]`), "messages[0]"},
		"null message":              {messages(`[null]`), "messages[0]"},
		"missing role":              {messages(`[{"content":"hi"}]`), "messages[0].role"},
		"null role":                 {messages(`[{"role":null,"content":"hi"}]`), "messages[0].role"},
		"role not a string":         {messages(`[{"role":1,"content":"hi"}]`), "messages[0].role"},
		"role developer":            {messages(`[{"role":"developer","content":"hi"}]`), "messages[0].role"},
		"role tool":                 {messages(`[{"role":"tool","content":"hi"}]`), "messages[0].role"},
		"missing content":           {messages(`[{"role":"user"}]`), "messages[0].content"},
		"null content":              {messages(`[{"role":"user","content":null}]`), "messages[0].content"},
		"empty content":             {messages(`[{"role":"user","content":""}]`), "messages[0].content"},
		"content as a list":         {messages(`[{"role":"user","content":[{"type":"text","text":"hi"}]}]`), "messages[0].content"},
		"message name":              {messages(`[{"role":"user","content":"hi","name":"bob"}]`), "messages[0].name"},
		"null message name":         {messages(`[{"role":"user","content":"hi","name":null}]`), "messages[0].name"},
		"error in a later message":  {messages(`[{"role":"user","content":"hi"},{"role":"user","content":""}]`), "messages[1].content"},
		"missing max_output_tokens": {`{"operation":"generate","messages":[{"role":"user","content":"hi"}]}`, "max_output_tokens"},

		"max_output_tokens null":             {tokens(`null`), "max_output_tokens"},
		"max_output_tokens 0":                {tokens(`0`), "max_output_tokens"},
		"max_output_tokens negative":         {tokens(`-1`), "max_output_tokens"},
		"max_output_tokens 0.5":              {tokens(`0.5`), "max_output_tokens"},
		"max_output_tokens 1.5":              {tokens(`1.5`), "max_output_tokens"},
		"max_output_tokens tiny fraction":    {tokens(`1.0000000000000000001`), "max_output_tokens"},
		"max_output_tokens just below 1":     {tokens(`0.99999999999999999999`), "max_output_tokens"},
		"max_output_tokens just above max":   {tokens(`2147483647.00000000000001`), "max_output_tokens"},
		"max_output_tokens string":           {tokens(`"64"`), "max_output_tokens"},
		"max_output_tokens bool":             {tokens(`true`), "max_output_tokens"},
		"max_output_tokens list":             {tokens(`[64]`), "max_output_tokens"},
		"max_output_tokens 2^31":             {tokens(`2147483648`), "max_output_tokens"},
		"max_output_tokens beyond float64":   {tokens(`1e400`), "max_output_tokens"},
		"max_output_tokens exponent 1.55e1":  {tokens(`1.55e1`), "max_output_tokens"},
		"max_output_tokens exponent 5e-1":    {tokens(`5e-1`), "max_output_tokens"},
		"max_output_tokens huge exponent":    {tokens(`1e99999999999999999999`), "max_output_tokens"},
		"max_output_tokens long exponent":    {tokens(`0.` + strings.Repeat("0", 9999) + `1e100000`), "max_output_tokens"}, // ParseFloat reads it as 1
		"temperature null":                   {temperature(`null`), "temperature"},
		"temperature -0.1":                   {temperature(`-0.1`), "temperature"},
		"temperature 2.1":                    {temperature(`2.1`), "temperature"},
		"temperature string":                 {temperature(`"1"`), "temperature"},
		"temperature beyond float64":         {temperature(`1e400`), "temperature"},
		"client_metadata null":               {metadata(`null`), "client_metadata"},
		"client_metadata list":               {metadata(`[]`), "client_metadata"},
		"client_metadata string":             {metadata(`"x"`), "client_metadata"},
		"client_metadata number":             {metadata(`1`), "client_metadata"},
		"client_metadata with condense":      {internalChatBody("condense", `"client_metadata":{}`), "client_metadata"},
		"null client_metadata with condense": {internalChatBody("condense", `"client_metadata":null`), "client_metadata"},
	}
	for name, tc := range invalid {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			assertAPIError(t, serve(e.h, newChatRequest(t.Context(), tc.body)), http.StatusUnprocessableEntity,
				apierror.TypeInvalidRequest, apierror.CodeValidationFailed, false, tc.param)
			e.assertNoAttempt(t)
		})
	}
}

func TestInternalChatBodyAccepted(t *testing.T) {
	tokens := func(v string) string {
		return `{"operation":"generate","messages":[{"role":"user","content":"hi"}],"max_output_tokens":` + v + `}`
	}
	two, zero := 2.0, 0.0
	cases := map[string]struct {
		body        string
		maxTokens   int
		temperature *float64
	}{
		"max_output_tokens 1":        {body: tokens(`1`), maxTokens: 1},
		"max_output_tokens 64.0":     {body: tokens(`64.0`), maxTokens: 64},
		"max_output_tokens 6.4e1":    {body: tokens(`6.4e1`), maxTokens: 64},
		"max_output_tokens 640E-1":   {body: tokens(`640E-1`), maxTokens: 64},
		"max_output_tokens 2^31 - 1": {body: tokens(`2147483647`), maxTokens: 1<<31 - 1},
		"temperature 0":              {body: internalChatBody("condense", `"temperature":0`), maxTokens: 64, temperature: &zero},
		"temperature 2":              {body: internalChatBody("generate", `"temperature":2`), maxTokens: 64, temperature: &two},
		"every role": {
			body: `{"operation":"condense","max_output_tokens":8,"messages":[{"role":"system","content":"a"},` +
				`{"role":"user","content":"b"},{"role":"assistant","content":"c"},{"role":"user","content":"d"}]}`,
			maxTokens: 8,
		},
		"body just under 1 MiB": {
			body: `{"operation":"generate","max_output_tokens":8,"messages":[{"role":"user","content":"` +
				strings.Repeat("a", 1<<20-100) + `"}]}`,
			maxTokens: 8,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			if rr := serve(e.h, newChatRequest(t.Context(), tc.body)); rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
			calls := e.stub.calls()
			if len(calls) != 1 {
				t.Fatalf("provider calls = %d, want 1", len(calls))
			}
			if got := calls[0].MaxOutputTokens; got == nil || *got != tc.maxTokens {
				t.Errorf("MaxOutputTokens = %v, want %d", got, tc.maxTokens)
			}
			if got := calls[0].Temperature; !reflect.DeepEqual(got, tc.temperature) {
				t.Errorf("Temperature = %v, want %v", got, tc.temperature)
			}
		})
	}
}

// The limit is 16384 bytes of canonical JSON, so the caller's whitespace and escapes do
// not count, and neither does HTML escaping.
func TestInternalChatClientMetadataSize(t *testing.T) {
	const room = 16384 - len(`{"k":""}`)
	object := func(s string) string { return `{"k":"` + s + `"}` }
	escapedA := `\` + `u0061`
	cases := map[string]struct {
		metadata string
		ok       bool
	}{
		"exactly 16384 bytes":               {object(strings.Repeat("a", room)), true},
		"16385 bytes":                       {object(strings.Repeat("a", room+1)), false},
		"16384 bytes without whitespace":    {`{ "k" :` + strings.Repeat(" \n", 5000) + `"` + strings.Repeat("a", room) + `" }`, true},
		"16385 bytes without whitespace":    {`{ "k" :` + strings.Repeat(" \n", 5000) + `"` + strings.Repeat("a", room+1) + `" }`, false},
		"16384 bytes with escapes decoded":  {object(strings.Repeat(escapedA, room)), true},
		"16385 bytes with escapes decoded":  {object(strings.Repeat(escapedA, room+1)), false},
		"HTML characters count as one byte": {object(strings.Repeat("<", room)), true},
		"non-ASCII counts in bytes, fits":   {object(strings.Repeat("é", room/2)), true},
		"non-ASCII counts in bytes, over":   {object(strings.Repeat("é", room/2+1)), false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", `"client_metadata":`+tc.metadata)))
			if !tc.ok {
				env := assertAPIError(t, rr, http.StatusUnprocessableEntity, apierror.TypeInvalidRequest,
					apierror.CodeValidationFailed, false, "client_metadata")
				if env.Error.Message != "client_metadata exceeds 16 KiB" {
					t.Errorf("message = %q, want the contract's", env.Error.Message)
				}
				if got := env.Error.Details["max_bytes"]; got != float64(16384) {
					t.Errorf("details.max_bytes = %v, want 16384", got)
				}
				e.assertNoAttempt(t)
				return
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %.200s", rr.Code, rr.Body)
			}
			var resp struct {
				ClientMetadata json.RawMessage `json:"client_metadata"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(decodeExact(t, resp.ClientMetadata), decodeExact(t, []byte(tc.metadata))) {
				t.Error("client_metadata changed on the way back")
			}
		})
	}
}

// client_metadata is opaque, so any JSON object comes back with the same values. A value the
// gateway cannot encode again would lose an answer that is already paid for.
func TestInternalChatClientMetadataUnusualValues(t *testing.T) {
	cases := map[string]string{
		"number beyond float64":      `{"n":1e400}`,
		"integer beyond int64":       `{"n":123456789012345678901234567890}`,
		"negative zero":              `{"n":-0}`,
		"trailing zeros of a number": `{"n":1.100}`,
		"lone surrogate escape":      `{"s":"a\ud800b"}`,
		"escaped NUL":                `{"s":"a\u0000b"}`,
		"line separators":            "{\"s\":\"a b c\"}",
		"empty key":                  `{"":1}`,
		"gateway field names":        `{"operation":"condense","replayed":true,"request_id":"x"}`,
		"deep nesting":               `{"a":` + strings.Repeat("[", 500) + strings.Repeat("]", 500) + `}`,
	}
	for name, metadata := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(localEntry(), &stubChat{})
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", `"client_metadata":`+metadata)))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
			var resp struct {
				Replayed       bool            `json:"replayed"`
				RequestID      string          `json:"request_id"`
				ClientMetadata json.RawMessage `json:"client_metadata"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode %q: %v", rr.Body, err)
			}
			if got, want := decodeExact(t, resp.ClientMetadata), decodeExact(t, []byte(metadata)); !reflect.DeepEqual(got, want) {
				t.Errorf("client_metadata = %s, want %s", resp.ClientMetadata, metadata)
			}
			if resp.Replayed || resp.RequestID != testRequestID {
				t.Errorf("replayed = %v, request_id = %q; want false and %q", resp.Replayed, resp.RequestID, testRequestID)
			}
		})
	}
}

func TestInternalChatTemperatureCapability(t *testing.T) {
	bare := localEntry()
	bare.Capabilities = nil
	for _, op := range []string{"condense", "generate"} {
		for _, v := range []string{"0", "0.5"} {
			t.Run(op+" with temperature "+v, func(t *testing.T) {
				e := newChatEnv(bare, &stubChat{})
				rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(op, `"temperature":`+v)))
				assertAPIError(t, rr, http.StatusUnprocessableEntity, apierror.TypeInvalidRequest,
					apierror.CodeValidationFailed, false, "temperature")
				e.assertNoAttempt(t)
			})
		}
		t.Run(op+" without temperature", func(t *testing.T) {
			e := newChatEnv(bare, &stubChat{})
			if rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(op, ""))); rr.Code != http.StatusOK {
				t.Errorf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
		})
	}
	// Like any other body error, it comes before the rule on hash headers with condense.
	t.Run("condense with temperature and hash headers", func(t *testing.T) {
		e := newChatEnv(bare, &stubChat{})
		req := newChatRequest(t.Context(), internalChatBody("condense", `"temperature":0.5`))
		req.Header.Set(keyHashHeader, testKeyHash)
		req.Header.Set(requestHashHeader, testRequestHash)
		assertAPIError(t, serve(e.h, req), http.StatusUnprocessableEntity, apierror.TypeInvalidRequest,
			apierror.CodeValidationFailed, false, "temperature")
		e.assertNoAttempt(t)
	})
}

func TestInternalChatProviderFailures(t *testing.T) {
	const detail = "upstream-detail"
	fails := func(err error) func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, err
		}
	}
	cases := map[string]struct {
		fn         func(context.Context, provider.ChatRequest) (provider.ChatResult, error)
		status     int
		typ        string
		code       string // also the recorded error code
		retryable  bool
		retryAfter string
	}{
		"rate limited with Retry-After": {
			fn: fails(&provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, RetryAfter: 1500 * time.Millisecond,
				Provider: "ollama", Status: 429, Err: errors.New(detail),
			}),
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "2",
		},
		"rate limited without Retry-After": {
			fn:     fails(provider.FromStatus("ollama", http.StatusTooManyRequests, "", detail)),
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited, retryable: true,
		},
		"unavailable, not sent": {
			fn: fails(&provider.Error{
				Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true, Provider: "ollama",
				Err: errors.New(detail),
			}),
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable, retryable: true,
		},
		"unavailable, sent": {
			fn: fails(&provider.Error{
				Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "ollama", Err: errors.New(detail),
			}),
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
		},
		"provider 500 is unavailable": {
			fn:     fails(provider.FromStatus("ollama", http.StatusInternalServerError, "3", detail)),
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable, retryAfter: "3",
		},
		"final provider error": {
			fn:     fails(provider.FromStatus("ollama", http.StatusNotFound, "", detail)),
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
		},
		"unclassified error": {
			fn:     fails(errors.New(detail)),
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
		},
		"deadline runs out during the call": {
			fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
				<-ctx.Done()
				return provider.ChatResult{}, provider.FromContext(ctx, "ollama")
			},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout,
		},
		"unclassified error after the deadline": {
			fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
				<-ctx.Done()
				return provider.ChatResult{}, errors.New(detail)
			},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout,
		},
		"provider reply racing the deadline wins": {
			fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
				<-ctx.Done()
				return provider.ChatResult{}, provider.FromStatus("ollama", http.StatusTooManyRequests, "1", detail)
			},
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "1",
		},
	}
	for name, tc := range cases {
		for _, op := range []string{"condense", "generate"} {
			t.Run(name+", "+op, func(t *testing.T) {
				// The fake clock makes the deadline cases instant.
				synctest.Test(t, func(t *testing.T) {
					e := newChatEnv(localEntry(), &stubChat{fn: tc.fn})
					rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(op, "")))
					assertAPIError(t, rr, tc.status, tc.typ, tc.code, tc.retryable, "")
					if got := rr.Header().Get("Retry-After"); got != tc.retryAfter {
						t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
					}
					if strings.Contains(rr.Body.String(), detail) {
						t.Errorf("error body holds the provider's text: %s", rr.Body)
					}
					// One attempt: no retry and no fallback.
					if n := len(e.stub.calls()); n != 1 {
						t.Errorf("provider calls = %d, want 1", n)
					}
					e.assertAttempt(t, wantAttempt{
						operation: op, entry: localEntry(), locality: catalog.LocalityLocal,
						outcome: store.OutcomeError, errorCode: tc.code, sent: internalChatBodyMessages,
					})
				})
			})
		}
	}
}

func TestInternalChatClientGoneBeforeCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e := newChatEnv(localEntry(), &stubChat{})
	if rr := serve(e.h, newChatRequest(ctx, internalChatBody("generate", ""))); rr.Body.Len() != 0 {
		t.Errorf("body = %q, want nothing written for a client that left", rr.Body)
	}
	e.assertNoAttempt(t)
}

// A client that leaves during the call gets no reply, but the attempt is recorded.
func TestInternalChatClientGoneDuringCall(t *testing.T) {
	cases := map[string]struct {
		err       func(ctx context.Context) error
		outcome   string
		errorCode string
	}{
		"adapter reports the cancellation": {
			err:     func(ctx context.Context) error { return provider.FromContext(ctx, "ollama") },
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"adapter returns the bare context error": {
			err:     func(ctx context.Context) error { return ctx.Err() },
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"real failure racing the disconnect keeps its code": {
			err: func(context.Context) error {
				return provider.FromStatus("ollama", http.StatusBadRequest, "", "rejected")
			},
			outcome: store.OutcomeError, errorCode: "provider_error",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := newChatEnv(localEntry(), &stubChat{
				fn: func(callCtx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
					cancel()
					<-callCtx.Done()
					return provider.ChatResult{}, tc.err(callCtx)
				},
			})
			if rr := serve(e.h, newChatRequest(ctx, internalChatBody("condense", ""))); rr.Body.Len() != 0 {
				t.Errorf("body = %q, want nothing written for a client that left", rr.Body)
			}
			e.assertAttempt(t, wantAttempt{
				operation: "condense", entry: localEntry(), locality: catalog.LocalityLocal,
				outcome: tc.outcome, errorCode: tc.errorCode, sent: internalChatBodyMessages,
			})
		})
	}
}

// A client that leaves just as the provider answers does not lose the record: the call
// succeeded and is billed.
func TestInternalChatClientGoneAsCallSucceeds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e := newChatEnv(localEntry(), &stubChat{
		fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
			cancel()
			return provider.ChatResult{
				Content: "ok", Provider: catalog.ProviderOllama, Model: req.Model, FinishReason: provider.FinishStop,
			}, nil
		},
	})
	serve(e.h, newChatRequest(ctx, internalChatBody("generate", "")))
	e.assertAttempt(t, wantAttempt{
		operation: "generate", entry: localEntry(), locality: catalog.LocalityLocal,
		outcome: store.OutcomeSuccess, sent: internalChatBodyMessages,
	})
}

// Messages with personal data, and the same messages as a cloud model must get them.
var (
	chatPIIMessages = []provider.Message{
		{Role: provider.RoleSystem, Content: "Escalate to Jane.Roe@Example.com if needed."},
		{Role: provider.RoleUser, Content: "I am jane.roe@example.com, phone +7 912 345-67-89, thanks"},
	}
	chatRedactedMessages = []provider.Message{
		{Role: provider.RoleSystem, Content: "Escalate to [EMAIL_1] if needed."},
		{Role: provider.RoleUser, Content: "I am [EMAIL_1], phone [PHONE_1], thanks"},
	}
)

// A cloud model gets redacted messages and the usage row the counts; a local one gets the
// text unchanged and NULL counts. The audit policy is redact for both.
func TestInternalChatPII(t *testing.T) {
	clean := []provider.Message{{Role: provider.RoleUser, Content: "Order ORD-2026-000123 of 2026-12-05"}}
	counts := pii.Counts{pii.TypeEmail: 2, pii.TypePhone: 1}
	failure := provider.FromStatus("ollama", http.StatusBadRequest, "", "rejected")
	cases := map[string]struct {
		entry      catalog.Entry
		locality   string
		msgs, sent []provider.Message
		redactions pii.Counts
		err        error
	}{
		"cloud": {
			entry: cloudEntry(), locality: catalog.LocalityCloud,
			msgs: chatPIIMessages, sent: chatRedactedMessages, redactions: counts,
		},
		"cloud, provider failure": {
			entry: cloudEntry(), locality: catalog.LocalityCloud,
			msgs: chatPIIMessages, sent: chatRedactedMessages, redactions: counts, err: failure,
		},
		"cloud, nothing found": {
			entry: cloudEntry(), locality: catalog.LocalityCloud, msgs: clean, sent: clean, redactions: pii.Counts{},
		},
		"local": {
			entry: localEntry(), locality: catalog.LocalityLocal, msgs: chatPIIMessages, sent: chatPIIMessages,
		},
	}
	for name, tc := range cases {
		for _, op := range []string{"condense", "generate"} {
			t.Run(name+", "+op, func(t *testing.T) {
				stub := &stubChat{}
				want := wantAttempt{
					operation: op, entry: tc.entry, locality: tc.locality, outcome: store.OutcomeSuccess,
					sent: tc.sent, redactions: tc.redactions, usage: stubUsage, usageSource: provider.UsageFromProvider,
				}
				status := http.StatusOK
				if tc.err != nil {
					stub.fn = func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
						return provider.ChatResult{}, tc.err
					}
					want.outcome, want.errorCode, status = store.OutcomeError, "provider_error", http.StatusBadGateway
					// A failed attempt stores no counts.
					want.usage, want.usageSource = provider.Usage{}, ""
				}
				e := newChatEnv(tc.entry, stub)
				body := `{"operation":"` + op + `","max_output_tokens":64,"messages":` + messagesJSON(t, tc.msgs) + `}`
				if rr := serve(e.h, newChatRequest(t.Context(), body)); rr.Code != status {
					t.Fatalf("status = %d, want %d; body %s", rr.Code, status, rr.Body)
				}
				calls := e.stub.calls()
				if len(calls) != 1 || !slices.Equal(calls[0].Messages, tc.sent) {
					t.Errorf("provider requests = %+v,\nwant one with %+v", calls, tc.sent)
				}
				e.assertAttempt(t, want)
			})
		}
	}
}

// client_metadata is opaque: it never goes to the model, so it comes back unredacted.
func TestInternalChatClientMetadataNotRedacted(t *testing.T) {
	e := newChatEnv(cloudEntry(), &stubChat{})
	const metadata = `{"owner":"jane.roe@example.com"}`
	rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", `"client_metadata":`+metadata)))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"client_metadata":`+metadata) {
		t.Errorf("status %d, body %s; want 200 with client_metadata %s", rr.Code, rr.Body, metadata)
	}
	if calls := fmt.Sprintf("%+v", e.stub.calls()); strings.Contains(calls, "jane.roe") {
		t.Errorf("client_metadata reached the provider: %s", calls)
	}
}

// oneKey accepts every API key for one application in redact mode.
type oneKey struct{}

func (oneKey) LookupKey(context.Context, []byte) (store.Principal, error) {
	return store.Principal{
		KeyID: uuid.Must(uuid.NewV7()), ApplicationID: uuid.Must(uuid.NewV7()), WorkspaceID: uuid.Must(uuid.NewV7()),
		PIIMode: pii.ModeRedact,
	}, nil
}

// publicRecorder is a fakeRecorder that also fits the public route.
type publicRecorder struct{ fakeRecorder }

func (*publicRecorder) InsertAuditEvent(context.Context, store.AuditEvent) error { return nil }

// The same messages to the same model have the same audit hash on both routes.
func TestInternalChatHashMatchesPublicRoute(t *testing.T) {
	cat, err := catalog.Load(catalog.ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{catalog.ProviderMock: mock.New(0)})
	if err != nil {
		t.Fatal(err)
	}
	msgs := append(slices.Clone(chatPIIMessages), provider.Message{Role: provider.RoleUser, Content: "<b> & é 日本\n\"quoted\""})
	logger := slog.New(slog.DiscardHandler)
	for _, alias := range []string{"default-chat", "mock-cloud"} {
		t.Run(alias, func(t *testing.T) {
			publicRec := &publicRecorder{}
			public := requestid.Middleware(auth.Middleware(oneKey{}, logger)(
				chatapi.New(reg, publicRec, metrics.New(), 10*time.Second, logger)))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"`+alias+`","messages":`+messagesJSON(t, msgs)+`}`))
			req.Header.Set("Authorization", "Bearer lgw_test")
			if rr := serve(public, req); rr.Code != http.StatusOK {
				t.Fatalf("public status = %d, want 200; body %s", rr.Code, rr.Body)
			}

			route, err := reg.Resolve(alias)
			if err != nil {
				t.Fatal(err)
			}
			internalRec := &fakeRecorder{}
			h := chatChain(internalapi.NewChat(internalapi.ChatConfig{
				Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
			}, internalRec, &fakeObserver{}, logger))
			body := `{"operation":"generate","max_output_tokens":64,"messages":` + messagesJSON(t, msgs) + `}`
			if rr := serve(h, newChatRequest(t.Context(), body)); rr.Code != http.StatusOK {
				t.Fatalf("internal status = %d, want 200; body %s", rr.Code, rr.Body)
			}

			p, i := publicRec.all(), internalRec.all()
			if len(p) != 1 || len(i) != 1 {
				t.Fatalf("records = %d public, %d internal; want 1 and 1", len(p), len(i))
			}
			if len(p[0].audit.PromptSHA256) != 32 || !bytes.Equal(p[0].audit.PromptSHA256, i[0].audit.PromptSHA256) {
				t.Errorf("hash: public %x, internal %x; want equal", p[0].audit.PromptSHA256, i[0].audit.PromptSHA256)
			}
		})
	}
}

// replyRecorder notes the state of the reply when the attempt is recorded.
type replyRecorder struct {
	rr      *httptest.ResponseRecorder
	calls   int
	status  int
	bodyLen int
	flushed bool
}

func (r *replyRecorder) RecordAttempt(context.Context, store.UsageEvent, store.AuditEvent) error {
	r.calls++
	r.status, r.bodyLen, r.flushed = r.rr.Code, r.rr.Body.Len(), r.rr.Flushed
	return nil
}

func TestInternalChatReplyFlushedBeforeRecord(t *testing.T) {
	for model, status := range map[string]int{
		mock.ModelEcho: http.StatusOK, mock.ModelError: http.StatusServiceUnavailable,
	} {
		t.Run(model, func(t *testing.T) {
			rr := httptest.NewRecorder()
			rec := &replyRecorder{rr: rr}
			route := provider.Route{
				Entry:   catalog.Entry{Alias: "m", Provider: catalog.ProviderMock, ProviderModel: model},
				Adapter: mock.New(0),
			}
			h := chatChain(internalapi.NewChat(internalapi.ChatConfig{
				Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
			}, rec, &fakeObserver{}, slog.New(slog.DiscardHandler)))
			h.ServeHTTP(rr, newChatRequest(t.Context(), internalChatBody("generate", "")))

			if rec.calls != 1 {
				t.Fatalf("RecordAttempt calls = %d, want 1", rec.calls)
			}
			if rec.status != status || rec.bodyLen == 0 || rec.bodyLen != rr.Body.Len() || !rec.flushed {
				t.Errorf("reply at the record = status %d, %d of %d bytes, flushed %v; want the complete, flushed %d",
					rec.status, rec.bodyLen, rr.Body.Len(), rec.flushed, status)
			}
		})
	}
}

func TestInternalChatRecordFailure(t *testing.T) {
	cases := map[string]func(context.Context, provider.ChatRequest) (provider.ChatResult, error){
		"success": nil,
		"provider error": func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, provider.FromStatus("ollama", http.StatusBadRequest, "", "rejected")
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			// The fake clock keeps latency_ms equal in both replies.
			synctest.Test(t, func(t *testing.T) {
				post := func(recordErr error) (*httptest.ResponseRecorder, string) {
					e := newChatEnv(localEntry(), &stubChat{fn: fn})
					e.rec.err = recordErr
					rr := serve(e.h, newChatRequest(t.Context(), internalChatBody("generate", "")))
					if n := len(e.rec.all()); n != 1 {
						t.Errorf("RecordAttempt calls = %d, want 1", n)
					}
					return rr, e.logs.String()
				}
				want, _ := post(nil)
				got, logs := post(errors.New("postgres write failed"))
				if got.Code != want.Code || got.Body.String() != want.Body.String() {
					t.Errorf("reply with a failed record = %d %s,\nwant the same as without: %d %s",
						got.Code, got.Body, want.Code, want.Body)
				}
				if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "postgres write failed") {
					t.Errorf("no ERROR log line for the failed record:\n%s", logs)
				}
			})
		})
	}
}

// The attempt log line names the operation and the alias, and holds the counts by type
// only when the messages were checked.
func TestInternalChatAttemptLog(t *testing.T) {
	cases := map[string]struct {
		entry  catalog.Entry
		counts any // nil when the field must be absent
	}{
		"cloud": {cloudEntry(), map[string]any{"email": float64(2), "phone": float64(1)}},
		"local": {localEntry(), nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newChatEnv(tc.entry, &stubChat{})
			body := `{"operation":"condense","max_output_tokens":64,"messages":` + messagesJSON(t, chatPIIMessages) + `}`
			if rr := serve(e.h, newChatRequest(t.Context(), body)); rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
			var found []map[string]any
			for line := range strings.Lines(e.logs.String()) {
				var r map[string]any
				if err := json.Unmarshal([]byte(line), &r); err != nil {
					t.Fatalf("log line %q: %v", line, err)
				}
				if r["msg"] == "internal chat attempt" {
					found = append(found, r)
				}
			}
			if len(found) != 1 {
				t.Fatalf("attempt log lines = %d, want 1:\n%s", len(found), e.logs)
			}
			if r := found[0]; r["operation"] != "condense" || r["model_alias"] != tc.entry.Alias || r["request_id"] != testRequestID {
				t.Errorf("attempt log line = %v, want the operation, the alias and the request ID", r)
			}
			if got := found[0]["pii_redactions"]; !reflect.DeepEqual(got, tc.counts) {
				t.Errorf("pii_redactions = %v, want %v", got, tc.counts)
			}
			// Counts only: neither the personal data nor the text around it.
			for _, s := range []string{"jane.roe", "912 345", "escalate to", "[email_1]"} {
				if strings.Contains(strings.ToLower(e.logs.String()), s) {
					t.Errorf("logs contain %q:\n%s", s, e.logs)
				}
			}
		})
	}
}

// No message text, client_metadata or hash header value reaches a log line, on any path,
// or an error body.
func TestInternalChatNoContentLeaks(t *testing.T) {
	const (
		msgMarker  = "MSGMARKER-7f3a"
		metaMarker = "METAMARKER-91bc"
	)
	upperHash := strings.ToUpper(testKeyHash)
	markers := []string{msgMarker, metaMarker, testKeyHash, testRequestHash, upperHash}
	body := func(extra string) string {
		return `{"operation":"generate","max_output_tokens":64,"messages":[{"role":"user","content":"` + msgMarker +
			`"}],"client_metadata":{"m":"` + metaMarker + `"}` + extra + `}`
	}
	fails := func(err error) func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, err
		}
	}
	// A provider's error reply can quote the prompt.
	quoting := "invalid prompt: " + msgMarker
	waits := func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
		<-ctx.Done()
		return provider.ChatResult{}, provider.FromContext(ctx, "ollama")
	}
	cases := map[string]struct {
		fn        func(context.Context, provider.ChatRequest) (provider.ChatResult, error)
		body      string // body("") when empty
		keyHash   string // testKeyHash when empty
		recordErr error
		// leaveAfter cancels the request after this time; negative means before it starts.
		leaveAfter time.Duration
		status     int // 0 when nothing is written
	}{
		"success":                 {status: http.StatusOK},
		"success, record fails":   {recordErr: errors.New("db down"), status: http.StatusOK},
		"provider 400":            {fn: fails(provider.FromStatus("ollama", 400, "", quoting)), status: http.StatusBadGateway},
		"provider 429":            {fn: fails(provider.FromStatus("ollama", 429, "1", quoting)), status: http.StatusTooManyRequests},
		"provider 500":            {fn: fails(provider.FromStatus("ollama", 500, "", quoting)), status: http.StatusServiceUnavailable},
		"wrapped provider 400":    {fn: fails(fmt.Errorf("call: %w", provider.FromStatus("ollama", 400, "", quoting))), status: http.StatusBadGateway},
		"unclassified error":      {fn: fails(errors.New("boom")), status: http.StatusBadGateway},
		"timeout":                 {fn: waits, status: http.StatusGatewayTimeout},
		"client gone during call": {fn: waits, leaveAfter: time.Second},
		"client gone before call": {leaveAfter: -1},
		"malformed hash":          {keyHash: upperHash, status: http.StatusBadRequest},
		"hash headers on condense": {
			body:   `{"operation":"condense","max_output_tokens":64,"messages":[{"role":"user","content":"` + msgMarker + `"}]}`,
			status: http.StatusBadRequest,
		},
		"invalid JSON": {body: `{"messages":` + msgMarker, status: http.StatusBadRequest},
		"content as a list": {
			body:   `{"operation":"generate","max_output_tokens":64,"messages":[{"role":"user","content":["` + msgMarker + `"]}]}`,
			status: http.StatusUnprocessableEntity,
		},
		"message is a string": {
			body:   `{"operation":"generate","max_output_tokens":64,"messages":["` + msgMarker + `"]}`,
			status: http.StatusUnprocessableEntity,
		},
		"invalid temperature": {body: body(`,"temperature":3`), status: http.StatusUnprocessableEntity},
		"client_metadata not an object": {
			body:   internalChatBody("generate", `"client_metadata":["`+metaMarker+`"]`),
			status: http.StatusUnprocessableEntity,
		},
		"client_metadata too large": {
			body:   internalChatBody("generate", `"client_metadata":{"`+metaMarker+`":"`+strings.Repeat("a", 16384)+`"}`),
			status: http.StatusUnprocessableEntity,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newChatEnv(localEntry(), &stubChat{fn: tc.fn})
				e.rec.err = tc.recordErr
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				switch {
				case tc.leaveAfter < 0:
					cancel()
				case tc.leaveAfter > 0:
					defer time.AfterFunc(tc.leaveAfter, cancel).Stop()
				}
				reqBody, keyHash := tc.body, tc.keyHash
				if reqBody == "" {
					reqBody = body("")
				}
				if keyHash == "" {
					keyHash = testKeyHash
				}
				req := newChatRequest(ctx, reqBody)
				req.Header.Set(keyHashHeader, keyHash)
				req.Header.Set(requestHashHeader, testRequestHash)
				rr := serve(e.h, req)

				if tc.status == 0 && rr.Body.Len() != 0 {
					t.Errorf("body = %q, want nothing written", rr.Body)
				}
				if tc.status != 0 && rr.Code != tc.status {
					t.Fatalf("status = %d, want %d; body %s", rr.Code, tc.status, rr.Body)
				}
				for _, m := range markers {
					if strings.Contains(e.logs.String(), m) {
						t.Errorf("logs contain %q:\n%s", m, e.logs)
					}
					if tc.status != http.StatusOK && strings.Contains(rr.Body.String(), m) {
						t.Errorf("error body contains %q: %s", m, rr.Body)
					}
				}
			})
		})
	}
}
