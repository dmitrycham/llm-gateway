package chatapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The personal data of piiMessages. rawNeedles are substrings of these values that
// must never reach a cloud model, a log line or a refusal body.
const (
	rawEmail = "Jane.Roe@Example.com"
	rawPhone = "+7 912 345-67-89"
	rawCard  = "4111 1111 1111 1111"
	rawIBAN  = "DE89 3704 0044 0532 0130 00"
)

var rawNeedles = []string{
	"Jane.Roe", "jane.roe", "345-67-89", "4111 1111", "3704 0044", "DE89 3704",
	// The values of the boundary cases in TestPIIBlock.
	"4111111111111111", "123-45-67", "123-89",
}

// piiMessages hold one value of every type, the email three times in two spellings and
// once in a name.
var piiMessages = []provider.Message{
	{Role: provider.RoleSystem, Content: "Escalate to " + rawEmail + " if needed."},
	{
		Role: provider.RoleUser, Name: rawEmail,
		Content: "I am jane.roe@example.com, phone " + rawPhone + ", card " + rawCard + ", IBAN " + rawIBAN + ".",
	},
}

// redactedMessages are piiMessages as a cloud model must receive them in redact mode.
var redactedMessages = []provider.Message{
	{Role: provider.RoleSystem, Content: "Escalate to [EMAIL_1] if needed."},
	{Role: provider.RoleUser, Name: "[EMAIL_1]", Content: "I am [EMAIL_1], phone [PHONE_1], card [CARD_1], IBAN [IBAN_1]."},
}

var piiCounts = pii.Counts{pii.TypeEmail: 3, pii.TypePhone: 1, pii.TypeCard: 1, pii.TypeIBAN: 1}

// cleanMessages hold nothing the detectors find, though they look close.
var cleanMessages = []provider.Message{
	{Role: provider.RoleUser, Content: "Order ORD-2026-000123 of 2026-12-05 at 10:30, ticket #123456789012, v1.2.3"},
}

// messagesBody is a chat request to alias with msgs; extra is added to the top level.
func messagesBody(t *testing.T, alias string, msgs []provider.Message, extra string) string {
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
	b, err := json.Marshal(map[string]any{"model": alias, "messages": ms})
	if err != nil {
		t.Fatal(err)
	}
	if extra == "" {
		return string(b)
	}
	return strings.TrimSuffix(string(b), "}") + "," + extra + "}"
}

// noRawValues fails when what holds a raw personal value.
func noRawValues(t *testing.T, where, what string) {
	t.Helper()
	for _, n := range rawNeedles {
		if strings.Contains(what, n) {
			t.Errorf("%s contains the raw value %q:\n%s", where, n, what)
		}
	}
}

// oneCall checks that the fake adapter got exactly one request and returns it.
func (e *env) oneCall(t *testing.T) provider.ChatRequest {
	t.Helper()
	calls := e.fake.calls()
	if len(calls) != 1 {
		t.Fatalf("adapter calls = %d, want 1", len(calls))
	}
	return calls[0]
}

// wantRedactions checks the PIIRedactions of a usage event: nil means it must be nil
// (SQL NULL), and a non-nil want must match exactly, so {} differs from nil.
func wantRedactions(t *testing.T, got, want pii.Counts) {
	t.Helper()
	switch {
	case want == nil && got != nil:
		t.Errorf("PIIRedactions = %v, want nil", got)
	case want != nil && got == nil:
		t.Errorf("PIIRedactions = nil, want %v", want)
	case !maps.Equal(got, want):
		t.Errorf("PIIRedactions = %v, want %v", got, want)
	}
}

// wantAttemptLog checks the pii_redactions field of the one "provider attempt" log line.
func wantAttemptLog(t *testing.T, logs *bytes.Buffer, want pii.Counts) {
	t.Helper()
	recs := attemptLogs(t, bytes.NewBuffer(logs.Bytes()))
	if len(recs) != 1 {
		t.Fatalf("provider attempt logs = %d, want 1", len(recs))
	}
	got, ok := recs[0]["pii_redactions"]
	if want == nil {
		if ok {
			t.Errorf("attempt log pii_redactions = %v, want absent", got)
		}
		return
	}
	m, isMap := got.(map[string]any)
	if !ok || !isMap {
		t.Fatalf("attempt log pii_redactions = %v (present %v), want %v", got, ok, want)
	}
	gotCounts := make(map[string]int, len(m))
	for k, v := range m {
		f, _ := v.(float64)
		gotCounts[k] = int(f)
	}
	if !maps.Equal(gotCounts, map[string]int(want)) {
		t.Errorf("attempt log pii_redactions = %v, want %v", gotCounts, want)
	}
}

// providerFailure is an error a provider returns; its text holds no personal data.
func providerFailure() error {
	return &provider.Error{
		Class: provider.ClassProviderError, Provider: "fake", Status: http.StatusBadRequest,
		Err: errors.New("upstream rejected the request"),
	}
}

// In redact mode a cloud model gets only placeholders, on every path an attempt can
// take; the usage row and the attempt log carry the counts by type, never the values.
func TestPIIRedactFaultInjection(t *testing.T) {
	failNow := func(context.Context) error { return providerFailure() }
	cases := map[string]struct {
		fn        func(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error)
		stream    *streamScript
		extra     string
		status    int
		outcome   string
		errorCode string
	}{
		"plain success": {status: http.StatusOK, outcome: store.OutcomeSuccess},
		"plain provider error": {
			fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
				return provider.ChatResult{}, providerFailure()
			},
			status: http.StatusBadGateway, outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"stream success": {
			stream: &streamScript{recv: words("a", "b"), res: stopped}, extra: `"stream":true`,
			status: http.StatusOK, outcome: store.OutcomeSuccess,
		},
		"stream fails to open": {
			stream: &streamScript{open: failNow}, extra: `"stream":true`,
			status: http.StatusBadGateway, outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"stream fails before the first chunk": {
			stream: &streamScript{recv: wordsThen(failNow)}, extra: `"stream":true`,
			status: http.StatusBadGateway, outcome: store.OutcomeError, errorCode: "provider_error",
		},
		"stream fails after the first chunk": {
			stream: &streamScript{recv: wordsThen(failNow, "a"), res: stopped}, extra: `"stream":true`,
			status: http.StatusOK, outcome: store.OutcomeError, errorCode: "provider_error",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			e := newEnv(t, setup{fn: tc.fn, stream: tc.stream, logs: &logs, piiMode: pii.ModeRedact})
			rec := e.post(t, messagesBody(t, aliasFakeCloud, piiMessages, tc.extra), nil)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.status, rec.Body)
			}

			req := e.oneCall(t)
			if !slices.Equal(req.Messages, redactedMessages) {
				t.Errorf("provider messages = %+v,\nwant %+v", req.Messages, redactedMessages)
			}
			noRawValues(t, "provider request", fmt.Sprintf("%+v", req))
			if req.Model != fakeCloudModel {
				t.Errorf("provider model = %q, want %q", req.Model, fakeCloudModel)
			}

			ev := e.oneEvent(t)
			wantOutcome(t, ev, tc.outcome, tc.errorCode)
			wantRedactions(t, ev.PIIRedactions, piiCounts)
			wantAttemptLog(t, &logs, piiCounts)
			noRawValues(t, "logs", logs.String())
			noRawValues(t, "response", rec.Body.String())
		})
	}
}

// The embedded mock-cloud model echoes the user message, so the answer shows what the
// adapter received: placeholders only.
func TestPIIRedactMockCloud(t *testing.T) {
	for _, extra := range []string{"", `"stream":true`} {
		t.Run("stream="+fmt.Sprint(extra != ""), func(t *testing.T) {
			var logs bytes.Buffer
			e := newEnv(t, setup{logs: &logs, piiMode: pii.ModeRedact})
			rec := e.post(t, messagesBody(t, "mock-cloud", piiMessages, extra), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
			}
			body := rec.Body.String()
			noRawValues(t, "response", body)
			for _, p := range []string{"[EMAIL_1]", "[PHONE_1]", "[CARD_1]", "[IBAN_1]"} {
				if !strings.Contains(body, p) {
					t.Errorf("echo answer lacks %s: %s", p, body)
				}
			}
			wantRedactions(t, e.oneEvent(t).PIIRedactions, piiCounts)
			noRawValues(t, "logs", logs.String())
		})
	}
}

// piiErrorBody is the error body with details.
type piiErrorBody struct {
	Error struct {
		Message string `json:"message"`
		Details struct {
			Types []string `json:"types"`
		} `json:"details"`
	} `json:"error"`
}

// In block mode a request with personal data never reaches a cloud model: 400
// pii_detected with the types found, no adapter call, no usage row, no attempt metric,
// and the values appear in neither the body nor the logs.
func TestPIIBlock(t *testing.T) {
	cases := map[string]struct {
		msgs  []provider.Message
		extra string
		types []string
	}{
		"all types": {msgs: piiMessages, types: []string{"card", "email", "iban", "phone"}},
		"all types, stream": {
			msgs: piiMessages, extra: `"stream":true`, types: []string{"card", "email", "iban", "phone"},
		},
		"email only": {msgs: user1("write to " + rawEmail), types: []string{"email"}},
		"phone only": {msgs: user1("call " + rawPhone), types: []string{"phone"}},
		"card only":  {msgs: user1("card " + rawCard), types: []string{"card"}},
		"iban only":  {msgs: user1("IBAN " + rawIBAN), types: []string{"iban"}},
		// Too many digits for a phone, so the '+' does not hide the card.
		"card right after plus": {msgs: user1("card +4111111111111111"), types: []string{"card"}},
		// A national phone glued to a word is still a phone.
		"phone glued to a word": {msgs: user1("tel(495)123-45-67"), types: []string{"phone"}},
		// "UTC+3" is not a phone, so the card after it is checked on its own.
		"card after a time zone": {msgs: user1("UTC+3 4111111111111111"), types: []string{"card"}},
		// The card takes in the whole phone, so only the card type is reported.
		"phone taken into the card": {msgs: user1("(495) 123-89 4111 1111 1111 1111"), types: []string{"card"}},
		// A card after a short '+' prefix takes the prefix in; only the card is reported.
		"card after +1": {msgs: user1("+1 4111 1111 1111 1111"), types: []string{"card"}},
		"email in name only": {
			msgs:  []provider.Message{{Role: provider.RoleUser, Name: rawEmail, Content: "hello"}},
			types: []string{"email"},
		},
		"in an earlier message": {
			msgs: []provider.Message{
				{Role: provider.RoleUser, Content: "my card is " + rawCard},
				{Role: provider.RoleAssistant, Content: "noted"},
				{Role: provider.RoleUser, Content: "thanks"},
			},
			types: []string{"card"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			e := newEnv(t, setup{logs: &logs, piiMode: pii.ModeBlock, stream: &streamScript{recv: words("a"), res: stopped}})
			rec := e.post(t, messagesBody(t, aliasFakeCloud, tc.msgs, tc.extra), nil)
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodePIIDetected, "messages", false)

			var b piiErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(b.Error.Details.Types, tc.types) {
				t.Errorf("details.types = %q, want %q", b.Error.Details.Types, tc.types)
			}
			for _, typ := range tc.types {
				if !strings.Contains(b.Error.Message, typ) {
					t.Errorf("message %q does not name %s", b.Error.Message, typ)
				}
			}
			if n := len(e.fake.calls()); n != 0 {
				t.Errorf("adapter calls = %d, want 0", n)
			}
			// No usage row, only the audit event of the refusal (LGW-31).
			wantBlockedAudit(t, e.oneBlocked(t), e, aliasFakeCloud)
			if got := e.obs.attemptCalls(); len(got) != 0 {
				t.Errorf("attempts observed = %+v, want none", got)
			}
			if got := attemptLogs(t, bytes.NewBuffer(logs.Bytes())); len(got) != 0 {
				t.Errorf("provider attempt logs = %v, want none", got)
			}
			if !strings.Contains(logs.String(), "request blocked by pii_mode") {
				t.Errorf("no log line for the refusal:\n%s", logs.String())
			}
			noRawValues(t, "response", rec.Body.String())
			noRawValues(t, "logs", logs.String())
		})
	}
}

func user1(s string) []provider.Message {
	return []provider.Message{{Role: provider.RoleUser, Content: s}}
}

// Block mode lets a clean request through unchanged and records that it checked: {}.
func TestPIIBlockClean(t *testing.T) {
	for _, extra := range []string{"", `"stream":true`} {
		t.Run("stream="+fmt.Sprint(extra != ""), func(t *testing.T) {
			var logs bytes.Buffer
			e := newEnv(t, setup{logs: &logs, piiMode: pii.ModeBlock, stream: &streamScript{recv: words("a"), res: stopped}})
			rec := e.post(t, messagesBody(t, aliasFakeCloud, cleanMessages, extra), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
			}
			if req := e.oneCall(t); !slices.Equal(req.Messages, cleanMessages) {
				t.Errorf("provider messages = %+v, want %+v unchanged", req.Messages, cleanMessages)
			}
			ev := e.oneEvent(t)
			wantOutcome(t, ev, store.OutcomeSuccess, "")
			wantRedactions(t, ev.PIIRedactions, pii.Counts{})
			wantAttemptLog(t, &logs, pii.Counts{})
		})
	}
}

// Redact mode with nothing to redact sends the text unchanged and records {}.
func TestPIIRedactClean(t *testing.T) {
	e := newEnv(t, setup{piiMode: pii.ModeRedact})
	rec := e.post(t, messagesBody(t, aliasFakeCloud, cleanMessages, ""), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
	}
	if req := e.oneCall(t); !slices.Equal(req.Messages, cleanMessages) {
		t.Errorf("provider messages = %+v, want %+v unchanged", req.Messages, cleanMessages)
	}
	wantRedactions(t, e.oneEvent(t).PIIRedactions, pii.Counts{})
}

// The raw text reaches the model when the policy does not apply: mode off on a cloud
// model, or any mode on a local one. The usage row then has no counts (NULL).
func TestPIIPolicyNotApplied(t *testing.T) {
	type tcase struct {
		alias string
		mode  pii.Mode
	}
	cases := map[string]tcase{"cloud, off": {aliasFakeCloud, pii.ModeOff}}
	for _, mode := range []pii.Mode{pii.ModeOff, pii.ModeRedact, pii.ModeBlock, "", "strict"} {
		cases[fmt.Sprintf("local, %q", mode)] = tcase{aliasFake, mode}
	}
	for name, tc := range cases {
		for _, extra := range []string{"", `"stream":true`} {
			t.Run(name+", stream="+fmt.Sprint(extra != ""), func(t *testing.T) {
				var logs bytes.Buffer
				e := newEnv(t, setup{
					logs: &logs, piiMode: tc.mode, rawPIIMode: true, stream: &streamScript{recv: words("a"), res: stopped},
				})
				rec := e.post(t, messagesBody(t, tc.alias, piiMessages, extra), nil)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
				}
				if req := e.oneCall(t); !slices.Equal(req.Messages, piiMessages) {
					t.Errorf("provider messages = %+v,\nwant the raw %+v", req.Messages, piiMessages)
				}
				wantRedactions(t, e.oneEvent(t).PIIRedactions, nil)
				wantAttemptLog(t, &logs, nil)
				wantAuditPIIMode(t, e, tc.mode)
			})
		}
	}
}

// A mode the handler does not know is treated as redact on a cloud model (fail-safe):
// an unexpected value must never send the raw text out.
func TestPIIUnknownModeRedacts(t *testing.T) {
	for _, mode := range []pii.Mode{"", "strict", "OFF", "Block"} {
		t.Run(fmt.Sprintf("%q", mode), func(t *testing.T) {
			e := newEnv(t, setup{piiMode: mode, rawPIIMode: true})
			rec := e.post(t, messagesBody(t, aliasFakeCloud, piiMessages, ""), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body)
			}
			req := e.oneCall(t)
			if !slices.Equal(req.Messages, redactedMessages) {
				t.Errorf("provider messages = %+v,\nwant %+v", req.Messages, redactedMessages)
			}
			noRawValues(t, "provider request", fmt.Sprintf("%+v", req))
			wantRedactions(t, e.oneEvent(t).PIIRedactions, piiCounts)
			wantAuditPIIMode(t, e, mode)
		})
	}
}

// wantAuditPIIMode checks the pii_mode the audit event of a request records for the
// principal's mode: a valid mode as it is, and an unknown or empty one as redact, the
// mode the handler enforces for it, so the table CHECK accepts the row. The fake
// recorder fails the test on any event the CHECKs reject.
func wantAuditPIIMode(t *testing.T, e *env, mode pii.Mode) {
	t.Helper()
	_, a := e.oneRecord(t)
	want := mode
	if _, err := pii.ParseMode(string(mode)); err != nil {
		want = pii.ModeRedact
	}
	if a.PIIMode != want {
		t.Errorf("audit PIIMode = %q, want %q for the principal's %q", a.PIIMode, want, mode)
	}
}

// The policy runs after the model and capability checks, so their errors win over a
// refusal; and before the deadline, so a request that spent its budget on the key
// lookup is still refused for its content rather than timed out.
func TestPIIPolicyOrder(t *testing.T) {
	t.Run("unknown model wins", func(t *testing.T) {
		e := newEnv(t, setup{piiMode: pii.ModeBlock})
		rec := e.post(t, messagesBody(t, "no-such-model", piiMessages, ""), nil)
		wantError(t, rec, http.StatusNotFound, apierror.TypeInvalidRequest, apierror.CodeModelNotFound, "model", false)
		noRawValues(t, "response", rec.Body.String())
	})
	t.Run("capability error wins", func(t *testing.T) {
		e := newEnv(t, setup{piiMode: pii.ModeBlock})
		// fake-cloud declares only name.
		rec := e.post(t, messagesBody(t, aliasFakeCloud, piiMessages, `"temperature":0.5`), nil)
		wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodeUnsupportedParameter,
			"temperature", false)
		if n := len(e.fake.calls()); n != 0 {
			t.Errorf("adapter calls = %d, want 0", n)
		}
		e.noEvents(t)
	})
	t.Run("refusal before the deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, setup{piiMode: pii.ModeBlock, arrival: true, lookupDelay: 100 * time.Millisecond})
			rec := e.post(t, messagesBody(t, aliasFakeCloud, piiMessages, ""), map[string]string{chatapi.DeadlineHeader: "50"})
			wantError(t, rec, http.StatusBadRequest, apierror.TypeInvalidRequest, apierror.CodePIIDetected, "messages", false)
			wantBlockedAudit(t, e.oneBlocked(t), e, aliasFakeCloud)
		})
	})
	t.Run("redact with a spent budget makes no call", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newEnv(t, setup{piiMode: pii.ModeRedact, arrival: true, lookupDelay: 100 * time.Millisecond})
			rec := e.post(t, messagesBody(t, aliasFakeCloud, piiMessages, ""), map[string]string{chatapi.DeadlineHeader: "50"})
			wantError(t, rec, http.StatusGatewayTimeout, apierror.TypeTimeout, apierror.CodeTimeout, "", true)
			if n := len(e.fake.calls()); n != 0 {
				t.Errorf("adapter calls = %d, want 0", n)
			}
			noRawValues(t, "response", rec.Body.String())
		})
	})
}
