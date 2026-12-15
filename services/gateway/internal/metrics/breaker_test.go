package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
)

// LGW-57: the breaker gauge holds the latest state per provider and model, and the counter
// the refusals.
func TestBreakerMetrics(t *testing.T) {
	m := metrics.New()
	m.SetBreakerState("anthropic", "m1", retry.HalfOpen)
	m.SetBreakerState("anthropic", "m1", retry.Open)
	m.SetBreakerState("mock", "echo", retry.Closed)
	m.CountBreakerRejection("anthropic", "m1")
	m.CountBreakerRejection("anthropic", "m1")

	s := scrape(t, m)
	open := map[string]string{"provider": "anthropic", "model": "m1"}
	if got := counter(t, s, "gateway_circuit_breaker_state", open); got != 2 {
		t.Errorf("state = %v, want 2 (open)", got)
	}
	closed := map[string]string{"provider": "mock", "model": "echo"}
	if got := counter(t, s, "gateway_circuit_breaker_state", closed); got != 0 {
		t.Errorf("state = %v, want 0 (closed)", got)
	}
	if got := counter(t, s, "gateway_circuit_breaker_rejections_total", open); got != 2 {
		t.Errorf("rejections = %v, want 2", got)
	}
}

// The help text tells an operator what the series mean: the gauge names its three values, and
// the counter covers both refusals while open and refusals while half-open with a probe out
// (the gauge shows 1 then, not 2).
func TestBreakerMetricHelp(t *testing.T) {
	m := metrics.New()
	// A vector with no series prints no HELP line, so record one sample of each first.
	m.SetBreakerState("anthropic", "m1", retry.Open)
	m.CountBreakerRejection("anthropic", "m1")
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	help := map[string]string{}
	for line := range strings.Lines(rec.Body.String()) {
		if rest, ok := strings.CutPrefix(line, "# HELP "); ok {
			name, text, _ := strings.Cut(rest, " ")
			help[name] = strings.TrimSpace(text)
		}
	}
	cases := map[string][]string{
		"gateway_circuit_breaker_state":            {"closed", "half-open", "open"},
		"gateway_circuit_breaker_rejections_total": {"open", "half-open", "probe"},
	}
	for name, words := range cases {
		text, ok := help[name]
		if !ok {
			t.Errorf("%s has no HELP line", name)
			continue
		}
		for _, w := range words {
			if !strings.Contains(text, w) {
				t.Errorf("HELP of %s = %q, want it to mention %q", name, text, w)
			}
		}
	}
}
