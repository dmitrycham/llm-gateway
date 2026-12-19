package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const lookupTestToken = "lookup-test-token"

// lookupStore is a GenerationStore that answers every lookup with gen, or "not found" when
// gen is nil, and counts the lookups.
type lookupStore struct {
	gen     *store.Generation
	lookups atomic.Int32
}

func (s *lookupStore) LookupGeneration(context.Context, store.GenerationKey) (store.Generation, error) {
	s.lookups.Add(1)
	if s.gen == nil {
		return store.Generation{}, store.ErrGenerationNotFound
	}
	return *s.gen, nil
}

func (*lookupStore) ClaimGeneration(context.Context, store.GenerationKey, time.Duration,
) (*store.GenerationLease, *store.Generation, error) {
	panic("the lookup route must not claim")
}

func (*lookupStore) FinishGeneration(context.Context, store.GenerationLease, store.GenerationOutcome, *store.AttemptRecord,
) (bool, error) {
	panic("the lookup route must not finish")
}

func lookupRoutes(s *lookupStore) map[string]http.Handler {
	return map[string]http.Handler{
		lookupRoute: internalapi.NewLookup(s, 10*time.Second, slog.New(slog.DiscardHandler)),
	}
}

// getLookup sends one valid lookup; authorization "" sends none.
func getLookup(t *testing.T, h http.Handler, authorization string) *httptest.ResponseRecorder {
	t.Helper()
	const workspaceID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/internal/v1/generations/lookup", http.NoBody)
	req.Header.Set(internalapi.WorkspaceIDHeader, workspaceID)
	req.Header.Set(requestid.Header, "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2b")
	req.Header.Set(internalapi.DeadlineHeader, "5000")
	req.Header.Set(internalapi.IdempotencyKeyHashHeader, strings.Repeat("ab12", 16))
	req.Header.Set(internalapi.IdempotencyRequestHashHeader, strings.Repeat("cd34", 16))
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestLookupRouteNeedsServiceToken(t *testing.T) {
	cases := map[string]struct {
		configured    string
		authorization string
	}{
		"missing token":       {lookupTestToken, ""},
		"wrong token":         {lookupTestToken, "Bearer wrong-token"},
		"no token configured": {"", "Bearer " + lookupTestToken},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := &lookupStore{}
			m := metrics.New()
			h := internalHandlerWithAPI(func(context.Context) bool { return true }, lookupRoutes(s), tc.configured, m,
				func() bool { return false })
			rec := getLookup(t, h, tc.authorization)
			wantErrorCode(t, rec, http.StatusUnauthorized, apierror.CodeUnauthenticated, false)
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want Bearer", got)
			}
			if n := s.lookups.Load(); n != 0 {
				t.Errorf("lookups = %d, want 0 for an unauthenticated request", n)
			}
		})
	}
}

// With the token the request reaches the handler: a missing key is the handler's own 404, a
// stored result its 200.
func TestLookupRouteServesWithToken(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		s := &lookupStore{}
		m := metrics.New()
		h := internalHandlerWithAPI(func(context.Context) bool { return true }, lookupRoutes(s), lookupTestToken, m,
			func() bool { return false })
		wantErrorCode(t, getLookup(t, h, "Bearer "+lookupTestToken), http.StatusNotFound, apierror.CodeNotFound, false)
		if n := s.lookups.Load(); n != 1 {
			t.Errorf("lookups = %d, want 1", n)
		}
	})
	t.Run("stored result", func(t *testing.T) {
		s := &lookupStore{gen: &store.Generation{
			State: store.GenerationCompleted,
			Result: json.RawMessage(`{"content":"stored","finish_reason":"stop","provider":"mock","model":"echo",` +
				`"usage":{"input_tokens":1,"output_tokens":2,"cache_write_tokens":0,"cache_read_tokens":0},"usage_source":"provider"}`),
		}}
		m := metrics.New()
		h := internalHandlerWithAPI(func(context.Context) bool { return true }, lookupRoutes(s), lookupTestToken, m,
			func() bool { return false })
		rec := getLookup(t, h, "Bearer "+lookupTestToken)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"replayed":true`) ||
			!strings.Contains(rec.Body.String(), `"content":"stored"`) {
			t.Errorf("reply = %d %s, want 200 with the replayed result", rec.Code, rec.Body)
		}
	})
}

// Once the public drain has started, a lookup gets a retryable 503 and never reads the store;
// a missing token is still 401.
func TestLookupRouteWhileDraining(t *testing.T) {
	s := &lookupStore{}
	m := metrics.New()
	draining := func() bool { return true }
	h := internalHandlerWithDrain(func(context.Context) bool { return true }, lookupRoutes(s), lookupTestToken, m,
		draining, draining)

	rec := getLookup(t, h, "Bearer "+lookupTestToken)
	wantErrorCode(t, rec, http.StatusServiceUnavailable, apierror.CodeProviderUnavailable, true)
	if got := rec.Header().Get(apierror.ShouldRetryHeader); got != "true" {
		t.Errorf("%s = %q, want true", apierror.ShouldRetryHeader, got)
	}
	wantErrorCode(t, getLookup(t, h, ""), http.StatusUnauthorized, apierror.CodeUnauthenticated, false)
	if n := s.lookups.Load(); n != 0 {
		t.Errorf("lookups = %d, want 0 while draining", n)
	}
}

// The lookup is internal only: the public listener answers 404 whatever the credentials, and
// never reaches the chat handler.
func TestLookupRouteNotOnPublicListener(t *testing.T) {
	key, _, hash := apikey.Generate()
	for name, authorization := range map[string]string{
		"no key":        "",
		"service token": "Bearer " + lookupTestToken,
		"valid api key": "Bearer " + key,
	} {
		t.Run(name, func(t *testing.T) {
			chat := &chatStub{}
			h := publicHandler(fakeKeys{hash: hash}, chat, metrics.New(), slog.New(slog.DiscardHandler))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/internal/v1/generations/lookup", http.NoBody)
			if authorization != "" {
				req.Header.Set("Authorization", authorization)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want 404; body %s", rec.Code, rec.Body)
			}
			if chat.called {
				t.Error("the chat handler was called for the lookup path")
			}
		})
	}
}

// The lookup has its own route label in the metrics, not the unmatched one.
func TestLookupRouteMetricsLabel(t *testing.T) {
	s := &lookupStore{}
	m := metrics.New()
	h := internalHandlerWithAPI(func(context.Context) bool { return true }, lookupRoutes(s), lookupTestToken, m,
		func() bool { return false })
	getLookup(t, h, "Bearer "+lookupTestToken) // 404
	getLookup(t, h, "")                        // 401

	lines := metricsEnv{internal: h}.scrapeLines(t)
	const route = `route="GET /internal/v1/generations/lookup"`
	wantSample(t, lines, `gateway_http_requests_total{`+route+`,status="404",stream="false"}`, "1")
	wantSample(t, lines, `gateway_http_requests_total{`+route+`,status="401",stream="false"}`, "1")
	for _, l := range lines {
		if strings.HasPrefix(l, "gateway_http_requests_total{") && strings.Contains(l, metrics.RouteUnmatched) {
			t.Errorf("the route was counted as unmatched: %s", l)
		}
	}
}
