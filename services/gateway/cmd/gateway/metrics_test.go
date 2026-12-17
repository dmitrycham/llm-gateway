package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/chatapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/metrics"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider/mock"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/routing"
)

// metricsEnv is the production wiring of both listeners around one metrics.Metrics,
// with the mock provider and an in-memory key store.
type metricsEnv struct {
	public, internal http.Handler
	key              string
}

func newMetricsEnv(t *testing.T) metricsEnv {
	t.Helper()
	cat, err := catalog.Load(catalog.ProviderMock, "")
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.NewRegistry(cat, map[string]provider.ChatProvider{catalog.ProviderMock: mock.New(0)})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	key, _, hash := apikey.Generate()
	m := metrics.New()
	return metricsEnv{
		public: publicHandler(fakeKeys{hash: hash}, chatapi.New(routing.New(cat, reg, config.DefaultRoutingThresholdChars),
			nopUsage{}, m, 10*time.Second, logger), m, logger),
		internal: internalHandler(func(context.Context) bool { return true }, m, func() bool { return false }),
		key:      key,
	}
}

// do sends one request to h; key "" sends none.
func do(t *testing.T, h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// scrapeLines reads /metrics from the internal listener and returns its sample lines.
func (e metricsEnv) scrapeLines(t *testing.T) []string {
	t.Helper()
	rec := do(t, e.internal, http.MethodGet, "/metrics", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("internal /metrics status = %d; body %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("internal /metrics Content-Type = %q, want the text format", ct)
	}
	return strings.Split(rec.Body.String(), "\n")
}

// wantSample checks that the scrape has the sample line series with value.
func wantSample(t *testing.T, lines []string, series, value string) {
	t.Helper()
	for _, l := range lines {
		if l == series+" "+value {
			return
		}
	}
	var have []string
	name, _, _ := strings.Cut(series, "{")
	for _, l := range lines {
		if strings.HasPrefix(l, name) {
			have = append(have, l)
		}
	}
	t.Errorf("/metrics lacks %s %s; have:\n%s", series, value, strings.Join(have, "\n"))
}

// A chat request through the public listener shows up on the internal /metrics: the
// request by route, status and stream flag, and the provider attempt by model alias.
func TestMetricsEndToEnd(t *testing.T) {
	e := newMetricsEnv(t)
	plain := `{"model":"default-chat","messages":[{"role":"user","content":"hi"}]}`
	stream := `{"model":"default-chat","messages":[{"role":"user","content":"hi"}],"stream":true}`
	if rec := do(t, e.public, http.MethodPost, "/v1/chat/completions", e.key, plain); rec.Code != http.StatusOK {
		t.Fatalf("chat status = %d; body %s", rec.Code, rec.Body)
	}
	if rec := do(t, e.public, http.MethodPost, "/v1/chat/completions", e.key, stream); rec.Code != http.StatusOK {
		t.Fatalf("stream status = %d; body %s", rec.Code, rec.Body)
	}
	// Every request is counted, including a 401 and a 404.
	if rec := do(t, e.public, http.MethodPost, "/v1/chat/completions", "", plain); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-key status = %d", rec.Code)
	}
	if rec := do(t, e.public, http.MethodGet, "/v1/models", e.key, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route status = %d", rec.Code)
	}
	if rec := do(t, e.public, http.MethodPost, "/v1/chat/completions", e.key,
		`{"model":"mock-error","messages":[{"role":"user","content":"hi"}]}`); rec.Code == http.StatusOK {
		t.Fatalf("mock-error status = 200; body %s", rec.Body)
	}

	lines := e.scrapeLines(t)
	const route = `route="POST /v1/chat/completions"`
	wantSample(t, lines, `gateway_http_requests_total{`+route+`,status="200",stream="false"}`, "1")
	wantSample(t, lines, `gateway_http_requests_total{`+route+`,status="200",stream="true"}`, "1")
	wantSample(t, lines, `gateway_http_requests_total{`+route+`,status="401",stream="false"}`, "1")
	wantSample(t, lines, `gateway_http_requests_total{route="unmatched",status="404",stream="false"}`, "1")
	wantSample(t, lines, `gateway_http_request_duration_seconds_count{`+route+`,stream="true"}`, "1")
	wantSample(t, lines, `gateway_http_requests_in_flight`, "0")
	wantSample(t, lines, `gateway_upstream_attempts_total{adapter="mock",model="default-chat",result="success"}`, "2")
	wantSample(t, lines,
		`gateway_upstream_attempt_duration_seconds_count{adapter="mock",model="default-chat",result="success"}`, "2")
	wantSample(t, lines, `gateway_stream_time_to_first_chunk_seconds_count{adapter="mock",model="default-chat"}`, "1")

	var failed bool
	for _, l := range lines {
		if strings.HasPrefix(l, `gateway_upstream_attempts_total{adapter="mock",model="mock-error",result="`) &&
			!strings.Contains(l, `result="success"`) && strings.HasSuffix(l, " 1") {
			failed = true
		}
	}
	if !failed {
		t.Error("/metrics lacks the failed mock-error attempt with its error code")
	}
	// No label carries the key, the request path or other client input.
	for _, l := range lines {
		if strings.Contains(l, e.key) || strings.Contains(l, "/v1/models") {
			t.Errorf("/metrics line leaks client input: %s", l)
		}
	}
}

// /metrics is internal only (ADR-011): on the public listener it is an unknown route
// behind auth, and the internal listener still serves the probes.
func TestMetricsOnlyInternal(t *testing.T) {
	e := newMetricsEnv(t)
	cases := map[string]struct {
		public     bool // the public listener; else the internal one
		path, key  string
		wantStatus int
		wantBody   string // a substring of the body; "" skips the check
	}{
		"public /metrics with a key":    {public: true, path: "/metrics", key: e.key, wantStatus: http.StatusNotFound},
		"public /metrics without a key": {public: true, path: "/metrics", wantStatus: http.StatusUnauthorized},
		"internal /metrics": {
			path: "/metrics", wantStatus: http.StatusOK, wantBody: "gateway_http_requests_in_flight",
		},
		"internal live probe":   {path: "/internal/health/live", wantStatus: http.StatusOK},
		"internal ready probe":  {path: "/internal/health/ready", wantStatus: http.StatusOK},
		"internal unknown path": {path: "/nope", wantStatus: http.StatusNotFound},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := e.internal
			if tc.public {
				h = e.public
			}
			rec := do(t, h, http.MethodGet, tc.path, tc.key, "")
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if tc.wantBody != "" && !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body lacks %q:\n%s", tc.wantBody, rec.Body)
			}
			if tc.public && strings.Contains(rec.Body.String(), "gateway_") {
				t.Errorf("public listener served metrics: %s", rec.Body)
			}
		})
	}
}

// A stream request refused for its Idempotency-Key is still counted as a stream: the
// handler marks it right after the body decodes, before the key check. No provider
// call is made, so no attempt is observed.
func TestMetricsIdempotencyKeyStreamLabel(t *testing.T) {
	cases := map[string]struct {
		stream   bool
		wantCode string
		wantMsg  string // a substring of error.message; "" skips the check
	}{
		"stream": {
			stream: true, wantCode: "invalid_request", wantMsg: "not supported with stream=true",
		},
		"not a stream": {stream: false, wantCode: "unsupported_parameter"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newMetricsEnv(t)
			body := fmt.Sprintf(`{"model":"default-chat","messages":[{"role":"user","content":"hi"}],"stream":%t}`, tc.stream)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
				strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+e.key)
			req.Header.Set("Idempotency-Key", "key-1")
			rec := httptest.NewRecorder()
			e.public.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body %s", rec.Code, rec.Body)
			}
			var res struct {
				Error struct {
					Type    string `json:"type"`
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
				t.Fatalf("body %q is not JSON: %v", rec.Body, err)
			}
			if res.Error.Type != "invalid_request_error" || res.Error.Code != tc.wantCode ||
				!strings.Contains(res.Error.Message, tc.wantMsg) {
				t.Errorf("error = %+v, want invalid_request_error / %s with %q", res.Error, tc.wantCode, tc.wantMsg)
			}

			lines := e.scrapeLines(t)
			const route = `route="POST /v1/chat/completions"`
			want := fmt.Sprintf(`gateway_http_requests_total{%s,status="400",stream="%t"}`, route, tc.stream)
			wantSample(t, lines, want, "1")
			other := fmt.Sprintf(`gateway_http_requests_total{%s,status="400",stream="%t"}`, route, !tc.stream)
			for _, l := range lines {
				if strings.HasPrefix(l, other+" ") {
					t.Errorf("request also counted with the other stream flag: %s", l)
				}
				if strings.HasPrefix(l, "gateway_upstream_attempt") || strings.HasPrefix(l, "gateway_stream_time_to_first_chunk") {
					t.Errorf("provider attempt observed for a refused request: %s", l)
				}
			}
		})
	}
}
