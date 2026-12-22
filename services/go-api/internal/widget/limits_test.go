package widget_test

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/widget"
)

// clientIP is the address of httptest requests.
const clientIP = "192.0.2.1"

var (
	sessionMinute  = ratelimit.Limit{Name: "session_minute", Capacity: 5, Per: time.Minute}
	sessionDay     = ratelimit.Limit{Name: "session_day", Capacity: 30, Per: 24 * time.Hour}
	messageSession = ratelimit.Limit{Name: "message_session", Capacity: 10, Per: time.Minute}
	messageIP      = ratelimit.Limit{Name: "message_ip", Capacity: 60, Per: time.Hour}
)

// unread fails the test when the handler reads the body.
type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("the body was read")
	return 0, io.EOF
}

func serveUnread(t *testing.T, handler http.Handler, path string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, unread{t})
	for name, values := range header {
		req.Header[name] = values
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func wantRateLimited(t *testing.T, rep reply, retryAfter string) {
	t.Helper()
	if rep.code != http.StatusTooManyRequests || rep.errorCode() != "rate_limited" ||
		rep.errorObject()["retryable"] != true {
		t.Fatalf("got %d %s, want a retryable 429 rate_limited", rep.code, rep.raw)
	}
	if got := rep.header.Get("Retry-After"); got != retryAfter {
		t.Errorf("Retry-After = %q, want %q", got, retryAfter)
	}
}

func TestCreateSessionLimits(t *testing.T) {
	h := newHarness(t, defaultConfig)
	if rep := do(t.Context(), t, h.handler, http.MethodPost, sessionsPath, nil, ""); rep.code != 201 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	key := clientIP + " " + siteID("demo").String()
	want := [][]ratelimit.Check{{{Limit: sessionMinute, Key: key}, {Limit: sessionDay, Key: key}}}
	if got := h.limiter.recorded(); !reflect.DeepEqual(got, want) {
		t.Errorf("limiter calls = %+v, want %+v", got, want)
	}
}

// Another site has another bucket for the same client.
func TestCreateSessionLimitIsPerSite(t *testing.T) {
	h := newHarness(t, defaultConfig)
	h.store.setOrigins("other")
	do(t.Context(), t, h.handler, http.MethodPost, sessionsPath, nil, "")
	do(t.Context(), t, h.handler, http.MethodPost, "/api/v1/sites/other/sessions", nil, "")
	calls := h.limiter.recorded()
	if len(calls) != 2 || calls[0][0].Key == calls[1][0].Key {
		t.Errorf("limiter calls = %+v, want two keys", calls)
	}
}

func TestCreateSessionRefused(t *testing.T) {
	cases := []struct {
		name, limit string
		after       time.Duration
		header      string
	}{
		{"per minute, rounded up", "session_minute", 11*time.Second + time.Millisecond, "12"},
		{"per day", "session_day", 48 * time.Minute, "2880"},
		{"at least 1", "session_minute", time.Millisecond, "1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.limiter.refuse = map[string]time.Duration{tc.limit: tc.after}
			rec := serveUnread(t, h.handler, sessionsPath, nil)
			if rec.Code != 429 || rec.Header().Get("Retry-After") != tc.header ||
				!strings.Contains(rec.Body.String(), `"code":"rate_limited"`) {
				t.Errorf("got %d %v %s", rec.Code, rec.Header(), rec.Body)
			}
			wantRateLimited(t, do(t.Context(), t, h.handler, http.MethodPost, sessionsPath, nil, "{"), tc.header)
			if len(h.store.created) != 0 {
				t.Error("a refused request created a session")
			}
			logs := h.logs.String()
			if !strings.Contains(logs, `"msg":"rate limited"`) || !strings.Contains(logs, `"limit":"`+tc.limit+`"`) {
				t.Errorf("logs = %s", logs)
			}
			for _, leak := range []string{clientIP, siteID("demo").String() + " "} {
				if strings.Contains(logs, leak) {
					t.Errorf("the log holds %q: %s", leak, logs)
				}
			}
		})
	}
}

// Requests that never reach a limit: random site keys would otherwise fill the limiter.
func TestCreateSessionWithoutLimiterCall(t *testing.T) {
	cases := []struct {
		name, path string
		err        error
		status     int
	}{
		{"unknown site", "/api/v1/sites/nobody/sessions", nil, 404},
		{"invalid site key", "/api/v1/sites/Demo/sessions", nil, 400},
		{"database error", sessionsPath, errors.New("boom"), 503},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.fail["SiteID"] = tc.err
			rec := serveUnread(t, h.handler, tc.path, nil)
			if rec.Code != tc.status {
				t.Errorf("got %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
			if calls := h.limiter.recorded(); len(calls) != 0 {
				t.Errorf("limiter calls = %+v", calls)
			}
			if len(h.store.created) != 0 {
				t.Error("a session was created")
			}
		})
	}
}

// An invalid body counts against the limit too.
func TestCreateSessionLimitBeforeTheBody(t *testing.T) {
	h := newHarness(t, defaultConfig)
	rep := do(t.Context(), t, h.handler, http.MethodPost, sessionsPath, nil, "{")
	if rep.code != 400 || len(h.limiter.recorded()) != 1 {
		t.Errorf("got %d %s with %d limiter calls", rep.code, rep.raw, len(h.limiter.recorded()))
	}
}

func TestAskLimits(t *testing.T) {
	h := newHarness(t, defaultConfig)
	want := []ratelimit.Check{
		{Limit: messageSession, Key: h.session.ID.String()},
		{Limit: messageIP, Key: clientIP},
	}
	for range 2 { // the second is a replay, which counts too
		if rep := h.ask(key, question); rep.code != 200 {
			t.Fatalf("got %d %s", rep.code, rep.raw)
		}
	}
	if got := h.limiter.recorded(); !reflect.DeepEqual(got, [][]ratelimit.Check{want, want}) {
		t.Errorf("limiter calls = %+v, want twice %+v", got, want)
	}
}

func TestAskRefused(t *testing.T) {
	for _, limit := range []string{"message_session", "message_ip"} {
		t.Run(limit, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.limiter.refuse = map[string]time.Duration{limit: 1500 * time.Millisecond}

			// Before the key and the body: both are bad here, and the body is not read.
			rec := serveUnread(t, h.handler, h.messagesPath(), askHeader("bad"))
			if rec.Code != 429 || rec.Header().Get("Retry-After") != "2" {
				t.Errorf("got %d %v %s", rec.Code, rec.Header(), rec.Body)
			}
			wantRateLimited(t, h.ask(key, question), "2")

			if n := len(h.store.snapshot()); n != 0 || h.store.count(h.session.ID) != 0 {
				t.Errorf("%d questions stored, count %d", n, h.store.count(h.session.ID))
			}
			if len(h.ai.requests()) != 0 {
				t.Error("ai-service was called")
			}
			logs := h.logs.String()
			for _, part := range []string{`"msg":"rate limited"`, `"limit":"` + limit + `"`, h.session.ID.String()} {
				if !strings.Contains(logs, part) {
					t.Errorf("logs lack %s: %s", part, logs)
				}
			}
			for _, leak := range []string{clientIP, testToken, "QUESTION-MARKER"} {
				if strings.Contains(logs, leak) {
					t.Errorf("the log holds %q: %s", leak, logs)
				}
			}
		})
	}
}

// A repeated question is refused like a new one, and the stored one stays.
func TestAskReplayRefused(t *testing.T) {
	h := newHarness(t, defaultConfig)
	if rep := h.ask(key, question); rep.code != 200 {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	h.limiter.refuse = map[string]time.Duration{"message_session": time.Second}
	wantRateLimited(t, h.ask(key, question), "1")
	if q := h.only(); q.q.Status != store.StatusCompleted || h.store.count(h.session.ID) != 1 {
		t.Errorf("stored %+v", q.q)
	}
}

// Without a valid session nothing is counted, and the GET routes have no limit.
func TestNoLimiterCall(t *testing.T) {
	h := newHarness(t, defaultConfig)
	h.store.addSession("expired-token", true)
	asked := h.ask(key, question)
	id, _ := asked.body["message_id"].(string)
	before := len(h.limiter.recorded())
	h.limiter.refuse = map[string]time.Duration{"message_session": time.Second, "message_ip": time.Second}

	cases := []struct {
		name, method, path string
		header             http.Header
		status             int
	}{
		{"no token", "POST", h.messagesPath(), nil, 401},
		{"unknown token", "POST", h.messagesPath(), bearer("nope"), 401},
		{"expired token", "POST", h.messagesPath(), bearer("expired-token"), 401},
		{"history", "GET", h.messagesPath(), bearer(testToken), 200},
		{"one question", "GET", h.messagesPath() + "/" + id, bearer(testToken), 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := do(t.Context(), t, h.handler, tc.method, tc.path, tc.header, "")
			if rep.code != tc.status {
				t.Errorf("got %d %s, want %d", rep.code, rep.raw, tc.status)
			}
			if n := len(h.limiter.recorded()); n != before {
				t.Errorf("%d limiter calls, want %d", n, before)
			}
		})
	}
}

// Behind a trusted proxy the limits count by the client of X-Forwarded-For.
func TestLimitsUseTheClientBehindAProxy(t *testing.T) {
	db, limiter := newFakeStore(), &fakeLimiter{}
	logger := slog.New(slog.DiscardHandler)
	clients := clientip.New([]netip.Prefix{netip.MustParsePrefix(clientIP + "/32")})
	router := server.NewRouter(logger,
		widget.New(db, startAI(t, &fakeAI{}), limiter, clients, defaultConfig, logger).Routes)
	header := http.Header{"X-Forwarded-For": {"198.51.100.1, 203.0.113.5"}}
	created := do(t.Context(), t, router, http.MethodPost, sessionsPath, header, "")
	token, _ := created.body["session_token"].(string)
	id, _ := created.body["session_id"].(string)
	header.Set("Authorization", "Bearer "+token)
	header.Set("Idempotency-Key", key)
	do(t.Context(), t, router, http.MethodPost, "/api/v1/sessions/"+id+"/messages", header, messageBody("q"))

	calls := limiter.recorded()
	if len(calls) != 2 {
		t.Fatalf("limiter calls = %+v", calls)
	}
	if got := calls[0][0].Key; got != "203.0.113.5 "+siteID("demo").String() {
		t.Errorf("session key = %q", got)
	}
	if got := calls[1][1].Key; got != "203.0.113.5" {
		t.Errorf("message_ip key = %q", got)
	}
}

// With the real memory limiter the four limits follow the settings, with half of the capacity.
func TestLimitsFromTheSettings(t *testing.T) {
	cfg := defaultConfig
	cfg.SessionsPerMinute, cfg.SessionsPerDay = 100, 4 // 2 a day in memory
	cfg.MessagesPerMinute, cfg.MessagesPerHour = 100, 2
	db, logs := newFakeStore(), &syncBuffer{}
	logger := logging.New(logs, slog.LevelDebug)
	router := server.NewRouter(logger, widget.New(db, startAI(t, &fakeAI{}),
		ratelimit.NewMemory(100, time.Now), clientip.New(nil), cfg, logger).Routes)

	var token, id string
	for i, want := range []int{201, 201, 429} {
		rep := do(t.Context(), t, router, http.MethodPost, sessionsPath, nil, "")
		if rep.code != want {
			t.Fatalf("session %d: %d %s", i+1, rep.code, rep.raw)
		}
		if want == 201 {
			token, _ = rep.body["session_token"].(string)
			id, _ = rep.body["session_id"].(string)
		}
	}
	header := bearer(token)
	header.Set("Idempotency-Key", key)
	for i, want := range []int{200, 429} {
		rep := do(t.Context(), t, router, http.MethodPost, "/api/v1/sessions/"+id+"/messages", header, messageBody("q"))
		if rep.code != want {
			t.Fatalf("question %d: %d %s", i+1, rep.code, rep.raw)
		}
	}
	for _, name := range []string{"session_day", "message_ip"} {
		if !strings.Contains(logs.String(), `"limit":"`+name+`"`) {
			t.Errorf("no refusal by %s: %s", name, logs.String())
		}
	}
}
