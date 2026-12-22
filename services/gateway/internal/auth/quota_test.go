package auth_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// fakeTaker answers with respond and records the calls.
type fakeTaker struct {
	calls            int
	keyID            uuid.UUID
	defaultPerMinute int
	respond          func(ctx context.Context) (time.Duration, error)
}

func (f *fakeTaker) TakeKeyRequest(ctx context.Context, keyID uuid.UUID, defaultPerMinute int) (time.Duration, error) {
	f.calls++
	f.keyID, f.defaultPerMinute = keyID, defaultPerMinute
	return f.respond(ctx)
}

func answer(wait time.Duration, err error) *fakeTaker {
	return &fakeTaker{respond: func(context.Context) (time.Duration, error) { return wait, err }}
}

// readRecorder records whether the request body was read.
type readRecorder struct{ read bool }

func (b *readRecorder) Read([]byte) (int, error) {
	b.read = true
	return 0, io.EOF
}

type quotaResult struct {
	rec       *httptest.ResponseRecorder
	nextCalls int
	bodyRead  bool
	logs, key string
	principal store.Principal
}

// serveQuota serves one request through Middleware and Quota, as the gateway wires them.
func serveQuota(ctx context.Context, t *testing.T, taker auth.QuotaTaker) quotaResult {
	t.Helper()
	lookup, key := newFake(t)
	res := quotaResult{key: key, principal: lookup.p, rec: httptest.NewRecorder()}
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		res.nextCalls++
		w.WriteHeader(http.StatusNoContent)
	})
	h := requestid.Middleware(auth.Middleware(lookup, logger)(auth.Quota(taker, 42, logger)(next)))
	body := &readRecorder{}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("Authorization", "Bearer "+key)
	h.ServeHTTP(res.rec, req)
	res.logs, res.bodyRead = logs.String(), body.read
	return res
}

func TestQuotaAllowed(t *testing.T) {
	taker := answer(0, nil)
	res := serveQuota(t.Context(), t, taker)
	if res.nextCalls != 1 || res.rec.Code != http.StatusNoContent {
		t.Fatalf("next ran %d times, status %d; want once and 204", res.nextCalls, res.rec.Code)
	}
	if taker.calls != 1 || taker.keyID != res.principal.KeyID || taker.defaultPerMinute != 42 {
		t.Errorf("TakeKeyRequest calls %d, key %s, default %d; want 1, %s, 42",
			taker.calls, taker.keyID, taker.defaultPerMinute, res.principal.KeyID)
	}
	if got := res.rec.Header().Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q on an allowed request", got)
	}
}

func TestQuotaRefused(t *testing.T) {
	cases := map[string]struct {
		wait      time.Duration
		wantAfter string
	}{
		"a nanosecond":   {time.Nanosecond, "1"},
		"a millisecond":  {time.Millisecond, "1"},
		"one second":     {time.Second, "1"},
		"just above one": {1200 * time.Millisecond, "2"},
		"a whole minute": {time.Minute, "60"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res := serveQuota(t.Context(), t, answer(tc.wait, nil))
			if res.nextCalls != 0 {
				t.Error("next was called")
			}
			if res.bodyRead {
				t.Error("the request body was read")
			}
			assertError(t, res.rec, http.StatusTooManyRequests, apierror.TypeRateLimit, apierror.CodeRateLimited, true)
			if got := res.rec.Header().Get("Retry-After"); got != tc.wantAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.wantAfter)
			}
			if got := res.rec.Header().Get(apierror.ShouldRetryHeader); got != "true" {
				t.Errorf("%s = %q, want true", apierror.ShouldRetryHeader, got)
			}
			if !strings.Contains(res.rec.Body.String(), "request quota of this API key is used up") {
				t.Errorf("body = %s", res.rec.Body)
			}
		})
	}
}

// The refusal is logged once with the IDs, and with neither the key nor its hash.
func TestQuotaRefusalLog(t *testing.T) {
	res := serveQuota(t.Context(), t, answer(time.Second, nil))
	info := records(t, res.logs, "INFO")
	if len(info) != 1 || info[0]["msg"] != "request quota exceeded" {
		t.Fatalf("want one \"request quota exceeded\" record:\n%s", res.logs)
	}
	for field, want := range map[string]string{
		"request_id":     res.rec.Header().Get(requestid.Header),
		"key_id":         res.principal.KeyID.String(),
		"application_id": res.principal.ApplicationID.String(),
	} {
		if info[0][field] != want {
			t.Errorf("%s = %v, want %q", field, info[0][field], want)
		}
	}
	for _, secret := range []string{res.key, fmt.Sprintf("%x", apikey.Hash(res.key))} {
		if strings.Contains(res.logs, secret) || strings.Contains(res.rec.Body.String(), secret) {
			t.Error("the log or the body holds the key or its hash")
		}
	}
}

func TestQuotaRevokedSinceLookup(t *testing.T) {
	res := serveQuota(t.Context(), t, answer(0, fmt.Errorf("wrapped: %w", store.ErrKeyNotFound)))
	if res.nextCalls != 0 {
		t.Error("next was called")
	}
	assertError(t, res.rec, http.StatusUnauthorized, apierror.TypeAuthentication, apierror.CodeUnauthenticated, false)
	if got := res.rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
		t.Errorf("WWW-Authenticate = %q, want Bearer", got)
	}
}

func TestQuotaStoreFailure(t *testing.T) {
	res := serveQuota(t.Context(), t, answer(0, errors.New("dial tcp postgres:5432: connection refused")))
	if res.nextCalls != 0 {
		t.Error("next was called: a failed check must not let the request through")
	}
	assertError(t, res.rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true)
	if strings.Contains(res.rec.Body.String(), "postgres") {
		t.Errorf("body leaks the internal error: %s", res.rec.Body)
	}
	errs := records(t, res.logs, "ERROR")
	if len(errs) != 1 || errs[0]["msg"] != "api key quota check failed" {
		t.Errorf("want one \"api key quota check failed\" record:\n%s", res.logs)
	}
	if strings.Contains(res.logs, res.key) {
		t.Error("logs contain the key")
	}
}

func TestQuotaClientGone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	res := serveQuota(ctx, t, answer(0, context.Canceled))
	if res.nextCalls != 0 || res.rec.Body.Len() != 0 {
		t.Errorf("next ran %d times, body %q; want nothing", res.nextCalls, res.rec.Body)
	}
	if errs := records(t, res.logs, "ERROR"); len(errs) != 0 {
		t.Errorf("ERROR records for a cancelled request:\n%s", res.logs)
	}
	debug := records(t, res.logs, "DEBUG")
	if len(debug) != 1 || debug[0]["msg"] != "api key quota check cancelled" {
		t.Errorf("want one DEBUG \"api key quota check cancelled\" record:\n%s", res.logs)
	}
}

// A hanging check ends after LookupTimeout with a 503; the fake clock makes it exact.
func TestQuotaTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		taker := &fakeTaker{respond: func(ctx context.Context) (time.Duration, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}}
		start := time.Now()
		res := serveQuota(t.Context(), t, taker)
		if d := time.Since(start); d != auth.LookupTimeout {
			t.Errorf("the request ended after %v, want %v", d, auth.LookupTimeout)
		}
		if res.nextCalls != 0 {
			t.Error("next was called")
		}
		assertError(t, res.rec, http.StatusServiceUnavailable, apierror.TypeAPI, apierror.CodeDependencyUnavailable, true)
	})
}

func TestQuotaWithoutPrincipal(t *testing.T) {
	taker := answer(0, nil)
	var logs bytes.Buffer
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("next was called") })
	h := requestid.Middleware(auth.Quota(taker, 60, slog.New(slog.NewJSONHandler(&logs, nil)))(next))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", http.NoBody))
	assertError(t, rec, http.StatusUnauthorized, apierror.TypeAuthentication, apierror.CodeUnauthenticated, false)
	if taker.calls != 0 {
		t.Errorf("TakeKeyRequest called %d times without a principal", taker.calls)
	}
	if len(records(t, logs.String(), "ERROR")) != 1 {
		t.Errorf("want one ERROR record:\n%s", logs.String())
	}
}
