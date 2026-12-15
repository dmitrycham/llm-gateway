package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
)

// LGW-57: the runner built from the config retries, and its breaker reports to /metrics.
func TestNewRetrier(t *testing.T) {
	cfg := config.Config{
		RetryMaxAttempts: 4, RetryBaseDelay: time.Nanosecond, RetryMaxDelay: time.Nanosecond,
		BreakerFailures: 2, BreakerOpenDuration: time.Hour,
	}
	m := metrics.New()
	r := newRetrier(cfg, m, slog.New(slog.DiscardHandler))
	calls := 0
	_, err := r.Run(t.Context(), retry.Key{Provider: "mock", Model: "echo"}, func(retry.Attempt) error {
		calls++
		return provider.FromStatus("mock", http.StatusInternalServerError, "", "boom")
	}, nil)
	if calls != 2 || !errors.Is(err, retry.ErrCircuitOpen) {
		t.Errorf("calls %d, error %v; want the breaker to open after 2", calls, err)
	}
	e := metricsEnv{internal: internalHandler(func(context.Context) bool { return true }, m, func() bool { return false })}
	lines := e.scrapeLines(t)
	wantSample(t, lines, `gateway_circuit_breaker_state{model="echo",provider="mock"}`, "2")
	wantSample(t, lines, `gateway_circuit_breaker_rejections_total{model="echo",provider="mock"}`, "1")
}
