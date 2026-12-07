package chatapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// aliasMockCloud is the embedded mock echo model with locality cloud.
const aliasMockCloud = "mock-cloud"

// testRoute is where an alias of the test catalog goes.
type testRoute struct {
	provider, model, locality string
}

var testRoutes = map[string]testRoute{
	aliasEcho:      {catalog.ProviderMock, mock.ModelEcho, catalog.LocalityLocal},
	aliasMockCloud: {catalog.ProviderMock, mock.ModelEcho, catalog.LocalityCloud},
	aliasError:     {catalog.ProviderMock, mock.ModelError, catalog.LocalityLocal},
	aliasBroken:    {catalog.ProviderMock, mock.ModelBrokenStream, catalog.LocalityLocal},
	aliasFake:      {catalog.ProviderOllama, fakeModel, catalog.LocalityLocal},
	aliasFakeCloud: {catalog.ProviderOllama, fakeCloudModel, catalog.LocalityCloud},
}

// hashOf is the prompt hash as LGW-31 defines it: SHA-256 of the JSON array of
// {role, content, name}, with an empty name left out.
func hashOf(t *testing.T, msgs []provider.Message) []byte {
	t.Helper()
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
		Name    string `json:"name,omitempty"`
	}
	ms := make([]message, len(msgs))
	for i, m := range msgs {
		ms[i] = message{Role: m.Role, Content: m.Content, Name: m.Name}
	}
	b, err := json.Marshal(ms)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return sum[:]
}

// chatBodyMessages are the messages of chatBody.
var chatBodyMessages = []provider.Message{{Role: provider.RoleUser, Content: "hello there"}}

// wantAttemptAudit builds the audit event of a provider attempt of the request to alias.
func wantAttemptAudit(t *testing.T, e *env, alias, outcome, errorCode string, hash []byte) store.AuditEvent {
	t.Helper()
	r, ok := testRoutes[alias]
	if !ok {
		t.Fatalf("no test route for %q", alias)
	}
	return store.AuditEvent{
		WorkspaceID:   e.principal.WorkspaceID,
		ApplicationID: uuid.NullUUID{UUID: e.principal.ApplicationID, Valid: true},
		RequestID:     reqID,
		Operation:     chatapi.Operation,
		ModelAlias:    alias,
		Locality:      r.locality,
		Provider:      r.provider,
		Model:         r.model,
		Attempt:       1,
		PIIMode:       e.principal.PIIMode,
		Outcome:       outcome,
		ErrorCode:     errorCode,
		PromptSHA256:  hash,
	}
}

// wantBlockedAudit checks the audit event of a request to alias that pii_mode=block
// refused: no attempt, no prompt hash, error_code pii_detected.
func wantBlockedAudit(t *testing.T, got store.AuditEvent, e *env, alias string) {
	t.Helper()
	r, ok := testRoutes[alias]
	if !ok {
		t.Fatalf("no test route for %q", alias)
	}
	want := store.AuditEvent{
		WorkspaceID:   e.principal.WorkspaceID,
		ApplicationID: uuid.NullUUID{UUID: e.principal.ApplicationID, Valid: true},
		RequestID:     reqID,
		Operation:     chatapi.Operation,
		ModelAlias:    alias,
		Locality:      r.locality,
		Provider:      r.provider,
		Model:         r.model,
		PIIMode:       e.principal.PIIMode,
		Outcome:       store.OutcomeBlocked,
		ErrorCode:     apierror.CodePIIDetected,
	}
	// DeepEqual also tells a nil PromptSHA256 (SQL NULL) from an empty one.
	if !reflect.DeepEqual(got, want) {
		t.Errorf("blocked audit event = %+v,\nwant %+v", got, want)
	}
}

// auditStrings are the text fields of an audit event. The hash is left out: its raw
// bytes may hold any character.
func auditStrings(a store.AuditEvent) []string {
	return []string{
		a.RequestID, a.Operation, a.ModelAlias, a.Locality, a.Provider, a.Model, string(a.PIIMode), a.Outcome,
		a.ErrorCode,
	}
}

// Every provider attempt is recorded once, with its usage row and audit event in one
// RecordAttempt; the audit event names the alias, the route, the policy and the outcome
// the usage row has. The fake clock makes the deadline case exact.
func TestAuditEventOfAttempt(t *testing.T) {
	cancelsWith := func(err func(ctx context.Context) error) func(cancel context.CancelFunc) setup {
		return func(cancel context.CancelFunc) setup {
			return setup{fn: func(ctx context.Context, _ provider.ChatRequest) (provider.ChatResult, error) {
				cancel()
				<-ctx.Done()
				return provider.ChatResult{}, err(ctx)
			}}
		}
	}
	fixed := func(s setup) func(context.CancelFunc) setup { return func(context.CancelFunc) setup { return s } }
	cases := map[string]struct {
		setup     func(cancel context.CancelFunc) setup
		alias     string
		extra     string
		outcome   string
		errorCode string
	}{
		"plain success, mock": {
			setup: fixed(setup{piiMode: pii.ModeRedact}), alias: aliasEcho, outcome: store.OutcomeSuccess,
		},
		"plain success, fake": {
			setup: fixed(setup{piiMode: pii.ModeOff}), alias: aliasFake, outcome: store.OutcomeSuccess,
		},
		"plain success, cloud with mode off": {
			setup: fixed(setup{piiMode: pii.ModeOff}), alias: aliasFakeCloud, outcome: store.OutcomeSuccess,
		},
		"plain success, cloud with redact and nothing found": {
			setup: fixed(setup{piiMode: pii.ModeRedact}), alias: aliasMockCloud, outcome: store.OutcomeSuccess,
		},
		"plain provider error": {
			setup: fixed(setup{piiMode: pii.ModeBlock, fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
				return provider.ChatResult{}, providerFailure()
			}}),
			alias: aliasFake, outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"plain provider unavailable": {
			setup: fixed(setup{piiMode: pii.ModeRedact}), alias: aliasError,
			outcome: store.OutcomeError, errorCode: "provider_unavailable",
		},
		"plain rate limited": {
			setup: fixed(setup{piiMode: pii.ModeRedact, fn: rateLimited}), alias: aliasFake,
			outcome: store.OutcomeError, errorCode: "rate_limited",
		},
		"plain deadline": {
			setup: fixed(setup{piiMode: pii.ModeRedact, fn: waitForContext}), alias: aliasFake,
			outcome: store.OutcomeError, errorCode: "timeout",
		},
		"plain client cancel": {
			setup: cancelsWith(func(ctx context.Context) error { return provider.FromContext(ctx, "fake") }),
			alias: aliasFake, outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"plain provider error racing a client cancel": {
			setup: cancelsWith(func(context.Context) error { return providerFailure() }),
			alias: aliasFake, outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"stream success, mock": {
			setup: fixed(setup{piiMode: pii.ModeRedact}), alias: aliasEcho, extra: streamWithUsage,
			outcome: store.OutcomeSuccess,
		},
		"stream success, fake": {
			setup: fixed(setup{piiMode: pii.ModeOff, stream: &streamScript{recv: words("a", "b"), res: stopped}}),
			alias: aliasFake, extra: `"stream":true`, outcome: store.OutcomeSuccess,
		},
		"stream broken after the first chunk": {
			setup: fixed(setup{piiMode: pii.ModeRedact}), alias: aliasBroken, extra: `"stream":true`,
			outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"stream fails to open": {
			setup: fixed(setup{piiMode: pii.ModeRedact}), alias: aliasError, extra: `"stream":true`,
			outcome: store.OutcomeError, errorCode: "provider_unavailable",
		},
		"stream fails before the first chunk": {
			setup: fixed(setup{piiMode: pii.ModeRedact, stream: &streamScript{recv: wordsThen(func(ctx context.Context) error {
				return provider.Broken(ctx, "fake", errors.New("reset"))
			})}}),
			alias: aliasFake, extra: `"stream":true`, outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"stream deadline before the first chunk": {
			setup: fixed(setup{piiMode: pii.ModeRedact, stream: &streamScript{recv: wordsThen(func(ctx context.Context) error {
				<-ctx.Done()
				return provider.Broken(ctx, "fake", nil)
			})}}),
			alias: aliasFake, extra: `"stream":true`, outcome: store.OutcomeError, errorCode: "timeout",
		},
		"stream client cancel before the first chunk": {
			setup: func(cancel context.CancelFunc) setup {
				return setup{piiMode: pii.ModeRedact, stream: &streamScript{recv: wordsThen(func(ctx context.Context) error {
					cancel()
					<-ctx.Done()
					return provider.Broken(ctx, "fake", ctx.Err())
				})}}
			},
			alias: aliasFake, extra: `"stream":true`, outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
		"stream client cancel after the first chunk": {
			setup: func(cancel context.CancelFunc) setup {
				return setup{piiMode: pii.ModeRedact, stream: &streamScript{res: stopped, recv: wordsThen(func(ctx context.Context) error {
					cancel()
					<-ctx.Done()
					return provider.Broken(ctx, "fake", ctx.Err())
				}, "a")}}
			},
			alias: aliasFake, extra: `"stream":true`, outcome: store.OutcomeCancelled, errorCode: "cancelled",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				e := newEnv(t, tc.setup(cancel))
				e.postCtx(ctx, t, chatBody(tc.alias, tc.extra), map[string]string{chatapi.DeadlineHeader: "50"})

				u, a := e.oneRecord(t)
				wantOutcome(t, u, tc.outcome, tc.errorCode)
				want := wantAttemptAudit(t, e, tc.alias, tc.outcome, tc.errorCode, hashOf(t, chatBodyMessages))
				if !reflect.DeepEqual(a, want) {
					t.Errorf("audit event = %+v,\nwant %+v", a, want)
				}
				// The hash is of what the adapter got, where the test can see it.
				if calls := e.fake.calls(); len(calls) == 1 && !bytes.Equal(a.PromptSHA256, hashOf(t, calls[0].Messages)) {
					t.Errorf("PromptSHA256 = %x, want the hash of the adapter's messages %+v", a.PromptSHA256, calls[0].Messages)
				}
			})
		})
	}
}

// In block mode a request with personal data for a cloud model is refused: one audit
// event (blocked, pii_detected, no attempt, no hash) after the 400 is written, and no
// usage row. The event holds none of the personal data.
func TestAuditEventBlocked(t *testing.T) {
	for _, alias := range []string{aliasMockCloud, aliasFakeCloud} {
		for _, extra := range []string{"", `"stream":true`} {
			t.Run(fmt.Sprintf("%s, stream=%v", alias, extra != ""), func(t *testing.T) {
				e := newEnv(t, setup{piiMode: pii.ModeBlock, stream: &streamScript{recv: words("a"), res: stopped}})
				rec := e.post(t, messagesBody(t, alias, piiMessages, extra), nil)
				wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodePIIDetected, "messages", false)

				a := e.oneBlocked(t)
				wantBlockedAudit(t, a, e, alias)
				if a.Attempt != 0 || a.PromptSHA256 != nil {
					t.Errorf("Attempt %d, PromptSHA256 %x; want 0 and nil", a.Attempt, a.PromptSHA256)
				}
				noRawValues(t, "audit event", fmt.Sprintf("%+v", auditStrings(a)))
				// Written and flushed before the insert, so a slow insert cannot delay it.
				want := reply{status: http.StatusBadRequest, bodyLen: rec.Body.Len(), flushed: true}
				if got := e.usage.repliesAtBlockedInsert(); len(got) != 1 || got[0] != want {
					t.Errorf("reply at the audit insert = %+v, want the complete, flushed 400 %+v", got, want)
				}
				if n := len(e.fake.calls()); n != 0 {
					t.Errorf("adapter calls = %d, want 0", n)
				}
			})
		}
	}
}

// A request that never reaches the provider, and is not a policy refusal, leaves no
// audit event and no usage row.
func TestNoAuditEventWithoutAttempt(t *testing.T) {
	cases := map[string]struct {
		s      setup
		body   string
		header map[string]string
		status int
	}{
		"invalid JSON":           {body: `{"model":`, status: http.StatusBadRequest},
		"no messages":            {body: `{"model":"default-chat","messages":[]}`, status: http.StatusBadRequest},
		"unknown field":          {body: chatBody(aliasEcho, `"foo":1`), status: http.StatusBadRequest},
		"invalid deadline":       {body: chatBody(aliasEcho, ""), header: map[string]string{chatapi.DeadlineHeader: "0"}, status: http.StatusBadRequest},
		"idempotency key":        {body: chatBody(aliasEcho, ""), header: map[string]string{"Idempotency-Key": "k"}, status: http.StatusBadRequest},
		"unknown model":          {body: chatBody("gpt-nonexistent", ""), status: http.StatusNotFound},
		"capability error":       {body: chatBody(aliasBare, `"temperature":0.5`), status: http.StatusBadRequest},
		"capability error, name": {body: `{"model":"mock-error","messages":[{"role":"user","content":"x","name":"bob"}]}`, status: http.StatusBadRequest},
		// A block-mode application with personal data: the model and capability errors
		// win over the refusal, so it is not audited as blocked either.
		"block mode, unknown model": {
			s: setup{piiMode: pii.ModeBlock}, body: `{"model":"no-such","messages":[{"role":"user","content":"` + rawEmail + `"}]}`,
			status: http.StatusNotFound,
		},
		"block mode, capability error": {
			s:      setup{piiMode: pii.ModeBlock},
			body:   `{"model":"fake-cloud","messages":[{"role":"user","content":"` + rawEmail + `"}],"temperature":0.5}`,
			status: http.StatusBadRequest,
		},
		"deadline expired before the call": {
			s:    setup{arrival: true, lookupDelay: 100 * time.Millisecond},
			body: chatBody(aliasFake, ""), header: map[string]string{chatapi.DeadlineHeader: "50"},
			status: http.StatusGatewayTimeout,
		},
		"redact on cloud, deadline expired before the call": {
			s:      setup{piiMode: pii.ModeRedact, arrival: true, lookupDelay: 100 * time.Millisecond},
			body:   `{"model":"mock-cloud","messages":[{"role":"user","content":"` + rawEmail + `"}]}`,
			header: map[string]string{chatapi.DeadlineHeader: "50"}, status: http.StatusGatewayTimeout,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// The fake clock makes the slow key lookup instant and exact.
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t, tc.s)
				if rec := e.post(t, tc.body, tc.header); rec.Code != tc.status {
					t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.status, rec.Body)
				}
				e.noEvents(t)
			})
		})
	}

	// A client that left before the call: no reply, no attempt, no audit event.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	e := newEnv(t, setup{})
	e.postCtx(ctx, t, chatBody(aliasFake, ""), nil)
	e.noEvents(t)
}

// In redact mode the audit event holds no personal data and no message text, and its
// hash is of the redacted messages the cloud model received, not of the raw ones.
func TestAuditEventRedacted(t *testing.T) {
	// The words of the messages around the personal data, which must not reach the event
	// either.
	text := []string{"Escalate", "if needed", "I am", "phone", "card", "IBAN"}
	for _, alias := range []string{aliasMockCloud, aliasFakeCloud} {
		for _, extra := range []string{"", `"stream":true`} {
			t.Run(fmt.Sprintf("%s, stream=%v", alias, extra != ""), func(t *testing.T) {
				e := newEnv(t, setup{piiMode: pii.ModeRedact, stream: &streamScript{recv: words("a"), res: stopped}})
				rec := e.post(t, messagesBody(t, alias, piiMessages, extra), nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
				}

				_, a := e.oneRecord(t)
				want := wantAttemptAudit(t, e, alias, store.OutcomeSuccess, "", hashOf(t, redactedMessages))
				if !reflect.DeepEqual(a, want) {
					t.Errorf("audit event = %+v,\nwant %+v", a, want)
				}
				if bytes.Equal(a.PromptSHA256, hashOf(t, piiMessages)) {
					t.Error("PromptSHA256 is the hash of the raw messages, want the redacted ones")
				}
				if calls := e.fake.calls(); alias == aliasFakeCloud {
					if len(calls) != 1 || !bytes.Equal(a.PromptSHA256, hashOf(t, calls[0].Messages)) {
						t.Errorf("PromptSHA256 = %x, want the hash of the adapter's messages", a.PromptSHA256)
					}
				}
				for _, s := range auditStrings(a) {
					noRawValues(t, "audit event", s)
					for _, w := range append([]string{"@", "[EMAIL_1]"}, text...) {
						if strings.Contains(s, w) {
							t.Errorf("audit event field %q contains message text %q", s, w)
						}
					}
				}
			})
		}
	}
}

// When the policy does not apply (a local model, or mode off on a cloud one) the event
// still records the application's pii_mode, and the hash is of the unchanged messages.
func TestAuditEventPolicyNotApplied(t *testing.T) {
	type tcase struct {
		alias string
		mode  pii.Mode
	}
	cases := map[string]tcase{"cloud, off": {aliasMockCloud, pii.ModeOff}}
	for _, mode := range []pii.Mode{pii.ModeOff, pii.ModeRedact, pii.ModeBlock} {
		cases[fmt.Sprintf("local fake, %s", mode)] = tcase{aliasFake, mode}
		cases[fmt.Sprintf("local mock, %s", mode)] = tcase{aliasEcho, mode}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, setup{piiMode: tc.mode})
			if rec := e.post(t, messagesBody(t, tc.alias, piiMessages, ""), nil); rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
			}
			_, a := e.oneRecord(t)
			want := wantAttemptAudit(t, e, tc.alias, store.OutcomeSuccess, "", hashOf(t, piiMessages))
			if !reflect.DeepEqual(a, want) {
				t.Errorf("audit event = %+v,\nwant %+v", a, want)
			}
			if a.PIIMode != tc.mode {
				t.Errorf("PIIMode = %q, want the application's %q", a.PIIMode, tc.mode)
			}
		})
	}
}

// logsWith returns the log records with message msg.
func logsWith(t *testing.T, logs *bytes.Buffer, msg string) []logRecord {
	t.Helper()
	var out []logRecord
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var r logRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if r["msg"] == msg {
			out = append(out, r)
		}
	}
	return out
}

// wantErrorLog checks that exactly one ERROR record with message msg names the request.
func wantErrorLog(t *testing.T, logs *bytes.Buffer, msg string) {
	t.Helper()
	recs := logsWith(t, logs, msg)
	if len(recs) != 1 {
		t.Fatalf("%q logs = %v, want exactly one; logs:\n%s", msg, recs, logs)
	}
	if r := recs[0]; r["level"] != "ERROR" || r["request_id"] != reqID || r["error"] == nil {
		t.Errorf("log record = %v, want level ERROR with the request_id and the error", r)
	}
}

// A failed RecordAttempt or InsertAuditEvent does not change the reply, which is already
// written; the failure is logged.
func TestAuditRecordFailure(t *testing.T) {
	errDB := errors.New("db down")

	t.Run("RecordAttempt, plain success", func(t *testing.T) {
		var logs bytes.Buffer
		e := newEnv(t, setup{usageErr: errDB, logs: &logs})
		if _, content := wantCompletion(t, e.post(t, chatBody(aliasEcho, ""), nil)); content != "Mock answer: hello there" {
			t.Errorf("content = %q", content)
		}
		e.oneRecord(t)
		wantErrorLog(t, &logs, "usage and audit not recorded")
	})
	t.Run("RecordAttempt, plain provider error", func(t *testing.T) {
		var logs bytes.Buffer
		e := newEnv(t, setup{usageErr: errDB, logs: &logs})
		wantError(t, e.post(t, chatBody(aliasError, ""), nil), http.StatusServiceUnavailable,
			apierror.TypeAPI, apierror.CodeProviderUnavailable, "", true)
		e.oneRecord(t)
		wantErrorLog(t, &logs, "usage and audit not recorded")
	})
	t.Run("RecordAttempt, stream", func(t *testing.T) {
		var logs bytes.Buffer
		e := newEnv(t, setup{usageErr: errDB, logs: &logs})
		rec := e.post(t, chatBody(aliasEcho, `"stream":true`), nil)
		wantFrames(t, recFrames(t, rec, aliasEcho), append(slices.Clone(echoFrames), "[DONE]"))
		e.oneRecord(t)
		wantErrorLog(t, &logs, "usage and audit not recorded")
	})
	t.Run("RecordAttempt, success logs nothing", func(t *testing.T) {
		var logs bytes.Buffer
		e := newEnv(t, setup{logs: &logs})
		wantCompletion(t, e.post(t, chatBody(aliasEcho, ""), nil))
		if got := logsWith(t, &logs, "usage and audit not recorded"); len(got) != 0 {
			t.Errorf("failure logs = %v, want none", got)
		}
	})

	// The refusal body is the same with and without a failed insert.
	blockedBody := func(t *testing.T, auditErr error) (string, *bytes.Buffer) {
		t.Helper()
		var logs bytes.Buffer
		e := newEnv(t, setup{piiMode: pii.ModeBlock, auditErr: auditErr, logs: &logs})
		rec := e.post(t, messagesBody(t, aliasMockCloud, piiMessages, ""), nil)
		wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodePIIDetected, "messages", false)
		e.oneBlocked(t)
		return rec.Body.String(), &logs
	}
	t.Run("InsertAuditEvent, blocked", func(t *testing.T) {
		okBody, okLogs := blockedBody(t, nil)
		if got := logsWith(t, okLogs, "audit event not recorded"); len(got) != 0 {
			t.Errorf("failure logs = %v, want none", got)
		}
		body, logs := blockedBody(t, errDB)
		if body != okBody {
			t.Errorf("body with a failed insert = %s,\nwant the same as without: %s", body, okBody)
		}
		wantErrorLog(t, logs, "audit event not recorded")
		noRawValues(t, "logs", logs.String())
	})
}

// The fake recorder checks every audit event against the CHECKs of migrations 000004 and
// 000005; this pins what it accepts and rejects, so it cannot quietly stop checking. Each
// event goes through the method the handler uses for it: InsertAuditEvent (no usage row)
// for a blocked one, RecordAttempt (with its usage row) for any other.
func TestFakeAuditCheck(t *testing.T) {
	valid := store.AuditEvent{
		ModelAlias: aliasEcho, Locality: catalog.LocalityLocal, Provider: catalog.ProviderMock, Model: mock.ModelEcho,
		Attempt: 1, PIIMode: pii.ModeRedact, Outcome: store.OutcomeSuccess, PromptSHA256: make([]byte, 32),
	}
	blocked := func(a *store.AuditEvent) {
		a.Outcome, a.ErrorCode, a.Attempt, a.PromptSHA256 = store.OutcomeBlocked, apierror.CodePIIDetected, 0, nil
	}
	cases := map[string]struct {
		mutate     func(a *store.AuditEvent)
		violations int
	}{
		"valid success":           {mutate: func(*store.AuditEvent) {}},
		"valid error":             {mutate: func(a *store.AuditEvent) { a.Outcome, a.ErrorCode = store.OutcomeError, "timeout" }},
		"valid cancelled":         {mutate: func(a *store.AuditEvent) { a.Outcome, a.ErrorCode = store.OutcomeCancelled, "cancelled" }},
		"valid blocked":           {mutate: blocked},
		"valid cloud, mode off":   {mutate: func(a *store.AuditEvent) { a.Locality, a.PIIMode = catalog.LocalityCloud, pii.ModeOff }},
		"empty pii_mode":          {mutate: func(a *store.AuditEvent) { a.PIIMode = "" }, violations: 1},
		"unknown pii_mode":        {mutate: func(a *store.AuditEvent) { a.PIIMode = "Redact" }, violations: 1},
		"empty locality":          {mutate: func(a *store.AuditEvent) { a.Locality = "" }, violations: 1},
		"unknown outcome":         {mutate: func(a *store.AuditEvent) { a.Outcome, a.ErrorCode = "timeout", "x" }, violations: 1},
		"success with error code": {mutate: func(a *store.AuditEvent) { a.ErrorCode = "x" }, violations: 1},
		"error without code":      {mutate: func(a *store.AuditEvent) { a.Outcome = store.OutcomeError }, violations: 1},
		"blocked with attempt":    {mutate: func(a *store.AuditEvent) { blocked(a); a.Attempt = 1 }, violations: 1},
		"blocked with hash":       {mutate: func(a *store.AuditEvent) { blocked(a); a.PromptSHA256 = make([]byte, 32) }, violations: 1},
		"blocked with empty hash": {mutate: func(a *store.AuditEvent) { blocked(a); a.PromptSHA256 = []byte{} }, violations: 1},
		"attempt without attempt": {mutate: func(a *store.AuditEvent) { a.Attempt = 0 }, violations: 1},
		"attempt without hash":    {mutate: func(a *store.AuditEvent) { a.PromptSHA256 = nil }, violations: 1},
		"hash of 31 bytes":        {mutate: func(a *store.AuditEvent) { a.PromptSHA256 = make([]byte, 31) }, violations: 1},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := valid
			tc.mutate(&a)
			withUsageRow := a.Outcome != store.OutcomeBlocked
			if violations := auditCheckViolations(a, withUsageRow); len(violations) != tc.violations {
				t.Errorf("violations = %q, want %d", violations, tc.violations)
			}
		})
	}
}

// The usage_event_id CHECK of 000005 in the fake: RecordAttempt, which writes a usage
// row, rejects a blocked event, and InsertAuditEvent, which writes none, rejects every
// other outcome. Each event is otherwise valid, so the one violation is that rule.
func TestFakeAuditCheckUsageRow(t *testing.T) {
	valid := store.AuditEvent{
		ModelAlias: aliasEcho, Locality: catalog.LocalityLocal, Provider: catalog.ProviderMock, Model: mock.ModelEcho,
		Attempt: 1, PIIMode: pii.ModeRedact, Outcome: store.OutcomeSuccess, PromptSHA256: make([]byte, 32),
	}
	events := map[string]func(a *store.AuditEvent){
		store.OutcomeSuccess:   func(*store.AuditEvent) {},
		store.OutcomeError:     func(a *store.AuditEvent) { a.Outcome, a.ErrorCode = store.OutcomeError, "timeout" },
		store.OutcomeCancelled: func(a *store.AuditEvent) { a.Outcome, a.ErrorCode = store.OutcomeCancelled, "cancelled" },
		store.OutcomeBlocked: func(a *store.AuditEvent) {
			a.Outcome, a.ErrorCode, a.Attempt, a.PromptSHA256 = store.OutcomeBlocked, apierror.CodePIIDetected, 0, nil
		},
	}
	cases := map[string]struct {
		outcome      string
		withUsageRow bool
		violations   int
	}{
		"RecordAttempt, success":      {outcome: store.OutcomeSuccess, withUsageRow: true},
		"RecordAttempt, error":        {outcome: store.OutcomeError, withUsageRow: true},
		"RecordAttempt, cancelled":    {outcome: store.OutcomeCancelled, withUsageRow: true},
		"RecordAttempt, blocked":      {outcome: store.OutcomeBlocked, withUsageRow: true, violations: 1},
		"InsertAuditEvent, success":   {outcome: store.OutcomeSuccess, violations: 1},
		"InsertAuditEvent, error":     {outcome: store.OutcomeError, violations: 1},
		"InsertAuditEvent, cancelled": {outcome: store.OutcomeCancelled, violations: 1},
		"InsertAuditEvent, blocked":   {outcome: store.OutcomeBlocked},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a := valid
			events[tc.outcome](&a)
			if violations := auditCheckViolations(a, tc.withUsageRow); len(violations) != tc.violations {
				t.Errorf("violations = %q, want %d", violations, tc.violations)
			}
		})
	}
}
