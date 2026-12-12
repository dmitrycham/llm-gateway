package internalapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/anthropic/anthropictest"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// claudeKey is a marker: it must never reach a reply or a log line.
const claudeKey = "sk-ant-internal-marker-5b7e"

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

// claudeEntry is the embedded claude catalog entry.
func claudeEntry(t *testing.T) catalog.Entry {
	t.Helper()
	entries, err := catalog.AnthropicEntries()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Alias == "claude" {
			return e
		}
	}
	t.Fatal("the embedded anthropic entries have no claude")
	return catalog.Entry{}
}

// newClaudeChatEnv is the internal chat handler with both operations on the embedded claude
// entry, served by the real anthropic adapter against the mock Claude server.
func newClaudeChatEnv(t *testing.T) (*chatEnv, *anthropictest.Server) {
	t.Helper()
	srv := anthropictest.New()
	l := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = hs.Serve(l) }()
	t.Cleanup(func() { _ = hs.Close() })
	route := provider.Route{
		Entry:   claudeEntry(t),
		Adapter: anthropic.New("http://claude.test", claudeKey, &http.Transport{DialContext: l.dial}),
	}
	e := &chatEnv{rec: &fakeRecorder{}, obs: &fakeObserver{}, logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.h = chatChain(internalapi.NewChat(internalapi.ChatConfig{
		Condense: route, Generate: route, MaxDeadline: 10 * time.Second,
	}, e.rec, e.obs, logger))
	return e, srv
}

// LGW-56: the internal response sends the four counts as Claude reported them, and
// input_tokens excludes the cache tokens (11, not 23 as the public prompt_tokens); the
// usage row stores the same counts.
func TestInternalChatClaude(t *testing.T) {
	for _, op := range []string{"condense", "generate"} {
		t.Run(op, func(t *testing.T) {
			e, srv := newClaudeChatEnv(t)
			rr := serve(e.h, newChatRequest(t.Context(), internalChatBody(op, "")))
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
			}
			var resp map[string]json.RawMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			for field, want := range map[string]string{
				"content":       `"` + anthropictest.AnswerPrefix + `hello there"`,
				"finish_reason": `"stop"`,
				"provider":      `"anthropic"`,
				"model":         `"claude-opus-5-5"`,
				"usage":         `{"input_tokens":11,"output_tokens":13,"cache_write_tokens":5,"cache_read_tokens":7}`,
				"usage_source":  `"provider"`,
			} {
				if got := string(resp[field]); got != want {
					t.Errorf("%s = %s, want %s", field, got, want)
				}
			}
			e.assertAttempt(t, wantAttempt{
				operation: op, entry: claudeEntry(t), locality: catalog.LocalityCloud,
				outcome: store.OutcomeSuccess, sent: internalChatBodyMessages,
				// claude is cloud: redaction applied and found nothing.
				redactions: pii.Counts{},
				usage: provider.Usage{
					InputTokens: anthropictest.InputTokens, OutputTokens: anthropictest.OutputTokens,
					CacheWriteTokens: anthropictest.CacheWriteTokens, CacheReadTokens: anthropictest.CacheReadTokens,
				},
				usageSource: provider.UsageFromProvider,
			})
			// max_output_tokens is required on this route, so it wins over the entry's default.
			req, ok := srv.LastRequest()
			if !ok {
				t.Fatal("Claude got no request")
			}
			body := string(req.Body)
			for _, want := range []string{`"max_tokens":64`, `"model":"claude-opus-5-5"`, `"effort":"medium"`} {
				if !strings.Contains(body, want) {
					t.Errorf("request to Claude = %s, want %s", body, want)
				}
			}
		})
	}
}

// Claude is cloud: personal data reaches it only as placeholders, on the internal route too
// (ADR-016, AC6).
func TestInternalChatClaudeRedaction(t *testing.T) {
	e, srv := newClaudeChatEnv(t)
	body := `{"operation":"generate","max_output_tokens":64,"messages":` + messagesJSON(t, chatPIIMessages) + `}`
	if rr := serve(e.h, newChatRequest(t.Context(), body)); rr.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", rr.Code, rr.Body)
	}
	req, ok := srv.LastRequest()
	if !ok {
		t.Fatal("Claude got no request")
	}
	sent := string(req.Body)
	for _, raw := range []string{"jane.roe@example.com", "Jane.Roe@Example.com", "912 345-67-89"} {
		if strings.Contains(sent, raw) {
			t.Errorf("request to Claude holds %q: %s", raw, sent)
		}
	}
	for _, placeholder := range []string{"[EMAIL_1]", "[PHONE_1]"} {
		if !strings.Contains(sent, placeholder) {
			t.Errorf("request to Claude lacks %s: %s", placeholder, sent)
		}
	}
	attempts := e.rec.all()
	if len(attempts) != 1 {
		t.Fatalf("RecordAttempt calls = %d, want 1", len(attempts))
	}
	if got := attempts[0].usage.PIIRedactions; got[pii.TypeEmail] != 2 || got[pii.TypePhone] != 1 {
		t.Errorf("PIIRedactions = %v, want 2 emails and 1 phone", got)
	}
}

// Claude faults map like any provider's on the internal route (AC2); the row has no counts,
// and neither the reply nor the log holds the key or Claude's own error text.
func TestInternalChatClaudeErrors(t *testing.T) {
	cases := map[string]struct {
		status     int
		typ, code  string
		retryable  bool
		retryAfter string
	}{
		anthropictest.ScenarioStatus429: {
			http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, true, "7",
		},
		anthropictest.ScenarioStatus529: {
			http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, true, "",
		},
		anthropictest.ScenarioStatus500: {
			http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeProviderUnavailable, false, "",
		},
		anthropictest.ScenarioStatus401: {
			http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, false, "",
		},
		anthropictest.ScenarioStatus400: {
			http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, false, "",
		},
		anthropictest.ScenarioToolUse: {
			http.StatusBadGateway, apierror.TypeAPI, apierror.CodeProviderError, false, "",
		},
		anthropictest.ScenarioRefusal: {}, // a mapped stop reason: success
	}
	for scenario, tc := range cases {
		t.Run(scenario, func(t *testing.T) {
			e, srv := newClaudeChatEnv(t)
			body := `{"operation":"condense","max_output_tokens":64,"messages":[{"role":"user","content":"` + scenario + `"}]}`
			sent := []provider.Message{{Role: provider.RoleUser, Content: scenario}}
			rr := serve(e.h, newChatRequest(t.Context(), body))
			if tc.status == 0 {
				if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"finish_reason":"content_filter"`) {
					t.Errorf("status = %d, body %s; want 200 with finish_reason content_filter", rr.Code, rr.Body)
				}
				return
			}
			assertAPIError(t, rr, tc.status, tc.typ, tc.code, tc.retryable, "")
			if got := rr.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			// Claude's error types and messages stay out of the reply. Not "rate_limit_error": it
			// is also the gateway's own error type for a 429.
			for _, leak := range []string{
				claudeKey, anthropictest.RequestID, "overloaded_error", "authentication_error", "exceeded your rate limit",
				"invalid x-api-key",
			} {
				if strings.Contains(rr.Body.String(), leak) {
					t.Errorf("error body holds %q: %s", leak, rr.Body)
				}
			}
			if strings.Contains(e.logs.String(), claudeKey) {
				t.Errorf("the log holds the key:\n%s", e.logs)
			}
			if n := srv.Requests(); n != 1 {
				t.Errorf("requests to Claude = %d, want 1 (no retry)", n)
			}
			e.assertAttempt(t, wantAttempt{
				operation: "condense", entry: claudeEntry(t), locality: catalog.LocalityCloud,
				outcome: store.OutcomeError, errorCode: tc.code, sent: sent, redactions: pii.Counts{},
			})
		})
	}
}
