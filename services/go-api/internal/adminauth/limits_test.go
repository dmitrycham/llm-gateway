package adminauth_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/logging"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
)

// recorder records the checks of every call and allows, unless the limit name is in refuse.
type recorder struct {
	mu     sync.Mutex
	calls  [][]ratelimit.Check
	refuse map[string]time.Duration
}

func (l *recorder) Allow(_ context.Context, checks ...ratelimit.Check) ratelimit.Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, slices.Clone(checks))
	for _, c := range checks {
		if after, ok := l.refuse[c.Limit.Name]; ok {
			return ratelimit.Decision{Limit: c.Limit.Name, RetryAfter: after}
		}
	}
	return ratelimit.Decision{OK: true}
}

var (
	loginIPLimit      = ratelimit.Limit{Name: "login_ip", Capacity: 20, Per: time.Minute}
	loginAccountLimit = ratelimit.Limit{Name: "login_account", Capacity: 5, Per: time.Minute}
)

// withLimiter is a harness whose handler uses the limiter and the resolver.
func withLimiter(t *testing.T, limiter ratelimit.Limiter, clients *clientip.Resolver) *harness {
	t.Helper()
	h := newHarness(t, "")
	logger := logging.New(h.logs, slog.LevelDebug)
	h.admin = adminauth.New(h.store, limiter, clients, adminauth.Config{SessionTTL: sessionTTL}, logger)
	h.handler = server.NewRouter(logger, h.admin.Routes)
	return h
}

func TestLoginLimitChecks(t *testing.T) {
	limiter := &recorder{}
	h := withLimiter(t, limiter, clientip.New(nil))
	if rep := h.login(strings.ToUpper(testEmail), testPassword); rep.code != http.StatusOK {
		t.Fatalf("got %d %s", rep.code, rep.raw)
	}
	want := [][]ratelimit.Check{
		{{Limit: loginIPLimit, Key: "192.0.2.1"}},
		{{Limit: loginAccountLimit, Key: "192.0.2.1 " + testEmail}},
	}
	if !reflect.DeepEqual(limiter.calls, want) {
		t.Errorf("limiter calls = %+v, want %+v", limiter.calls, want)
	}
}

type unread struct{ t *testing.T }

func (u unread) Read([]byte) (int, error) {
	u.t.Error("the body was read")
	return 0, io.EOF
}

func TestLoginLimitOrder(t *testing.T) {
	t.Run("the IP limit is before the body", func(t *testing.T) {
		limiter := &recorder{refuse: map[string]time.Duration{"login_ip": 2500 * time.Millisecond}}
		h := withLimiter(t, limiter, clientip.New(nil))
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, loginPath, unread{t}))
		if rec.Code != 429 || rec.Header().Get("Retry-After") != "3" || len(limiter.calls) != 1 {
			t.Errorf("got %d %v with %d limiter calls", rec.Code, rec.Header(), len(limiter.calls))
		}
	})
	t.Run("an invalid body does not count against an account", func(t *testing.T) {
		limiter := &recorder{}
		h := withLimiter(t, limiter, clientip.New(nil))
		rep := h.serve(request{method: http.MethodPost, path: loginPath, body: "{"})
		if rep.code != http.StatusBadRequest || len(limiter.calls) != 1 {
			t.Errorf("got %d %s with %d limiter calls", rep.code, rep.raw, len(limiter.calls))
		}
	})
	for _, name := range []string{"login_ip", "login_account"} {
		t.Run(name+" refuses", func(t *testing.T) {
			h := withLimiter(t, &recorder{refuse: map[string]time.Duration{name: time.Second}}, clientip.New(nil))
			wantRateLimited(t, h.login(testEmail, testPassword))
			if h.store.called("AdminByEmail") != 0 || h.store.sessionCount() != 0 {
				t.Error("a limited attempt reached the store")
			}
			logs := h.logs.String()
			if strings.Count(logs, `"msg":"admin login"`) != 1 || !strings.Contains(logs, `"outcome":"rate_limited"`) ||
				!strings.Contains(logs, `"limit":"`+name+`"`) {
				t.Errorf("logs = %s", logs)
			}
			for _, leak := range []string{"192.0.2.1", testEmail} {
				if strings.Contains(logs, leak) {
					t.Errorf("the log holds %q: %s", leak, logs)
				}
			}
		})
	}
}

func TestLoginLimitBehindAProxy(t *testing.T) {
	limiter := &recorder{}
	h := withLimiter(t, limiter, clientip.New([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}))
	h.serve(request{
		method: http.MethodPost, path: loginPath, remoteAddr: "10.0.0.1:1", body: loginBody(testEmail, "wrong"),
		header: http.Header{"X-Forwarded-For": {"1.2.3.4, 203.0.113.5"}},
	})
	if len(limiter.calls) != 2 || limiter.calls[0][0].Key != "203.0.113.5" ||
		limiter.calls[1][0].Key != "203.0.113.5 "+testEmail {
		t.Errorf("limiter calls = %+v", limiter.calls)
	}
}

// Two replicas with one limiter share the limits of an account.
func TestLoginLimitsSharedByReplicas(t *testing.T) {
	limiter := newFullLimiter()
	replicas := []*harness{
		withLimiter(t, limiter, clientip.New(nil)),
		withLimiter(t, limiter, clientip.New(nil)),
	}
	for i := range 5 {
		if rep := replicas[i%2].login(testEmail, "wrong"); rep.code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d %s", i+1, rep.code, rep.raw)
		}
	}
	for _, h := range replicas {
		wantRateLimited(t, h.login(testEmail, testPassword))
	}
}

// Without Redis a replica allows half: 2 attempts for an account and 10 for an IP.
func TestLoginLimitsInMemory(t *testing.T) {
	cases := []struct {
		name, body string
		allowed    int
		status     int
		limit      string
	}{
		{"account", loginBody(testEmail, "wrong"), 2, http.StatusUnauthorized, "login_account"},
		{"IP", "{", 10, http.StatusBadRequest, "login_ip"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := withLimiter(t, ratelimit.NewMemory(100, time.Now), clientip.New(nil))
			in := request{method: http.MethodPost, path: loginPath, body: tc.body}
			for i := range tc.allowed {
				if rep := h.serve(in); rep.code != tc.status {
					t.Fatalf("attempt %d: %d %s", i+1, rep.code, rep.raw)
				}
			}
			wantRateLimited(t, h.serve(in))
			if !strings.Contains(h.logs.String(), `"limit":"`+tc.limit+`"`) {
				t.Errorf("logs = %s", h.logs.String())
			}
		})
	}
}
