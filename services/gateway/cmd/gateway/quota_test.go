package main

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/auth"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
)

// countingQuota allows the first allow requests and refuses the rest.
type countingQuota struct{ calls, allow int }

func (q *countingQuota) TakeKeyRequest(context.Context, uuid.UUID, int) (time.Duration, error) {
	q.calls++
	if q.calls > q.allow {
		return time.Second, nil
	}
	return 0, nil
}

// The production wiring (LGW-80): only the chat handler is behind the quota, so a 401, 404 or
// 405 takes nothing from it, and a refused request reaches no handler and is counted as 429.
func TestPublicHandlerQuota(t *testing.T) {
	key, _, hash := apikey.Generate()
	logger := slog.New(slog.DiscardHandler)
	m := metrics.New()
	quota := &countingQuota{allow: 1}
	chat := &chatStub{}
	h := publicHandler(fakeKeys{hash: hash}, auth.Quota(quota, 60, logger)(chat), m, logger)
	e := metricsEnv{internal: internalHandler(func(context.Context) bool { return true }, m, func() bool { return false })}

	const chatPath = "/v1/chat/completions"
	// The cases share the quota and run in order.
	for _, tc := range []struct {
		name, method, path, key string
		want, wantCalls         int
	}{
		{"no key", http.MethodPost, chatPath, "", http.StatusUnauthorized, 0},
		{"unknown key", http.MethodPost, chatPath, "lgw_unknown", http.StatusUnauthorized, 0},
		{"unknown route", http.MethodGet, "/v1/models", key, http.StatusNotFound, 0},
		{"wrong method", http.MethodGet, chatPath, key, http.StatusMethodNotAllowed, 0},
		{"internal path", http.MethodPost, "/internal/v1/chat/completions", key, http.StatusNotFound, 0},
		{"within the quota", http.MethodPost, chatPath, key, http.StatusTeapot, 1},
		{"above the quota", http.MethodPost, chatPath, key, http.StatusTooManyRequests, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat.called = false
			rec := do(t, h, tc.method, tc.path, tc.key, `{}`)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d; body %s", rec.Code, tc.want, rec.Body)
			}
			if quota.calls != tc.wantCalls {
				t.Errorf("quota checks so far = %d, want %d", quota.calls, tc.wantCalls)
			}
			if want := tc.want == http.StatusTeapot; chat.called != want {
				t.Errorf("chat handler called = %v, want %v", chat.called, want)
			}
		})
	}
	wantSample(t, e.scrapeLines(t),
		`gateway_http_requests_total{route="POST /v1/chat/completions",status="429",stream="false"}`, "1")
}
