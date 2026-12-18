package chatapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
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
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const reqID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"

// Aliases of the test catalog: the embedded mock catalog plus two entries served by
// fakeAdapter (registered as the ollama provider).
const (
	aliasEcho  = "default-chat"
	aliasError = "mock-error"
	// aliasFake has a provider model that differs from the alias and a reasoning effort.
	aliasFake     = "fake-chat"
	fakeModel     = "fake-model:7b"
	fakeReasoning = "low"
	// aliasBare declares no capabilities.
	aliasBare     = "fake-bare"
	fakeBareModel = "fake-bare-model"
	// aliasFakeCloud is a cloud model served by fakeAdapter, so pii_mode applies to it.
	aliasFakeCloud = "fake-cloud"
	fakeCloudModel = "fake-cloud-model"
)

// keys accepts every Bearer key and returns one principal.
// keys accepts every Bearer key and returns one principal, after delay.
type keys struct {
	p     store.Principal
	delay time.Duration
}

func (k keys) LookupKey(context.Context, []byte) (store.Principal, error) {
	if k.delay > 0 {
		<-time.After(k.delay)
	}
	return k.p, nil
}

// reply is what the response recorder held when a usage insert ran.
type reply struct {
	status  int
	bodyLen int
	flushed bool
}

// usageRecorder is the AttemptRecorder fake. It records every RecordAttempt (the usage
// row and the audit event of one attempt) and every InsertAuditEvent (a blocked
// request), the error of the context at call time, and the state of the current
// response at that moment.
type usageRecorder struct {
	mu      sync.Mutex
	events  []store.UsageEvent // the usage row of each RecordAttempt
	audits  []store.AuditEvent // the audit event of each RecordAttempt, in step with events
	blocked []store.AuditEvent // the event of each InsertAuditEvent
	ctxErrs []error            // of every call, RecordAttempt and InsertAuditEvent alike
	replies []reply            // the response at each RecordAttempt
	// blockedReplies is the response at each InsertAuditEvent.
	blockedReplies []reply
	rec            *httptest.ResponseRecorder // the response of the request being served
	err            error                      // returned for every RecordAttempt when set
	// auditErr is returned for every InsertAuditEvent when set.
	auditErr error
	// delay is how long each RecordAttempt takes (a slow usage insert); the test must run
	// in a synctest bubble.
	delay time.Duration
	order *orderLog // gets "insert" for every RecordAttempt and "audit" for every InsertAuditEvent
	// t fails the test on an audit event that the CHECKs of migrations 000004 and 000005
	// reject.
	t *testing.T
}

var _ chatapi.AttemptRecorder = (*usageRecorder)(nil)

// orderLog records the order of calls across the fakes of one request.
type orderLog struct {
	mu    sync.Mutex
	calls []string
}

func (o *orderLog) add(call string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, call)
}

func (o *orderLog) list() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.calls...)
}

// auditCheckViolations returns the CHECKs of gateway.audit_events (migrations 000004 and
// 000005) that a breaks. The store writes Attempt 0 and a nil hash as NULL. withUsageRow
// is true for RecordAttempt, which links the audit row to its usage row, and false for
// InsertAuditEvent, which writes usage_event_id NULL.
func auditCheckViolations(a store.AuditEvent, withUsageRow bool) []string {
	var violations []string
	// 000005: only a blocked request has no usage row.
	if (a.Outcome == store.OutcomeBlocked) == withUsageRow {
		violations = append(violations, fmt.Sprintf("outcome %q with usage row %t", a.Outcome, withUsageRow))
	}
	if _, err := pii.ParseMode(string(a.PIIMode)); err != nil {
		violations = append(violations, fmt.Sprintf("pii_mode %q", a.PIIMode))
	}
	if !slices.Contains(catalog.Localities, a.Locality) {
		violations = append(violations, fmt.Sprintf("locality %q", a.Locality))
	}
	outcomes := []string{store.OutcomeSuccess, store.OutcomeError, store.OutcomeCancelled, store.OutcomeBlocked}
	if !slices.Contains(outcomes, a.Outcome) {
		violations = append(violations, fmt.Sprintf("outcome %q", a.Outcome))
	}
	if (a.Outcome == store.OutcomeSuccess) != (a.ErrorCode == "") {
		violations = append(violations, fmt.Sprintf("outcome %q with error_code %q", a.Outcome, a.ErrorCode))
	}
	if a.Outcome == store.OutcomeBlocked {
		if a.Attempt != 0 || a.PromptSHA256 != nil {
			violations = append(violations, fmt.Sprintf("blocked with attempt %d and hash %x", a.Attempt, a.PromptSHA256))
		}
	} else if a.Attempt < 1 || len(a.PromptSHA256) != sha256.Size {
		violations = append(violations, fmt.Sprintf("outcome %q with attempt %d and a %d-byte hash",
			a.Outcome, a.Attempt, len(a.PromptSHA256)))
	}
	return violations
}

// checkAudit fails the test when the database would reject a, written with or without a
// usage row.
func (u *usageRecorder) checkAudit(a store.AuditEvent, withUsageRow bool) {
	for _, v := range auditCheckViolations(a, withUsageRow) {
		u.t.Errorf("audit event %+v breaks a CHECK of gateway.audit_events: %s", a, v)
	}
}

func (u *usageRecorder) RecordAttempt(ctx context.Context, e store.UsageEvent, a store.AuditEvent) error {
	u.checkAudit(a, true)
	u.order.add("insert")
	if u.delay > 0 {
		<-time.After(u.delay)
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	u.events = append(u.events, e)
	u.audits = append(u.audits, a)
	u.ctxErrs = append(u.ctxErrs, ctx.Err())
	if u.rec != nil {
		u.replies = append(u.replies, reply{status: u.rec.Code, bodyLen: u.rec.Body.Len(), flushed: u.rec.Flushed})
	}
	return u.err
}

func (u *usageRecorder) InsertAuditEvent(ctx context.Context, a store.AuditEvent) error {
	u.checkAudit(a, false)
	u.order.add("audit")
	u.mu.Lock()
	defer u.mu.Unlock()
	u.blocked = append(u.blocked, a)
	u.ctxErrs = append(u.ctxErrs, ctx.Err())
	if u.rec != nil {
		u.blockedReplies = append(u.blockedReplies, reply{status: u.rec.Code, bodyLen: u.rec.Body.Len(), flushed: u.rec.Flushed})
	}
	return u.auditErr
}

// recordedAudits returns the audit events of RecordAttempt and of InsertAuditEvent.
func (u *usageRecorder) recordedAudits() (attempts, blocked []store.AuditEvent) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]store.AuditEvent(nil), u.audits...), append([]store.AuditEvent(nil), u.blocked...)
}

func (u *usageRecorder) serving(rec *httptest.ResponseRecorder) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rec = rec
}

func (u *usageRecorder) repliesAtInsert() []reply {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]reply(nil), u.replies...)
}

func (u *usageRecorder) repliesAtBlockedInsert() []reply {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]reply(nil), u.blockedReplies...)
}

func (u *usageRecorder) recorded() ([]store.UsageEvent, []error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]store.UsageEvent(nil), u.events...), append([]error(nil), u.ctxErrs...)
}

// fakeAdapter records every request and the deadline of its context, then runs fn, or
// for a stream follows script.
type fakeAdapter struct {
	mu          sync.Mutex
	fn          func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error)
	script      *streamScript
	reqs        []provider.ChatRequest
	deadlines   []time.Time
	hasDeadline []bool
	streams     []*fakeStream
}

func (f *fakeAdapter) Generate(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	d, ok := ctx.Deadline()
	f.deadlines = append(f.deadlines, d)
	f.hasDeadline = append(f.hasDeadline, ok)
	fn := f.fn
	f.mu.Unlock()
	if fn == nil {
		return provider.ChatResult{
			Content: "fake answer", Provider: catalog.ProviderOllama, Model: req.Model,
			Usage: provider.Usage{InputTokens: 3, OutputTokens: 2}, FinishReason: provider.FinishStop,
		}, nil
	}
	return fn(ctx, req)
}

func (f *fakeAdapter) Stream(ctx context.Context, req provider.ChatRequest) (provider.ChatStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reqs = append(f.reqs, req)
	d, ok := ctx.Deadline()
	f.deadlines = append(f.deadlines, d)
	f.hasDeadline = append(f.hasDeadline, ok)
	if f.script == nil {
		return nil, errors.New("fakeAdapter: no stream script")
	}
	if f.script.open != nil {
		if err := f.script.open(ctx); err != nil {
			return nil, err
		}
	}
	s := &fakeStream{ctx: ctx, script: f.script}
	f.streams = append(f.streams, s)
	return s, nil
}

// stream returns the only stream the adapter opened.
func (f *fakeAdapter) stream(t *testing.T) *fakeStream {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.streams) != 1 {
		t.Fatalf("streams opened = %d, want 1", len(f.streams))
	}
	return f.streams[0]
}

// streamScript drives fakeAdapter.Stream: open fails the call when it returns an error,
// recv answers the i-th Recv (from 0), and res is the Result after io.EOF. Every Close
// adds "close" to order.
type streamScript struct {
	open  func(ctx context.Context) error
	recv  func(ctx context.Context, i int) (string, error)
	res   provider.ChatResult
	order *orderLog
}

// fakeStream follows a streamScript and counts Recv and Close calls.
type fakeStream struct {
	ctx    context.Context //nolint:containedctx // the stream lives within one request
	script *streamScript
	mu     sync.Mutex
	recvs  int
	closes int
}

func (s *fakeStream) Recv() (string, error) {
	s.mu.Lock()
	i := s.recvs
	s.recvs++
	s.mu.Unlock()
	return s.script.recv(s.ctx, i)
}

func (s *fakeStream) Result() provider.ChatResult { return s.script.res }

func (s *fakeStream) Close() error {
	s.script.order.add("close")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	return nil
}

func (s *fakeStream) counts() (recvs, closes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recvs, s.closes
}

func (f *fakeAdapter) calls() []provider.ChatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]provider.ChatRequest(nil), f.reqs...)
}

func (f *fakeAdapter) deadline(t *testing.T) time.Time {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deadlines) != 1 || !f.hasDeadline[0] {
		t.Fatalf("adapter calls = %d, deadline set = %v; want one call with a deadline", len(f.deadlines), f.hasDeadline)
	}
	return f.deadlines[0]
}

type setup struct {
	fn          func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error)
	stream      *streamScript // what fakeAdapter.Stream does; nil makes it fail
	chunkDelay  time.Duration // the mock adapter's delay before each chunk
	logs        io.Writer     // receives the handler's JSON log; nil discards it
	order       *orderLog     // gets "insert" for every usage insert
	maxDeadline time.Duration // 0 means 10s
	usageErr    error         // returned by RecordAttempt
	auditErr    error         // returned by InsertAuditEvent
	lookupDelay time.Duration // how long the API key lookup takes
	piiMode     pii.Mode      // the principal's pii_mode; empty means redact unless rawPIIMode
	// rawPIIMode gives the principal piiMode as it is, also when empty, so a test can
	// send a mode that LookupKey would never return.
	rawPIIMode bool
	// arrival wraps the chain in chatapi.Arrival, as publicHandler does. Without it the
	// handler falls back to its own entry time.
	arrival bool
	retry   *retry.Runner // nil means the default, a single attempt
	// recordDelay is how long each usage insert takes; only for tests inside synctest.
	recordDelay time.Duration
}

type env struct {
	h         http.Handler
	usage     *usageRecorder
	obs       *attemptObserver
	fake      *fakeAdapter
	principal store.Principal
}

func newEnv(t *testing.T, s setup) *env {
	t.Helper()
	cat, err := catalog.Load(catalog.ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	cat.Models = append(cat.Models,
		catalog.Entry{
			Alias: aliasFake, Provider: catalog.ProviderOllama, ProviderModel: fakeModel,
			Capabilities: []string{"temperature", "stop", "name", "seed"}, ReasoningEffort: fakeReasoning,
		},
		catalog.Entry{Alias: aliasBare, Provider: catalog.ProviderOllama, ProviderModel: fakeBareModel},
		catalog.Entry{
			Alias: aliasFakeCloud, Provider: catalog.ProviderOllama, ProviderModel: fakeCloudModel,
			Capabilities: []string{"name"}, Locality: catalog.LocalityCloud,
		},
	)
	fake := &fakeAdapter{fn: s.fn, script: s.stream}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{
		catalog.ProviderMock:   mock.New(s.chunkDelay),
		catalog.ProviderOllama: fake,
	})
	if err != nil {
		t.Fatal(err)
	}
	maxDeadline := s.maxDeadline
	if maxDeadline == 0 {
		maxDeadline = 10 * time.Second
	}
	usage := &usageRecorder{
		err: s.usageErr, auditErr: s.auditErr, delay: s.recordDelay, order: s.order, t: t,
	}
	mode := s.piiMode
	if mode == "" && !s.rawPIIMode {
		// LookupKey only returns a valid mode, and redact is the column default.
		mode = pii.ModeRedact
	}
	p := store.Principal{
		KeyID: uuid.Must(uuid.NewV7()), ApplicationID: uuid.Must(uuid.NewV7()), WorkspaceID: uuid.Must(uuid.NewV7()),
		PIIMode: mode,
	}
	logger := slog.New(slog.DiscardHandler)
	if s.logs != nil {
		logger = slog.New(slog.NewJSONHandler(s.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	obs := &attemptObserver{}
	h := requestid.Middleware(auth.Middleware(keys{p: p, delay: s.lookupDelay}, logger)(
		chatapi.New(routing.New(cat, reg, config.DefaultRoutingThresholdChars), usage, obs, maxDeadline, logger).
			WithRetry(s.retry)))
	if s.arrival {
		h = chatapi.Arrival(h)
	}
	return &env{h: h, usage: usage, obs: obs, fake: fake, principal: p}
}

func (e *env) post(t *testing.T, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return e.postCtx(t.Context(), t, body, header)
}

func (e *env) postCtx(ctx context.Context, t *testing.T, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	e.usage.serving(rec)
	e.h.ServeHTTP(rec, chatRequest(ctx, body, header))
	return rec
}

// chatRequest is an authenticated chat request with a fixed request ID.
func chatRequest(ctx context.Context, body string, header map[string]string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer lgw_test")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(requestid.Header, reqID)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	return req
}

// events returns the recorded usage events; the context of every insert must be live.
// Each usage row must come with an audit event that describes the same attempt.
func (e *env) events(t *testing.T) []store.UsageEvent {
	t.Helper()
	events, ctxErrs := e.usage.recorded()
	for i, err := range ctxErrs {
		if err != nil {
			t.Errorf("usage insert %d ran with a done context: %v", i, err)
		}
	}
	audits, _ := e.usage.recordedAudits()
	if len(audits) != len(events) {
		t.Fatalf("RecordAttempt got %d usage events and %d audit events", len(events), len(audits))
	}
	for i := range events {
		wantAuditOfUsage(t, audits[i], events[i])
	}
	return events
}

// wantAuditOfUsage checks that the audit event of an attempt agrees with its usage row on
// every field the two share.
func wantAuditOfUsage(t *testing.T, a store.AuditEvent, u store.UsageEvent) {
	t.Helper()
	if a.WorkspaceID != u.WorkspaceID || a.ApplicationID != u.ApplicationID || a.RequestID != u.RequestID ||
		a.Operation != u.Operation || a.Provider != u.Provider || a.Model != u.Model || a.Attempt != u.Attempt ||
		a.Outcome != u.Outcome || a.ErrorCode != u.ErrorCode {
		t.Errorf("audit event %+v does not match its usage event %+v", a, u)
	}
	if len(a.PromptSHA256) != 32 {
		t.Errorf("audit PromptSHA256 = %x, want 32 bytes", a.PromptSHA256)
	}
}

// oneEvent checks that exactly one usage event was recorded and returns it.
func (e *env) oneEvent(t *testing.T) store.UsageEvent {
	t.Helper()
	events := e.events(t)
	if len(events) != 1 {
		t.Fatalf("usage events = %+v, want exactly one", events)
	}
	return events[0]
}

// oneRecord checks that exactly one RecordAttempt and no InsertAuditEvent ran, and returns
// the usage row and the audit event of that attempt.
func (e *env) oneRecord(t *testing.T) (store.UsageEvent, store.AuditEvent) {
	t.Helper()
	u := e.oneEvent(t)
	audits, blocked := e.usage.recordedAudits()
	if len(blocked) != 0 {
		t.Errorf("InsertAuditEvent calls = %+v, want none", blocked)
	}
	return u, audits[0]
}

// oneBlocked checks that exactly one InsertAuditEvent and no RecordAttempt ran, and
// returns its event.
func (e *env) oneBlocked(t *testing.T) store.AuditEvent {
	t.Helper()
	if events := e.events(t); len(events) != 0 {
		t.Errorf("usage events = %+v, want none", events)
	}
	_, blocked := e.usage.recordedAudits()
	if len(blocked) != 1 {
		t.Fatalf("InsertAuditEvent calls = %+v, want exactly one", blocked)
	}
	return blocked[0]
}

// noEvents checks that the request left no usage row and no audit event.
func (e *env) noEvents(t *testing.T) {
	t.Helper()
	if events := e.events(t); len(events) != 0 {
		t.Errorf("usage events = %+v, want none", events)
	}
	if _, blocked := e.usage.recordedAudits(); len(blocked) != 0 {
		t.Errorf("InsertAuditEvent calls = %+v, want none", blocked)
	}
}

func chatBody(alias, extra string) string {
	b := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello there"}]`, alias)
	if extra != "" {
		b += "," + extra
	}
	return b + "}"
}

type errorBody struct {
	Error struct {
		Message   string  `json:"message"`
		Type      string  `json:"type"`
		Code      string  `json:"code"`
		Param     *string `json:"param"`
		Retryable bool    `json:"retryable"`
	} `json:"error"`
	RequestID string `json:"request_id"`
}

// sent returns the headers as they were when the reply started; rec.Header() would
// also show headers set after WriteHeader, which never reach the client.
func sent(rec *httptest.ResponseRecorder) http.Header {
	res := rec.Result()
	defer res.Body.Close()
	return res.Header
}

// wantError checks an error response. param "" means a null param.
func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, typ, code, param string, retryable bool) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body)
	}
	h := sent(rec)
	if ct := h.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var b errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body, err)
	}
	if b.Error.Type != typ || b.Error.Code != code || b.Error.Retryable != retryable {
		t.Errorf("error = %+v, want type %q, code %q, retryable %v", b.Error, typ, code, retryable)
	}
	switch {
	case param == "" && b.Error.Param != nil:
		t.Errorf("param = %q, want null", *b.Error.Param)
	case param != "" && (b.Error.Param == nil || *b.Error.Param != param):
		t.Errorf("param = %v, want %q", b.Error.Param, param)
	}
	if b.Error.Message == "" {
		t.Error("empty error message")
	}
	// Every error reply is sent with its length, so a flush keeps it unchunked.
	if cl := h.Get("Content-Length"); cl != strconv.Itoa(rec.Body.Len()) {
		t.Errorf("Content-Length = %q, want the body length %d", cl, rec.Body.Len())
	}
	if b.RequestID != reqID {
		t.Errorf("request_id = %q, want %q", b.RequestID, reqID)
	}
	if got, want := h.Get(apierror.ShouldRetryHeader), fmt.Sprint(retryable); got != want {
		t.Errorf("%s = %q, want %q", apierror.ShouldRetryHeader, got, want)
	}
}

type completion struct {
	ID      string                       `json:"id"`
	Object  string                       `json:"object"`
	Created int64                        `json:"created"`
	Model   string                       `json:"model"`
	Choices []map[string]json.RawMessage `json:"choices"`
	Usage   struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
}

type choiceMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// wantCompletion checks a 200 response with one choice and returns it with the
// answer text.
func wantCompletion(t *testing.T, rec *httptest.ResponseRecorder) (completion, string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
	}
	if ct := sent(rec).Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	var c completion
	if err := json.Unmarshal(rec.Body.Bytes(), &c); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body, err)
	}
	if len(c.Choices) != 1 {
		t.Fatalf("choices = %d, want 1; body %s", len(c.Choices), rec.Body)
	}
	var msg choiceMessage
	if err := json.Unmarshal(c.Choices[0]["message"], &msg); err != nil {
		t.Fatalf("choices[0].message: %v", err)
	}
	if msg.Role != provider.RoleAssistant {
		t.Errorf("message.role = %q, want assistant", msg.Role)
	}
	return c, msg.Content
}

func TestChatCompletion(t *testing.T) {
	e := newEnv(t, setup{})
	body := `{"model":"default-chat","messages":[
		{"role":"system","content":"be brief"},
		{"role":"user","content":"what is two plus two"}]}`
	before := time.Now().Unix()
	rec := e.post(t, body, nil)
	c, content := wantCompletion(t, rec)

	if rid := rec.Header().Get(requestid.Header); rid != reqID {
		t.Errorf("X-Request-ID = %q, want %q", rid, reqID)
	}
	if !strings.HasPrefix(c.ID, "chatcmpl-") || len(c.ID) <= len("chatcmpl-") {
		t.Errorf("id = %q, want chatcmpl-<id>", c.ID)
	}
	if c.Object != "chat.completion" {
		t.Errorf("object = %q", c.Object)
	}
	if c.Created < before || c.Created > time.Now().Unix() {
		t.Errorf("created = %d, want the current time", c.Created)
	}
	if c.Model != aliasEcho {
		t.Errorf("model = %q, want the alias %q", c.Model, aliasEcho)
	}
	ch := c.Choices[0]
	if string(ch["index"]) != "0" {
		t.Errorf("index = %s, want 0", ch["index"])
	}
	if want := "Mock answer: what is two plus two"; content != want {
		t.Errorf("content = %q, want %q", content, want)
	}
	if string(ch["finish_reason"]) != `"stop"` {
		t.Errorf("finish_reason = %s, want \"stop\"", ch["finish_reason"])
	}
	if lp, ok := ch["logprobs"]; !ok || string(lp) != "null" {
		t.Errorf("logprobs = %q (present %v), want null", lp, ok)
	}
	u := c.Usage
	if u.PromptTokens <= 0 || u.CompletionTokens <= 0 || u.TotalTokens != u.PromptTokens+u.CompletionTokens {
		t.Errorf("usage = %+v, want positive counts and total = prompt + completion", u)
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
		// The mock counts words: 2 + 5 in, 7 out, marked as estimated (LGW-56).
		InputTokens:  7,
		OutputTokens: 7,
		UsageSource:  provider.UsageEstimated,
	}
	if u.PromptTokens != 7 || u.CompletionTokens != 7 || u.TotalTokens != 14 {
		t.Errorf("usage = %+v, want 7/7/14", u)
	}
	// A local model is not checked, so PIIRedactions stays nil (SQL NULL).
	if !reflect.DeepEqual(ev, want) {
		t.Errorf("usage event = %+v, want %+v", ev, want)
	}
	if ev.LatencyMs < 0 {
		t.Errorf("latency_ms = %d", ev.LatencyMs)
	}
	if chatapi.Operation != "chat.completions" {
		t.Errorf("Operation = %q", chatapi.Operation)
	}

	// Every response has its own ID.
	c2, _ := wantCompletion(t, e.post(t, body, nil))
	if c2.ID == c.ID {
		t.Errorf("two responses share the id %q", c.ID)
	}
}

func TestUnknownModel(t *testing.T) {
	e := newEnv(t, setup{})
	rec := e.post(t, chatBody("gpt-nonexistent", ""), nil)
	wantError(t, rec, http.StatusNotFound, apierror.TypeInvalidRequest, apierror.CodeModelNotFound, "model", false)
	e.noEvents(t)
	if n := len(e.fake.calls()); n != 0 {
		t.Errorf("adapter calls = %d, want 0", n)
	}
}

func TestInvalidRequests(t *testing.T) {
	const (
		invalid     = apierror.CodeInvalidRequest
		unsupported = apierror.CodeUnsupportedParameter
	)
	msg := `"messages":[{"role":"user","content":"hi"}]`
	model := `"model":"default-chat"`
	withMsg := func(m string) string { return `{` + model + `,"messages":[` + m + `]}` }
	cases := map[string]struct {
		body  string
		code  string
		param string // "" means null
	}{
		"bad JSON":             {`{"model":`, invalid, ""},
		"empty body":           {``, invalid, ""},
		"JSON array body":      {`[{"model":"default-chat"}]`, invalid, ""},
		"JSON null body":       {`null`, invalid, ""},
		"missing model":        {`{` + msg + `}`, invalid, "model"},
		"null model":           {`{"model":null,` + msg + `}`, invalid, "model"},
		"empty model":          {`{"model":"",` + msg + `}`, invalid, "model"},
		"model not a string":   {`{"model":5,` + msg + `}`, invalid, "model"},
		"missing messages":     {`{` + model + `}`, invalid, "messages"},
		"empty messages":       {`{` + model + `,"messages":[]}`, invalid, "messages"},
		"messages not a list":  {`{` + model + `,"messages":"hi"}`, invalid, "messages"},
		"message not object":   {withMsg(`"hi"`), invalid, "messages[0]"},
		"temperature too high": {chatBody(aliasEcho, `"temperature":3`), invalid, "temperature"},
		"temperature negative": {chatBody(aliasEcho, `"temperature":-0.1`), invalid, "temperature"},
		"temperature string":   {chatBody(aliasEcho, `"temperature":"hot"`), invalid, "temperature"},
		"top_p too high":       {chatBody(aliasEcho, `"top_p":1.5`), invalid, "top_p"},
		"both token limits": {
			chatBody(aliasEcho, `"max_tokens":5,"max_completion_tokens":5`), invalid, "max_tokens",
		},
		"max_tokens zero":             {chatBody(aliasEcho, `"max_tokens":0`), invalid, "max_tokens"},
		"max_completion_tokens zero":  {chatBody(aliasEcho, `"max_completion_tokens":0`), invalid, "max_completion_tokens"},
		"max_tokens fraction":         {chatBody(aliasEcho, `"max_tokens":1.5`), invalid, "max_tokens"},
		"n two":                       {chatBody(aliasEcho, `"n":2`), unsupported, "n"},
		"n zero":                      {chatBody(aliasEcho, `"n":0`), invalid, "n"},
		"unknown field functions":     {chatBody(aliasEcho, `"functions":[]`), unsupported, "functions"},
		"client reasoning_effort":     {chatBody(aliasEcho, `"reasoning_effort":"high"`), unsupported, "reasoning_effort"},
		"tools":                       {chatBody(aliasEcho, `"tools":[{"type":"function"}]`), unsupported, "tools"},
		"tool_choice auto":            {chatBody(aliasEcho, `"tool_choice":"auto"`), unsupported, "tool_choice"},
		"tool_choice object":          {chatBody(aliasEcho, `"tool_choice":{"type":"function"}`), unsupported, "tool_choice"},
		"response_format json_object": {chatBody(aliasEcho, `"response_format":{"type":"json_object"}`), unsupported, "response_format"},
		"logprobs true":               {chatBody(aliasEcho, `"logprobs":true`), unsupported, "logprobs"},
		"store true":                  {chatBody(aliasEcho, `"store":true`), unsupported, "store"},
		"message tool_calls": {
			withMsg(`{"role":"assistant","content":"x","tool_calls":[]}`), unsupported, "messages[0].tool_calls",
		},
		"role tool":     {withMsg(`{"role":"tool","content":"x"}`), unsupported, "messages[0].role"},
		"role function": {withMsg(`{"role":"function","content":"x"}`), unsupported, "messages[0].role"},
		"role robot":    {withMsg(`{"role":"robot","content":"x"}`), invalid, "messages[0].role"},
		"missing role":  {withMsg(`{"content":"x"}`), invalid, "messages[0].role"},
		"second message bad role": {
			withMsg(`{"role":"user","content":"x"},{"role":"robot","content":"y"}`), invalid, "messages[1].role",
		},
		"missing content": {withMsg(`{"role":"user"}`), invalid, "messages[0].content"},
		"null content":    {withMsg(`{"role":"user","content":null}`), invalid, "messages[0].content"},
		"empty parts":     {withMsg(`{"role":"user","content":[]}`), invalid, "messages[0].content"},
		"image_url part": {
			withMsg(`{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://x"}}]}`),
			unsupported, "messages[0].content[0].type",
		},
		"second part image": {
			withMsg(`{"role":"user","content":[{"type":"text","text":"a"},{"type":"image_url"}]}`),
			unsupported, "messages[0].content[1].type",
		},
		"text part without text": {
			withMsg(`{"role":"user","content":[{"type":"text"}]}`), invalid, "messages[0].content[0].text",
		},
		"empty name": {withMsg(`{"role":"user","content":"x","name":""}`), invalid, "messages[0].name"},
		"name too long": {
			withMsg(`{"role":"user","content":"x","name":"` + strings.Repeat("n", 65) + `"}`), invalid, "messages[0].name",
		},
		"stream string":                 {chatBody(aliasEcho, `"stream":"true"`), invalid, "stream"},
		"stream_options without stream": {chatBody(aliasEcho, `"stream_options":{"include_usage":true}`), invalid, "stream_options"},
		"stream_options with stream false": {
			chatBody(aliasEcho, `"stream":false,"stream_options":{"include_usage":true}`), invalid, "stream_options",
		},
		"stream_options with stream null": {
			chatBody(aliasEcho, `"stream":null,"stream_options":{}`), invalid, "stream_options",
		},
		"stream_options string":  {chatBody(aliasEcho, `"stream":true,"stream_options":"x"`), invalid, "stream_options"},
		"stream_options list":    {chatBody(aliasEcho, `"stream":true,"stream_options":[]`), invalid, "stream_options"},
		"stream_options number":  {chatBody(aliasEcho, `"stream":true,"stream_options":1`), invalid, "stream_options"},
		"stream_options boolean": {chatBody(aliasEcho, `"stream":true,"stream_options":true`), invalid, "stream_options"},
		"stream_options unknown key": {
			chatBody(aliasEcho, `"stream":true,"stream_options":{"include_usage":true,"chunk_size":1}`),
			unsupported, "stream_options.chunk_size",
		},
		"stream_options empty key": {
			chatBody(aliasEcho, `"stream":true,"stream_options":{"":true}`), unsupported, `stream_options.""`,
		},
		"include_usage string": {
			chatBody(aliasEcho, `"stream":true,"stream_options":{"include_usage":"yes"}`),
			invalid, "stream_options.include_usage",
		},
		"include_usage number": {
			chatBody(aliasEcho, `"stream":true,"stream_options":{"include_usage":1}`),
			invalid, "stream_options.include_usage",
		},
		"stop five items": {
			chatBody(aliasEcho, `"stop":["a","b","c","d","e"]`), invalid, "stop",
		},
		"stop empty list":   {chatBody(aliasEcho, `"stop":[]`), invalid, "stop"},
		"stop empty string": {chatBody(aliasEcho, `"stop":""`), invalid, "stop"},
		"user too long":     {chatBody(aliasEcho, `"user":"`+strings.Repeat("u", 257)+`"`), invalid, "user"},
		"body over 1 MiB": {
			withMsg(`{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}`), invalid, "",
		},
		"n fraction":                     {chatBody(aliasEcho, `"n":1.5`), invalid, "n"},
		"n string":                       {chatBody(aliasEcho, `"n":"1"`), invalid, "n"},
		"max_tokens string":              {chatBody(aliasEcho, `"max_tokens":"5"`), invalid, "max_tokens"},
		"max_completion_tokens fraction": {chatBody(aliasEcho, `"max_completion_tokens":1.5`), invalid, "max_completion_tokens"},
		"max_tokens negative float":      {chatBody(aliasEcho, `"max_tokens":-1.0`), invalid, "max_tokens"},
		"seed fraction":                  {chatBody(aliasEcho, `"seed":1.5`), invalid, "seed"},
		"seed string":                    {chatBody(aliasEcho, `"seed":"5"`), invalid, "seed"},
		"seed beyond int64":              {chatBody(aliasEcho, `"seed":1e19`), invalid, "seed"},
		"tool_choice required":           {chatBody(aliasEcho, `"tool_choice":"required"`), unsupported, "tool_choice"},
		"tool_choice number":             {chatBody(aliasEcho, `"tool_choice":5`), invalid, "tool_choice"},
		"tool_choice bool":               {chatBody(aliasEcho, `"tool_choice":true`), invalid, "tool_choice"},
		"tool_choice list":               {chatBody(aliasEcho, `"tool_choice":[]`), invalid, "tool_choice"},
		"tools object":                   {chatBody(aliasEcho, `"tools":{}`), invalid, "tools"},
		"response_format empty":          {chatBody(aliasEcho, `"response_format":{}`), invalid, "response_format.type"},
		"response_format null type":      {chatBody(aliasEcho, `"response_format":{"type":null}`), invalid, "response_format.type"},
		"response_format number type":    {chatBody(aliasEcho, `"response_format":{"type":5}`), invalid, "response_format.type"},
		"response_format string":         {chatBody(aliasEcho, `"response_format":"text"`), invalid, "response_format"},
		"response_format extra key": {
			chatBody(aliasEcho, `"response_format":{"type":"text","x":1}`), unsupported, "response_format.x",
		},
		"content part cache_control": {
			withMsg(`{"role":"user","content":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}]}`),
			unsupported, "messages[0].content[0].cache_control",
		},
		"unknown message field": {withMsg(`{"role":"user","content":"x","audio":{}}`), unsupported, "messages[0].audio"},
		// The empty key is unknown too and is named "" in the param.
		"empty top-level key":         {chatBody(aliasEcho, `"":null`), unsupported, `""`},
		"empty key with a valid body": {chatBody(aliasFake, `"":1,"temperature":1`), unsupported, `""`},
		"empty key sorts first":       {chatBody(aliasEcho, `"":null,"reasoning_effort":"high"`), unsupported, `""`},
		"empty key before functions":  {chatBody(aliasEcho, `"functions":[],"":null`), unsupported, `""`},
		"empty message key":           {withMsg(`{"role":"user","content":"x","":null}`), unsupported, `messages[0].""`},
		"empty key on a later message": {
			withMsg(`{"role":"user","content":"x"},{"role":"user","content":"y","":1}`), unsupported, `messages[1].""`,
		},
		"empty content part key": {
			withMsg(`{"role":"user","content":[{"type":"text","text":"a","":null}]}`),
			unsupported, `messages[0].content[0].""`,
		},
		"empty response_format key": {
			chatBody(aliasEcho, `"response_format":{"type":"text","":null}`), unsupported, `response_format.""`,
		},
		// exactInt: no float64 rounding, no fractions, nothing beyond int64.
		"n just above 1":         {chatBody(aliasEcho, `"n":1.0000000000000001`), invalid, "n"},
		"n huge exponent":        {chatBody(aliasEcho, `"n":1e99999999999999999999`), invalid, "n"},
		"max_tokens tiny exp":    {chatBody(aliasEcho, `"max_tokens":1e-1`), invalid, "max_tokens"},
		"leading-dot number":     {chatBody(aliasEcho, `"seed":.5`), invalid, ""},
		"max_tokens exponent .5": {chatBody(aliasEcho, `"max_tokens":5e-1`), invalid, "max_tokens"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{})
			rec := e.post(t, tc.body, nil)
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, tc.code, tc.param, false)
			e.noEvents(t)
		})
	}
}

// Many OpenAI clients send the no-op values of unsupported features by default; they
// must pass, as must null fields and the boundaries of the schema.
func TestAcceptedRequests(t *testing.T) {
	cases := map[string]string{
		"gateway.yaml no-op defaults": chatBody(aliasEcho,
			`"tools":[],"tool_choice":"none","parallel_tool_calls":true,"response_format":{"type":"text"},`+
				`"logprobs":false,"store":false`),
		"stream false and null options": chatBody(aliasEcho, `"stream":false,"stream_options":null`),
		"n one":                         chatBody(aliasEcho, `"n":1`),
		"null optional fields": chatBody(aliasEcho,
			`"temperature":null,"top_p":null,"stop":null,"seed":null,"max_tokens":null,"n":null,"tools":null,"user":null`),
		"all sampling fields": chatBody(aliasEcho,
			`"temperature":2,"top_p":0,"presence_penalty":-2,"frequency_penalty":2,"seed":42,"stop":["a","b","c","d"]`),
		"stop as a string":      chatBody(aliasEcho, `"stop":"END"`),
		"max_completion_tokens": chatBody(aliasEcho, `"max_completion_tokens":100`),
		"developer role and name": `{"model":"default-chat","messages":[
			{"role":"developer","content":"x"},{"role":"user","content":"y","name":"bob"},
			{"role":"assistant","content":"z"},{"role":"user","content":"w"}]}`,
		"body just under 1 MiB": `{"model":"default-chat","messages":[{"role":"user","content":"` +
			strings.Repeat("x", 1<<20-100) + `"}]}`,
		"stream and tool_choice null": chatBody(aliasEcho, `"stream":null,"tool_choice":null`),
		"integral floats":             chatBody(aliasEcho, `"n":1.0,"max_tokens":1e3,"seed":1e3`),
		"max_completion_tokens 1.0":   chatBody(aliasEcho, `"max_completion_tokens":1.0`),
		"response_format null":        chatBody(aliasEcho, `"response_format":null`),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{})
			wantCompletion(t, e.post(t, body, nil))
			if ev := e.oneEvent(t); ev.Outcome != store.OutcomeSuccess {
				t.Errorf("outcome = %q", ev.Outcome)
			}
		})
	}
}

func TestTextPartsJoined(t *testing.T) {
	e := newEnv(t, setup{})
	body := `{"model":"default-chat","messages":[{"role":"user","content":[` +
		`{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`
	_, content := wantCompletion(t, e.post(t, body, nil))
	// The mock echoes the last user message; strings.Fields turns the newline into a space,
	// so the exact join is checked on the adapter request below.
	if content != "Mock answer: a b" {
		t.Errorf("content = %q, want the echo of both parts", content)
	}

	e = newEnv(t, setup{})
	wantCompletion(t, e.post(t, strings.Replace(body, aliasEcho, aliasFake, 1), nil))
	calls := e.fake.calls()
	if len(calls) != 1 || len(calls[0].Messages) != 1 || calls[0].Messages[0].Content != "a\nb" {
		t.Errorf("adapter requests = %+v, want one message with content \"a\\nb\"", calls)
	}
}

// A null optional field counts as unset, so it needs no capability.
func TestNullFieldIsUnset(t *testing.T) {
	e := newEnv(t, setup{})
	wantCompletion(t, e.post(t, chatBody(aliasBare, `"temperature":null,"stop":null,"seed":null`), nil))
	calls := e.fake.calls()
	if len(calls) != 1 {
		t.Fatalf("adapter calls = %d, want 1", len(calls))
	}
	if r := calls[0]; r.Temperature != nil || r.Stop != nil || r.Seed != nil {
		t.Errorf("adapter request = %+v, want the null fields unset", r)
	}

	// The real mock-error model has no capabilities either: the request reaches it.
	e = newEnv(t, setup{})
	rec := e.post(t, chatBody(aliasError, `"temperature":null`), nil)
	wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", true)
}

func TestCapabilityCheck(t *testing.T) {
	cases := map[string]struct {
		body  string
		param string
	}{
		"temperature on mock-error": {chatBody(aliasError, `"temperature":0.5`), "temperature"},
		"name on mock-error": {
			`{"model":"mock-error","messages":[{"role":"user","content":"x","name":"bob"}]}`, "messages[0].name",
		},
		"name on a later message": {
			`{"model":"mock-error","messages":[{"role":"system","content":"x"},{"role":"user","content":"y","name":"bob"}]}`,
			"messages[1].name",
		},
		"temperature on a bare model": {chatBody(aliasBare, `"temperature":0`), "temperature"},
		"top_p":                       {chatBody(aliasBare, `"top_p":0.5`), "top_p"},
		"stop":                        {chatBody(aliasBare, `"stop":"x"`), "stop"},
		"seed":                        {chatBody(aliasBare, `"seed":1`), "seed"},
		"presence_penalty":            {chatBody(aliasBare, `"presence_penalty":1`), "presence_penalty"},
		"frequency_penalty":           {chatBody(aliasBare, `"frequency_penalty":1`), "frequency_penalty"},
		"top_p on a model with only some capabilities": {
			chatBody(aliasFake, `"temperature":1,"top_p":0.5`), "top_p",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{})
			rec := e.post(t, tc.body, nil)
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest,
				apierror.CodeUnsupportedParameter, tc.param, false)
			e.noEvents(t)
			if n := len(e.fake.calls()); n != 0 {
				t.Errorf("adapter calls = %d, want 0", n)
			}
		})
	}
}

// Model and ReasoningEffort come from the catalog entry; the client fields reach the
// adapter unchanged.
func TestRoutingFromCatalog(t *testing.T) {
	e := newEnv(t, setup{})
	body := `{"model":"fake-chat","messages":[{"role":"system","content":"s"},{"role":"user","content":"u","name":"bob"}],` +
		`"temperature":0.7,"stop":["END"],"max_tokens":42}`
	c, content := wantCompletion(t, e.post(t, body, nil))
	if c.Model != aliasFake {
		t.Errorf("model = %q, want the alias %q", c.Model, aliasFake)
	}
	if content != "fake answer" || c.Usage.PromptTokens != 3 || c.Usage.CompletionTokens != 2 || c.Usage.TotalTokens != 5 {
		t.Errorf("content %q, usage %+v; want the adapter's answer and 3/2/5", content, c.Usage)
	}

	calls := e.fake.calls()
	if len(calls) != 1 {
		t.Fatalf("adapter calls = %d, want 1", len(calls))
	}
	r := calls[0]
	if r.Model != fakeModel || r.ReasoningEffort != fakeReasoning {
		t.Errorf("Model %q, ReasoningEffort %q; want %q, %q", r.Model, r.ReasoningEffort, fakeModel, fakeReasoning)
	}
	if r.Temperature == nil || *r.Temperature != 0.7 {
		t.Errorf("Temperature = %v, want 0.7", r.Temperature)
	}
	if r.MaxOutputTokens == nil || *r.MaxOutputTokens != 42 {
		t.Errorf("MaxOutputTokens = %v, want 42", r.MaxOutputTokens)
	}
	if len(r.Stop) != 1 || r.Stop[0] != "END" {
		t.Errorf("Stop = %v", r.Stop)
	}
	if r.TopP != nil || r.Seed != nil || r.PresencePenalty != nil || r.FrequencyPenalty != nil {
		t.Errorf("unset fields were sent: %+v", r)
	}
	want := []provider.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "u", Name: "bob"}}
	if len(r.Messages) != len(want) || r.Messages[0] != want[0] || r.Messages[1] != want[1] {
		t.Errorf("Messages = %+v, want %+v", r.Messages, want)
	}

	ev := e.oneEvent(t)
	if ev.Provider != catalog.ProviderOllama || ev.Model != fakeModel || ev.Outcome != store.OutcomeSuccess {
		t.Errorf("usage event = %+v, want provider ollama, model %q", ev, fakeModel)
	}
}

func TestMaxCompletionTokensSent(t *testing.T) {
	e := newEnv(t, setup{})
	wantCompletion(t, e.post(t, chatBody(aliasBare, `"max_completion_tokens":7`), nil))
	calls := e.fake.calls()
	if len(calls) != 1 {
		t.Fatalf("adapter calls = %d, want 1", len(calls))
	}
	if calls[0].MaxOutputTokens == nil || *calls[0].MaxOutputTokens != 7 {
		t.Errorf("adapter requests = %+v, want MaxOutputTokens 7", calls)
	}
	if calls[0].ReasoningEffort != "" {
		t.Errorf("ReasoningEffort = %q, want empty for an entry without one", calls[0].ReasoningEffort)
	}
}

func TestProviderUnavailable(t *testing.T) {
	e := newEnv(t, setup{})
	rec := e.post(t, chatBody(aliasError, ""), nil)
	wantError(t, rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, "", true)
	ev := e.oneEvent(t)
	if ev.Outcome != store.OutcomeError || ev.ErrorCode != string(provider.ClassProviderUnavailable) {
		t.Errorf("usage event = %+v, want error / provider_unavailable", ev)
	}
	if ev.Provider != catalog.ProviderMock || ev.Model != mock.ModelError || ev.RequestID != reqID || ev.Attempt != 1 {
		t.Errorf("usage event = %+v", ev)
	}
}

// providerDetail is provider error text that must never reach the client.
const providerDetail = "upstream said: secret-provider-detail"

func TestProviderErrorMapping(t *testing.T) {
	detail := errors.New(providerDetail)
	cases := map[string]struct {
		err        error
		status     int
		typ        string
		code       string
		retryable  bool
		retryAfter string
		usageCode  string
	}{
		"rate limited with Retry-After": {
			err: &provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: 1500 * time.Millisecond,
				Provider: "fake", Status: 429, Err: detail,
			},
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "2", usageCode: "rate_limited",
		},
		"rate limited without Retry-After": {
			err: &provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, NotSent: true, Provider: "fake", Status: 429, Err: detail,
			},
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, usageCode: "rate_limited",
		},
		"wrapped rate limit": {
			err: fmt.Errorf("call: %w", &provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: 3 * time.Second, Provider: "fake",
			}),
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "3", usageCode: "rate_limited",
		},
		"FromStatus 429": {
			err:    provider.FromStatus("fake", http.StatusTooManyRequests, "7", providerDetail),
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "7", usageCode: "rate_limited",
		},
		// A retryable provider_error (5xx, broken body) is transient: 503, but the call
		// was sent, so the client must not retry.
		"provider 500 is unavailable": {
			err: &provider.Error{
				Class: provider.ClassProviderError, Retryable: true, Provider: "fake", Status: 500, Err: detail,
			},
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			usageCode: "provider_unavailable",
		},
		"provider 500 forwards Retry-After": {
			err: &provider.Error{
				Class: provider.ClassProviderError, Retryable: true, Provider: "fake", Status: 500,
				RetryAfter: 2 * time.Second,
			},
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			retryAfter: "2", usageCode: "provider_unavailable",
		},
		"FromStatus 503 with Retry-After": {
			err:    provider.FromStatus("fake", http.StatusServiceUnavailable, "2", providerDetail),
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			retryAfter: "2", usageCode: "provider_unavailable",
		},
		"provider 400 is final": {
			err:    &provider.Error{Class: provider.ClassProviderError, Provider: "fake", Status: 400, Err: detail},
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
			usageCode: "provider_error",
		},
		"FromStatus 404": {
			err:    provider.FromStatus("fake", http.StatusNotFound, "3", providerDetail),
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
			usageCode: "provider_error",
		},
		"provider 400 ignores Retry-After": {
			err: &provider.Error{
				Class: provider.ClassProviderError, Provider: "fake", Status: 400, RetryAfter: 5 * time.Second,
			},
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
			usageCode: "provider_error",
		},
		"unavailable, maybe sent": {
			err: &provider.Error{
				Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake", Err: detail,
			},
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			usageCode: "provider_unavailable",
		},
		"unavailable, not sent": {
			err: &provider.Error{
				Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake", NotSent: true,
			},
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			retryable: true, usageCode: "provider_unavailable",
		},
		"unavailable forwards Retry-After": {
			err: &provider.Error{
				Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake", NotSent: true,
				RetryAfter: 2500 * time.Millisecond,
			},
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			retryable: true, retryAfter: "3", usageCode: "provider_unavailable",
		},
		"provider timeout before the request deadline": {
			err:    &provider.Error{Class: provider.ClassTimeout, Retryable: true, Provider: "fake", Err: detail},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout,
			usageCode: "timeout",
		},
		"plain error": {
			err:    errors.New("boom " + providerDetail),
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
			usageCode: "provider_error",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
				return provider.ChatResult{}, tc.err
			}})
			rec := e.post(t, chatBody(aliasFake, ""), nil)
			wantError(t, rec, tc.status, tc.typ, tc.code, "", tc.retryable)
			if got := sent(rec).Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			for _, leak := range []string{"secret-provider-detail", "boom", "fake:"} {
				if strings.Contains(rec.Body.String(), leak) {
					t.Errorf("body leaks the provider error %q: %s", leak, rec.Body)
				}
			}
			ev := e.oneEvent(t)
			if ev.Outcome != store.OutcomeError || ev.ErrorCode != tc.usageCode || ev.Model != fakeModel {
				t.Errorf("usage event = %+v, want error / %s", ev, tc.usageCode)
			}
		})
	}
}

// The reply is written and flushed before the usage insert, so a slow insert cannot
// delay it: net/http holds a small unflushed body until the handler returns. The cases
// run on synctest's fake clock, so the deadline case cannot expire before the call.
func TestReplyBeforeUsage(t *testing.T) {
	cases := map[string]struct {
		alias string
		fn    func(context.Context, provider.ChatRequest) (provider.ChatResult, error)
	}{
		"success":              {alias: aliasEcho},
		"provider unavailable": {alias: aliasError},
		"provider error": {alias: aliasFake, fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
			return provider.ChatResult{}, &provider.Error{Class: provider.ClassProviderError, Status: 400, Provider: "fake"}
		}},
		"deadline exceeded": {alias: aliasFake, fn: waitForContext},
		"rate limited":      {alias: aliasFake, fn: rateLimited},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{fn: tc.fn})
				rec := e.post(t, chatBody(tc.alias, ""), map[string]string{chatapi.DeadlineHeader: "50"})
				e.oneEvent(t)
				got := e.usage.repliesAtInsert()
				want := reply{status: rec.Code, bodyLen: rec.Body.Len(), flushed: true}
				if len(got) != 1 || got[0] != want || want.bodyLen == 0 {
					t.Errorf("reply at insert = %+v, want the final, flushed reply %+v", got, want)
				}
				// With Content-Length the flushed reply is complete; a chunked one would end
				// only when the handler returns, after the insert.
				if cl := sent(rec).Get("Content-Length"); cl != strconv.Itoa(rec.Body.Len()) {
					t.Errorf("Content-Length = %q, want the body length %d", cl, rec.Body.Len())
				}
			})
		})
	}
}

// rateLimited fails at once with a provider 429.
func rateLimited(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
	return provider.ChatResult{}, &provider.Error{
		Class: provider.ClassRateLimited, Retryable: true, NotSent: true, Status: http.StatusTooManyRequests, Provider: "fake",
	}
}

// waitForContext blocks until ctx is done and returns its normalized error.
func waitForContext(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
	<-ctx.Done()
	return provider.ChatResult{}, provider.FromContext(ctx, "fake")
}

// The deadline tests run on synctest's fake clock: a short budget then always expires
// during the call, never before it, however loaded the machine is.
func TestDeadlineExceeded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{fn: waitForContext})
		start := time.Now()
		rec := e.post(t, chatBody(aliasFake, ""), map[string]string{chatapi.DeadlineHeader: "50"})
		// The attempt was sent and may be billed, so the timeout is not retryable.
		wantError(t, rec, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, "", false)
		if waited := time.Since(start); waited != 50*time.Millisecond {
			t.Errorf("reply after %v, want exactly the 50ms budget", waited)
		}
		ev := e.oneEvent(t)
		if ev.Outcome != store.OutcomeError || ev.ErrorCode != string(provider.ClassTimeout) || ev.LatencyMs != 50 {
			t.Errorf("usage event = %+v, want error / timeout after 50ms", ev)
		}
		if n := len(e.fake.calls()); n != 1 {
			t.Errorf("adapter calls = %d, want 1", n)
		}
	})
}

// A plain (non-provider) error after the request deadline is still a timeout.
func TestDeadlineExceededPlainError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
			<-ctx.Done()
			return provider.ChatResult{}, errors.New("read: i/o timeout")
		}})
		rec := e.post(t, chatBody(aliasFake, ""), map[string]string{chatapi.DeadlineHeader: "20"})
		wantError(t, rec, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, "", false)
		if ev := e.oneEvent(t); ev.ErrorCode != string(provider.ClassTimeout) {
			t.Errorf("usage event = %+v, want timeout", ev)
		}
	})
}

// A provider reply that arrives as the request budget runs out keeps its own status:
// only an error without a provider response (Status 0) becomes the deadline's 504.
func TestProviderReplyAtDeadline(t *testing.T) {
	cases := map[string]struct {
		err        *provider.Error
		status     int
		typ        string
		code       string
		retryable  bool
		retryAfter string
		usageCode  string
	}{
		"429 with Retry-After": {
			err: &provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, NotSent: true, RetryAfter: 2 * time.Second,
				Provider: "fake", Status: http.StatusTooManyRequests,
			},
			status: http.StatusTooManyRequests, typ: apierror.TypeRateLimit, code: apierror.CodeRateLimited,
			retryable: true, retryAfter: "2", usageCode: "rate_limited",
		},
		"final 500": {
			err:    &provider.Error{Class: provider.ClassProviderError, Provider: "fake", Status: 500},
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
			usageCode: "provider_error",
		},
		"retryable 500": {
			err:    &provider.Error{Class: provider.ClassProviderError, Retryable: true, Provider: "fake", Status: 500},
			status: http.StatusServiceUnavailable, typ: apierror.TypeAPI, code: apierror.CodeProviderUnavailable,
			usageCode: "provider_unavailable",
		},
		"400": {
			err:    &provider.Error{Class: provider.ClassProviderError, Provider: "fake", Status: 400},
			status: http.StatusBadGateway, typ: apierror.TypeAPI, code: apierror.CodeProviderError,
			usageCode: "provider_error",
		},
		// No provider response: the deadline wins and the outcome is unknown.
		"connection reset, no status": {
			err: &provider.Error{
				Class: provider.ClassProviderUnavailable, Retryable: true, Provider: "fake", Err: errors.New("reset"),
			},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout,
			usageCode: "timeout",
		},
		"provider error, no status": {
			err:    &provider.Error{Class: provider.ClassProviderError, Provider: "fake"},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout,
			usageCode: "timeout",
		},
		"rate limit class, no status": {
			err: &provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, RetryAfter: 2 * time.Second, Provider: "fake",
			},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout,
			usageCode: "timeout",
		},
		"timeout with a status": {
			err:    &provider.Error{Class: provider.ClassTimeout, Provider: "fake", Status: http.StatusGatewayTimeout},
			status: http.StatusGatewayTimeout, typ: apierror.TypeTimeout, code: apierror.CodeTimeout,
			usageCode: "timeout",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
					<-ctx.Done()
					return provider.ChatResult{}, tc.err
				}})
				rec := e.post(t, chatBody(aliasFake, ""), map[string]string{chatapi.DeadlineHeader: "50"})
				wantError(t, rec, tc.status, tc.typ, tc.code, "", tc.retryable)
				if got := sent(rec).Get("Retry-After"); got != tc.retryAfter {
					t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
				}
				ev := e.oneEvent(t)
				if ev.Outcome != store.OutcomeError || ev.ErrorCode != tc.usageCode || ev.LatencyMs != 50 {
					t.Errorf("usage event = %+v, want error / %s after 50ms", ev, tc.usageCode)
				}
			})
		})
	}
}

// A provider timeout is a 504 even with a provider status and time left in the budget.
func TestProviderTimeoutWithStatus(t *testing.T) {
	e := newEnv(t, setup{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{}, &provider.Error{
			Class: provider.ClassTimeout, Retryable: true, Provider: "fake", Status: http.StatusRequestTimeout,
		}
	}})
	rec := e.post(t, chatBody(aliasFake, ""), nil)
	wantError(t, rec, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, "", false)
	if ev := e.oneEvent(t); ev.ErrorCode != string(provider.ClassTimeout) {
		t.Errorf("usage event = %+v, want timeout", ev)
	}
}

func TestDeadlineBudget(t *testing.T) {
	const maxDeadline = time.Second
	cases := map[string]struct {
		header string // "" means no header
		want   time.Duration
	}{
		"no header":            {"", maxDeadline},
		"below the maximum":    {"500", 500 * time.Millisecond},
		"one millisecond":      {"1", time.Millisecond},
		"equal to the maximum": {"1000", maxDeadline},
		"above the maximum":    {"999999", maxDeadline},
		"max int64":            {"9223372036854775807", maxDeadline},
		"overflows int64":      {"99999999999999999999", maxDeadline},
		"plus sign":            {"+500", 500 * time.Millisecond},
		"plus sign, overflows": {"+99999999999999999999", maxDeadline},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// The fake clock stands still while the handler runs, so even a 1ms budget is
			// still open at the call, and the deadline is exact.
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{maxDeadline: maxDeadline})
				var header map[string]string
				if tc.header != "" {
					header = map[string]string{chatapi.DeadlineHeader: tc.header}
				}
				start := time.Now()
				rec := e.post(t, chatBody(aliasFake, ""), header)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
				}
				if d := e.fake.deadline(t); !d.Equal(start.Add(tc.want)) {
					t.Errorf("deadline = start + %v, want start + %v", d.Sub(start), tc.want)
				}
			})
		})
	}
}

// The header is in whole milliseconds, but the maximum may be finer: the budget is the
// smaller of the two at full precision.
func TestDeadlineBudgetPrecision(t *testing.T) {
	cases := map[string]struct {
		max    time.Duration
		header string // "" means no header
		want   time.Duration
	}{
		"1ms under a 1.5ms maximum":    {1500 * time.Microsecond, "1", time.Millisecond},
		"2ms over a 1.5ms maximum":     {1500 * time.Microsecond, "2", 1500 * time.Microsecond},
		"no header, 1.5ms maximum":     {1500 * time.Microsecond, "", 1500 * time.Microsecond},
		"overflow, 1.5ms maximum":      {1500 * time.Microsecond, "99999999999999999999", 1500 * time.Microsecond},
		"equal to a 60s maximum":       {time.Minute, "60000", time.Minute},
		"just above a 60s maximum":     {time.Minute, "60001", time.Minute},
		"just below a 60s maximum":     {time.Minute, "59999", 59999 * time.Millisecond},
		"max int64 with 60s maximum":   {time.Minute, "9223372036854775807", time.Minute},
		"1000ms under 1.0001s maximum": {time.Second + 100*time.Microsecond, "1000", time.Second},
		"1001ms over 1.0001s maximum":  {time.Second + 100*time.Microsecond, "1001", time.Second + 100*time.Microsecond},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{maxDeadline: tc.max})
				var header map[string]string
				if tc.header != "" {
					header = map[string]string{chatapi.DeadlineHeader: tc.header}
				}
				start := time.Now()
				rec := e.post(t, chatBody(aliasFake, ""), header)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
				}
				if d := e.fake.deadline(t); !d.Equal(start.Add(tc.want)) {
					t.Errorf("deadline = start + %v, want start + %v", d.Sub(start), tc.want)
				}
			})
		})
	}
}

func TestInvalidDeadlineHeader(t *testing.T) {
	for _, v := range []string{
		"abc", "0", "-5", "1.5", "5ms", "-99999999999999999999", "+", "+-5", "++5", " 5",
		// An overflow is clamped only when the whole value is digits.
		"99999999999999999999ms", "99999999999999999999 ", "99999999999999999999.5", "+-99999999999999999999",
		"99999999999999999999e3", "1e30",
	} {
		t.Run(v, func(t *testing.T) {
			e := newEnv(t, setup{})
			rec := e.post(t, chatBody(aliasFake, ""), map[string]string{chatapi.DeadlineHeader: v})
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeInvalidRequest,
				chatapi.DeadlineHeader, false)
			e.noEvents(t)
			if n := len(e.fake.calls()); n != 0 {
				t.Errorf("adapter calls = %d, want 0", n)
			}
		})
	}
}

// A client that leaves during the call gets no reply, but the attempt is recorded with a
// live context. A context error means cancelled; a real provider failure that raced the
// disconnect keeps its own code.
func TestClientGoneDuringCall(t *testing.T) {
	cases := map[string]struct {
		err       func(ctx context.Context) error
		outcome   string
		errorCode string
	}{
		"adapter reports cancelled": {
			err:     func(ctx context.Context) error { return provider.FromContext(ctx, "fake") },
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"plain error wrapping context.Canceled": {
			err:     func(context.Context) error { return fmt.Errorf("read body: %w", context.Canceled) },
			outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"provider 400": {
			err: func(context.Context) error {
				return &provider.Error{Class: provider.ClassProviderError, Provider: "fake", Status: 400}
			},
			outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"provider 500": {
			err: func(context.Context) error {
				return &provider.Error{Class: provider.ClassProviderError, Retryable: true, Provider: "fake", Status: 500}
			},
			outcome: store.OutcomeError, errorCode: "provider_unavailable",
		},
		"plain non-context error": {
			err:     func(context.Context) error { return errors.New("boom") },
			outcome: store.OutcomeError, errorCode: "provider_error",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			e := newEnv(t, setup{fn: func(callCtx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
				cancel()
				<-callCtx.Done()
				return provider.ChatResult{}, tc.err(callCtx)
			}})
			rec := e.postCtx(ctx, t, chatBody(aliasFake, ""), nil)

			if rec.Body.Len() != 0 {
				t.Errorf("body = %q, want nothing written", rec.Body)
			}
			if rec.Header().Get("Content-Type") != "" || rec.Header().Get(apierror.ShouldRetryHeader) != "" ||
				rec.Header().Get("Retry-After") != "" {
				t.Errorf("headers %v; want no reply", rec.Header())
			}
			ev := e.oneEvent(t) // also checks the insert context was live
			if ev.Outcome != tc.outcome || ev.ErrorCode != tc.errorCode {
				t.Errorf("usage event = %+v, want %s / %s", ev, tc.outcome, tc.errorCode)
			}
			if ev.Model != fakeModel || ev.RequestID != reqID {
				t.Errorf("usage event = %+v", ev)
			}
		})
	}
}

// slowBody returns its JSON only after delay, like a client that uploads slowly.
type slowBody struct {
	r     *strings.Reader
	delay time.Duration
	once  sync.Once
}

func (b *slowBody) Read(p []byte) (int, error) {
	b.once.Do(func() { <-time.After(b.delay) })
	return b.r.Read(p)
}

// The budget counts from arrival: a body that takes longer than the deadline to read
// leaves no time for the call. Nothing was sent, so the timeout is retryable.
func TestDeadlineCountsFromArrival(t *testing.T) {
	// synctest's fake clock makes the slow read instant and exact.
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
			&slowBody{r: strings.NewReader(chatBody(aliasFake, "")), delay: 60 * time.Millisecond})
		req.Header.Set("Authorization", "Bearer lgw_test")
		req.Header.Set(requestid.Header, reqID)
		req.Header.Set(chatapi.DeadlineHeader, "20")
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)

		wantError(t, rec, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, "", true)
		if n := len(e.fake.calls()); n != 0 {
			t.Errorf("adapter calls = %d, want 0", n)
		}
		e.noEvents(t)
	})

	// A read that ends within the budget leaves the rest of it for the call.
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t, setup{})
		start := time.Now()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
			&slowBody{r: strings.NewReader(chatBody(aliasFake, "")), delay: 30 * time.Millisecond})
		req.Header.Set("Authorization", "Bearer lgw_test")
		req.Header.Set(chatapi.DeadlineHeader, "100")
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
		}
		if got, want := e.fake.deadline(t), start.Add(100*time.Millisecond); !got.Equal(want) {
			t.Errorf("deadline = start + %v, want start + 100ms", got.Sub(start))
		}
	})
}

func TestIntegralFloatsSent(t *testing.T) {
	e := newEnv(t, setup{})
	wantCompletion(t, e.post(t, chatBody(aliasFake, `"n":1.0,"max_tokens":1e3,"seed":12.0`), nil))
	calls := e.fake.calls()
	if len(calls) != 1 {
		t.Fatalf("adapter calls = %d, want 1", len(calls))
	}
	r := calls[0]
	if r.MaxOutputTokens == nil || *r.MaxOutputTokens != 1000 || r.Seed == nil || *r.Seed != 12 {
		t.Errorf("MaxOutputTokens %v, Seed %v; want 1000 and 12", r.MaxOutputTokens, r.Seed)
	}
}

// An integer field is parsed from its digits, never through float64, so the adapter
// gets the exact value the client wrote.
func TestSeedExact(t *testing.T) {
	accepted := []struct {
		raw  string
		want int64
	}{
		{"7", 7},
		{"-3", -3},
		{"1.0", 1},
		{"1e3", 1000},
		{"1E3", 1000},
		{"1e+3", 1000},
		{"10e-1", 1},
		{"0.0", 0},
		{"-0", 0},
		{"0e5", 0},
		{"9223372036854775807", 9223372036854775807},
		{"-9223372036854775808", -9223372036854775808},
		{"9007199254740993", 9007199254740993},
		{"9007199254740993.0", 9007199254740993},
		{"0.00000000000000000001e20", 1},
		{"922337203685477580.7e1", 9223372036854775807},
		{"1e18", 1000000000000000000},
		{"0e3000000", 0},
		{"-0e-99999999", 0},
		{"0e99999999999999999999", 0},
		{"-0.0e-99999999999999999999", 0},
	}
	for _, tc := range accepted {
		t.Run("accepts "+tc.raw, func(t *testing.T) {
			e := newEnv(t, setup{})
			wantCompletion(t, e.post(t, chatBody(aliasFake, `"seed":`+tc.raw), nil))
			calls := e.fake.calls()
			if len(calls) != 1 {
				t.Fatalf("adapter calls = %d, want 1", len(calls))
			}
			if s := calls[0].Seed; s == nil || *s != tc.want {
				t.Errorf("Seed = %v, want %d", s, tc.want)
			}
		})
	}

	rejected := []string{
		"1.5", "1.0000000000000001", "1e-1", "-1.5", "9223372036854775808", "-9223372036854775809",
		"1e19", "92233720368547758080e-1", "1e999999999", "1e99999999999999999999", "1e-99999999999999999999",
		"1e3000000", `"5"`, "true", "[1]", "{}",
	}
	for _, raw := range rejected {
		t.Run("rejects "+raw, func(t *testing.T) {
			e := newEnv(t, setup{})
			rec := e.post(t, chatBody(aliasFake, `"seed":`+raw), nil)
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeInvalidRequest, "seed", false)
			e.noEvents(t)
			if n := len(e.fake.calls()); n != 0 {
				t.Errorf("adapter calls = %d, want 0", n)
			}
		})
	}
}

// Client-chosen names are cut to 64 runes in param and message, so a huge key cannot
// blow up the error body.
func TestLongNamesClipped(t *testing.T) {
	ascii := strings.Repeat("k", 200)
	runes := strings.Repeat("é", 200)
	clipped := func(s string) string { return string([]rune(s)[:64]) + "…" }
	cases := map[string]struct {
		body    string
		param   string
		full    string // must not appear in the body
		clipped string // must appear in the message
	}{
		"unknown top-level key": {
			body: chatBody(aliasEcho, `"`+ascii+`":1`), param: clipped(ascii), full: ascii, clipped: clipped(ascii),
		},
		"unknown multibyte key": {
			body: chatBody(aliasEcho, `"`+runes+`":1`), param: clipped(runes), full: runes, clipped: clipped(runes),
		},
		"unknown message key": {
			body:  `{"model":"default-chat","messages":[{"role":"user","content":"x","` + ascii + `":1}]}`,
			param: "messages[0]." + clipped(ascii), full: ascii, clipped: clipped(ascii),
		},
		"unknown content part key": {
			body:  `{"model":"default-chat","messages":[{"role":"user","content":[{"type":"text","text":"a","` + ascii + `":1}]}]}`,
			param: "messages[0].content[0]." + clipped(ascii), full: ascii, clipped: clipped(ascii),
		},
		"unsupported content part type": {
			body:  `{"model":"default-chat","messages":[{"role":"user","content":[{"type":"` + ascii + `"}]}]}`,
			param: "messages[0].content[0].type", full: ascii, clipped: clipped(ascii),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{})
			rec := e.post(t, tc.body, nil)
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeUnsupportedParameter,
				tc.param, false)
			var b errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(b.Error.Message, tc.clipped) {
				t.Errorf("message = %q, want it to contain the clipped name", b.Error.Message)
			}
			if strings.Contains(rec.Body.String(), tc.full) {
				t.Errorf("body repeats the full 200-rune name: %s", rec.Body)
			}
		})
	}

	// A name of exactly 64 runes is kept whole.
	exact := strings.Repeat("k", 64)
	e := newEnv(t, setup{})
	wantError(t, e.post(t, chatBody(aliasEcho, `"`+exact+`":1`), nil), http.StatusBadRequest,
		apierror.TypeInvalidRequest, apierror.CodeUnsupportedParameter, exact, false)
}

// A client that left before the call makes no provider attempt.
func TestClientGoneBeforeCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e := newEnv(t, setup{})
	rec := e.postCtx(ctx, t, chatBody(aliasFake, ""), nil)
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want nothing written", rec.Body)
	}
	if n := len(e.fake.calls()); n != 0 {
		t.Errorf("adapter calls = %d, want 0", n)
	}
	e.noEvents(t)
}

func TestUsageInsertFailure(t *testing.T) {
	e := newEnv(t, setup{usageErr: errors.New("db down")})
	_, content := wantCompletion(t, e.post(t, chatBody(aliasEcho, ""), nil))
	if content != "Mock answer: hello there" {
		t.Errorf("content = %q", content)
	}
	if events := e.events(t); len(events) != 1 {
		t.Errorf("insert attempts = %d, want 1", len(events))
	}

	// A failed insert does not change an error reply either.
	e = newEnv(t, setup{usageErr: errors.New("db down")})
	wantError(t, e.post(t, chatBody(aliasError, ""), nil), http.StatusServiceUnavailable,
		apierror.TypeAPI, apierror.CodeProviderUnavailable, "", true)
}

// Idempotent replay is not built yet, so any Idempotency-Key header, even an empty one,
// is refused before the model lookup: no provider call and no usage row.
func TestIdempotencyKeyRejected(t *testing.T) {
	const (
		header  = "Idempotency-Key"
		message = "Unsupported parameter: Idempotency-Key. Idempotent replay is not available yet; retry without the header."
	)
	tests := []struct {
		name  string
		alias string
		value string
	}{
		{name: "with value on echo", alias: aliasEcho, value: "key-1"},
		{name: "empty value on echo", alias: aliasEcho, value: ""},
		{name: "with value on adapter model", alias: aliasFake, value: "key-1"},
		{name: "empty value on adapter model", alias: aliasFake, value: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, setup{})
			rec := e.post(t, chatBody(tc.alias, ""), map[string]string{header: tc.value})
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeUnsupportedParameter,
				header, false)
			var b errorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
				t.Fatal(err)
			}
			if b.Error.Message != message {
				t.Errorf("message = %q, want %q", b.Error.Message, message)
			}
			if n := len(e.fake.calls()); n != 0 {
				t.Errorf("adapter calls = %d, want 0", n)
			}
			e.noEvents(t)
		})
	}
}

// The Idempotency-Key check sits after the deadline header check. It reads the decoded
// body, because a valid stream request gets its own error, but it still wins over every
// body error and over the model lookup and capability checks.
func TestIdempotencyKeyCheckOrder(t *testing.T) {
	const (
		key           = "Idempotency-Key"
		notAvailable  = "Unsupported parameter: Idempotency-Key. Idempotent replay is not available yet; retry without the header."
		notWithStream = "Idempotency-Key is not supported with stream=true"
	)
	tests := []struct {
		name     string
		body     string
		header   map[string]string
		wantCode string
		param    string
		message  string // "" skips the check
	}{
		{
			name:     "invalid deadline wins",
			body:     chatBody(aliasEcho, ""),
			header:   map[string]string{chatapi.DeadlineHeader: "abc", key: "key-1"},
			wantCode: apierror.CodeInvalidRequest,
			param:    chatapi.DeadlineHeader,
		},
		{
			name:     "invalid deadline wins over a stream",
			body:     chatBody(aliasEcho, `"stream":true`),
			header:   map[string]string{chatapi.DeadlineHeader: "0", key: "key-1"},
			wantCode: apierror.CodeInvalidRequest,
			param:    chatapi.DeadlineHeader,
		},
		{
			name:     "valid deadline passes to idempotency check",
			body:     chatBody(aliasEcho, ""),
			header:   map[string]string{chatapi.DeadlineHeader: "5000", key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "wins over bad JSON",
			body:     `{"model":`,
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "wins over invalid field",
			body:     chatBody(aliasEcho, `"temperature":"hot"`),
			header:   map[string]string{key: ""},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "wins over unknown model",
			body:     chatBody("no-such-model", ""),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "stream false",
			body:     chatBody(aliasFake, `"stream":false`),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "stream null",
			body:     chatBody(aliasFake, `"stream":null`),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		// A stream body that fails to decode is not a valid stream request.
		{
			name:     "stream with an invalid field",
			body:     chatBody(aliasFake, `"stream":true,"temperature":"hot"`),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "stream with invalid stream_options",
			body:     chatBody(aliasFake, `"stream":true,"stream_options":{"x":1}`),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "stream with malformed JSON",
			body:     `{"model":"fake-chat","stream":true,`,
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeUnsupportedParameter, param: key, message: notAvailable,
		},
		{
			name:     "valid stream",
			body:     chatBody(aliasFake, `"stream":true`),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeInvalidRequest, param: key, message: notWithStream,
		},
		{
			name:     "valid stream with an empty key and include_usage",
			body:     chatBody(aliasEcho, `"stream":true,"stream_options":{"include_usage":true}`),
			header:   map[string]string{key: ""},
			wantCode: apierror.CodeInvalidRequest, param: key, message: notWithStream,
		},
		{
			name:     "valid stream with valid deadline",
			body:     chatBody(aliasEcho, `"stream":true`),
			header:   map[string]string{chatapi.DeadlineHeader: "5000", key: "key-1"},
			wantCode: apierror.CodeInvalidRequest, param: key, message: notWithStream,
		},
		{
			name:     "valid stream wins over unknown model",
			body:     chatBody("no-such-model", `"stream":true`),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeInvalidRequest, param: key, message: notWithStream,
		},
		{
			name:     "valid stream wins over a capability error",
			body:     chatBody(aliasError, `"stream":true,"temperature":0.5`),
			header:   map[string]string{key: "key-1"},
			wantCode: apierror.CodeInvalidRequest, param: key, message: notWithStream,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, setup{stream: &streamScript{recv: words("x")}})
			rec := e.post(t, tc.body, tc.header)
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, tc.wantCode, tc.param, false)
			if tc.message != "" {
				var b errorBody
				if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
					t.Fatal(err)
				}
				if b.Error.Message != tc.message {
					t.Errorf("message = %q, want %q", b.Error.Message, tc.message)
				}
			}
			if n := len(e.fake.calls()); n != 0 {
				t.Errorf("adapter calls = %d, want 0", n)
			}
			e.noEvents(t)
		})
	}
}

// Without auth.Middleware there is no principal: the handler refuses instead of
// recording usage for nobody.
func TestWithoutPrincipal(t *testing.T) {
	e := newEnv(t, setup{})
	usage := &usageRecorder{t: t}
	cat := catalog.Catalog{Models: []catalog.Entry{{
		Alias: aliasFake, Provider: catalog.ProviderOllama, ProviderModel: fakeModel,
	}}}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{catalog.ProviderOllama: e.fake})
	if err != nil {
		t.Fatal(err)
	}
	obs := &attemptObserver{}
	h := requestid.Middleware(chatapi.New(routing.New(cat, reg, config.DefaultRoutingThresholdChars),
		usage, obs, time.Second, slog.New(slog.DiscardHandler)))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
		strings.NewReader(chatBody(aliasFake, "")))
	req.Header.Set(requestid.Header, reqID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantError(t, rec, http.StatusUnauthorized, apierror.TypeAuthentication, apierror.CodeUnauthenticated, "", false)
	if n := len(e.fake.calls()); n != 0 {
		t.Errorf("adapter calls = %d, want 0", n)
	}
	if events, _ := usage.recorded(); len(events) != 0 {
		t.Errorf("usage events = %+v, want none", events)
	}
	if audits, blocked := usage.recordedAudits(); len(audits) != 0 || len(blocked) != 0 {
		t.Errorf("audit events = %+v, blocked %+v; want none", audits, blocked)
	}
	if got := obs.attemptCalls(); len(got) != 0 {
		t.Errorf("ObserveAttempt calls = %+v, want none", got)
	}
}

// The budget counts from chatapi.Arrival, which runs before auth, so a slow key lookup
// uses it up. Nothing was sent, so the timeout is retryable.
func TestBudgetCoversKeyLookup(t *testing.T) {
	cases := map[string]struct {
		budget, lookup time.Duration
		arrival        bool
		wantStatus     int
		wantDeadline   time.Duration // from the start of the request; 0 for no call
	}{
		"lookup longer than the budget": {
			budget: 100 * time.Millisecond, lookup: 150 * time.Millisecond, arrival: true,
			wantStatus: http.StatusGatewayTimeout,
		},
		"lookup within the budget": {
			budget: 150 * time.Millisecond, lookup: 100 * time.Millisecond, arrival: true,
			wantStatus: http.StatusOK, wantDeadline: 150 * time.Millisecond,
		},
		// Without Arrival the handler counts from its own entry, after the lookup.
		"no Arrival falls back to handler entry": {
			budget: 100 * time.Millisecond, lookup: 150 * time.Millisecond,
			wantStatus: http.StatusOK, wantDeadline: 250 * time.Millisecond,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{lookupDelay: tc.lookup, arrival: tc.arrival})
				start := time.Now()
				rec := e.post(t, chatBody(aliasFake, ""),
					map[string]string{chatapi.DeadlineHeader: strconv.Itoa(int(tc.budget.Milliseconds()))})
				if tc.wantStatus != http.StatusOK {
					wantError(t, rec, tc.wantStatus, apierror.TypeTimeout, apierror.CodeTimeout, "", true)
					if n := len(e.fake.calls()); n != 0 {
						t.Errorf("adapter calls = %d, want 0", n)
					}
					e.noEvents(t)
					return
				}
				wantCompletion(t, rec)
				if d := e.fake.deadline(t); !d.Equal(start.Add(tc.wantDeadline)) {
					t.Errorf("deadline = start + %v, want start + %v", d.Sub(start), tc.wantDeadline)
				}
			})
		})
	}
}

// deadlineWriter is a ResponseWriter with write-deadline support, as http.Server's is.
// It records each deadline and how many were set before the reply started.
type deadlineWriter struct {
	header          http.Header
	sent            http.Header // header at the first WriteHeader, as the client sees it
	status          int
	body            strings.Builder
	deadlines       []time.Time
	deadlinesAtSend int // deadlines set before the first WriteHeader or Write; -1 before it
	flushed         bool
}

func newDeadlineWriter() *deadlineWriter {
	return &deadlineWriter{header: http.Header{}, deadlinesAtSend: -1}
}

func (w *deadlineWriter) Header() http.Header { return w.header }

func (w *deadlineWriter) WriteHeader(code int) {
	if w.deadlinesAtSend < 0 {
		w.deadlinesAtSend = len(w.deadlines)
		w.status = code
		w.sent = w.header.Clone()
	}
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}

func (w *deadlineWriter) SetWriteDeadline(d time.Time) error {
	w.deadlines = append(w.deadlines, d)
	return nil
}

func (w *deadlineWriter) Flush() { w.flushed = true }

// A reply after the provider call gets a write deadline of now + 2s before its first
// byte, so a client that stops reading cannot hold the handler (and the usage row).
func TestReplyWriteDeadline(t *testing.T) {
	cases := map[string]struct {
		alias      string
		fn         func(context.Context, provider.ChatRequest) (provider.ChatResult, error)
		wantStatus int
	}{
		"success":              {alias: aliasEcho, wantStatus: http.StatusOK},
		"provider unavailable": {alias: aliasError, wantStatus: http.StatusServiceUnavailable},
		"provider 400": {
			alias: aliasFake, wantStatus: http.StatusBadGateway,
			fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
				return provider.ChatResult{}, &provider.Error{Class: provider.ClassProviderError, Status: 400, Provider: "fake"}
			},
		},
		"deadline exceeded": {alias: aliasFake, fn: waitForContext, wantStatus: http.StatusGatewayTimeout},
		"rate limited":      {alias: aliasFake, fn: rateLimited, wantStatus: http.StatusTooManyRequests},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, setup{fn: tc.fn, arrival: true})
				w := newDeadlineWriter()
				e.h.ServeHTTP(w, chatRequest(t.Context(), chatBody(tc.alias, ""),
					map[string]string{chatapi.DeadlineHeader: "50"}))
				if w.status != tc.wantStatus || w.body.Len() == 0 || !w.flushed {
					t.Fatalf("status %d, body %q, flushed %v; want %d with a flushed body",
						w.status, w.body.String(), w.flushed, tc.wantStatus)
				}
				if cl := w.sent.Get("Content-Length"); cl != strconv.Itoa(w.body.Len()) {
					t.Errorf("Content-Length = %q, want the body length %d", cl, w.body.Len())
				}
				if w.deadlinesAtSend != 1 || len(w.deadlines) != 1 {
					t.Fatalf("deadlines %v, %d before the reply; want one, set before it", w.deadlines, w.deadlinesAtSend)
				}
				// The fake clock stands still except while the adapter waits, so the reply
				// starts right at the end of the call.
				want := time.Now().Add(2 * time.Second)
				if !w.deadlines[0].Equal(want) {
					t.Errorf("write deadline = now + %v, want now + 2s", time.Until(w.deadlines[0]))
				}
				if n := len(e.events(t)); n != 1 {
					t.Errorf("usage events = %d, want 1", n)
				}
			})
		})
	}
}
