// Package metrics holds the gateway's Prometheus metrics (ADR-011). They are served on
// the internal listener only (:8081 /metrics), never on the public :8080.
//
// Every label value is bounded: routes are known ServeMux patterns, models and adapters
// come from the catalog, and results are the usage error codes. No key IDs, request IDs
// or user text ever become a label.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
)

const (
	// RouteUnmatched is the route label of a request that matched no known pattern.
	RouteUnmatched = "unmatched"
	// ResultSuccess is the result label of a successful provider attempt; a failed one
	// carries its usage error code instead.
	ResultSuccess = "success"
	// StatusClientGone is the status label of a request whose client left before any
	// reply was written: net/http would send an implicit 200 that nobody reads, which
	// would count a dropped request as a success. 499 is nginx's "client closed request".
	StatusClientGone = 499
)

var (
	// The gateway's call budget is at most GATEWAY_MAX_DEADLINE (60s by default), and a
	// stream lasts until its last chunk, so the buckets reach 60s.
	durationBuckets = []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 20, 30, 60}
	ttfcBuckets     = []float64{.05, .1, .25, .5, 1, 2, 5, 10, 30, 60}
)

// Metrics holds the gateway metrics and their registry. A private registry keeps tests
// independent of each other and of other packages' global collectors.
type Metrics struct {
	reg             *prometheus.Registry
	requests        *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	inFlight        prometheus.Gauge
	attempts        *prometheus.CounterVec
	attemptDuration *prometheus.HistogramVec
	ttfc            *prometheus.HistogramVec
	breakerState    *prometheus.GaugeVec
	breakerRejects  *prometheus.CounterVec
}

// New registers the gateway metrics and the Go runtime and process collectors.
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_http_requests_total",
			Help: "Requests on the public listener, by route, HTTP status and stream flag.",
		}, []string{"route", "status", "stream"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_http_request_duration_seconds",
			Help:    "Time from arrival until the handler returns on the public listener: the whole reply (a stream until its last chunk) plus the usage insert after it.",
			Buckets: durationBuckets,
		}, []string{"route", "stream"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gateway_http_requests_in_flight",
			Help: "Requests the public listener is serving now.",
		}),
		attempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_upstream_attempts_total",
			Help: "Provider attempts, by model alias, adapter and result (success or the usage error code).",
		}, []string{"model", "adapter", "result"}),
		attemptDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_upstream_attempt_duration_seconds",
			Help:    "Duration of one provider attempt, by model alias, adapter and result.",
			Buckets: durationBuckets,
		}, []string{"model", "adapter", "result"}),
		ttfc: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "gateway_stream_time_to_first_chunk_seconds",
			Help:    "Time from arrival to the first flushed SSE chunk of a stream, by model alias and adapter.",
			Buckets: ttfcBuckets,
		}, []string{"model", "adapter"}),
		// model is the provider's own model name here, bounded by the catalog and
		// GATEWAY_EMBEDDING_MODEL.
		breakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gateway_circuit_breaker_state",
			Help: "Circuit breaker state by provider and provider model: 0 closed, 1 half-open, 2 open.",
		}, []string{"provider", "model"}),
		breakerRejects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_circuit_breaker_rejections_total",
			Help: "Calls a circuit breaker refused without calling the provider (open, or half-open with its probe in flight), by provider and provider model.",
		}, []string{"provider", "model"}),
	}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests, m.requestDuration, m.inFlight, m.attempts, m.attemptDuration, m.ttfc,
		m.breakerState, m.breakerRejects,
	)
	return m
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// ObserveAttempt counts one provider attempt and its duration.
func (m *Metrics) ObserveAttempt(model, adapter, result string, d time.Duration) {
	m.attempts.WithLabelValues(model, adapter, result).Inc()
	m.attemptDuration.WithLabelValues(model, adapter, result).Observe(d.Seconds())
}

// ObserveTTFC records the time from arrival to the first flushed chunk of a stream.
func (m *Metrics) ObserveTTFC(model, adapter string, d time.Duration) {
	m.ttfc.WithLabelValues(model, adapter).Observe(d.Seconds())
}

// SetBreakerState exports the state of the circuit breaker of a provider model.
func (m *Metrics) SetBreakerState(provider, model string, s retry.State) {
	m.breakerState.WithLabelValues(provider, model).Set(float64(s))
}

// CountBreakerRejection counts a call the circuit breaker refused.
func (m *Metrics) CountBreakerRejection(provider, model string) {
	m.breakerRejects.WithLabelValues(provider, model).Inc()
}

// Routes returns a route-label function for mux that only ever returns one of patterns
// or RouteUnmatched. mux.Handler alone is not enough: for the trailing-slash redirect of
// a CONNECT request it returns the request path as the pattern, which the client controls
// (net/http ServeMux.findHandler).
func Routes(mux *http.ServeMux, patterns ...string) func(*http.Request) string {
	known := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		known[p] = true
	}
	return func(r *http.Request) string {
		if _, p := mux.Handler(r); known[p] {
			return p
		}
		return RouteUnmatched
	}
}

type infoKey struct{}

// requestInfo carries what only the handler learns, such as the stream flag, back to
// Middleware.
type requestInfo struct {
	stream bool
}

// MarkStream labels the current request as a stream. It does nothing when Middleware
// did not run.
func MarkStream(ctx context.Context) {
	if info, ok := ctx.Value(infoKey{}).(*requestInfo); ok {
		info.stream = true
	}
}

// Middleware counts the requests of next by route, status and stream flag, and tracks
// their duration and the number in flight. route must return bounded values (Routes).
func (m *Metrics) Middleware(route func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		m.inFlight.Inc()
		defer m.inFlight.Dec()

		rt := route(r)
		info := &requestInfo{}
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), infoKey{}, info)))

		status := sw.status
		if status == 0 {
			// Nothing written: net/http sends an implicit 200, unless the client is gone.
			status = http.StatusOK
			if r.Context().Err() != nil {
				status = StatusClientGone
			}
		}
		stream := strconv.FormatBool(info.stream)
		m.requests.WithLabelValues(rt, strconv.Itoa(status), stream).Inc()
		m.requestDuration.WithLabelValues(rt, stream).Observe(time.Since(start).Seconds())
	})
}

// statusWriter records the final status of a response. Unwrap lets
// http.NewResponseController reach the real writer, so Flush and SetWriteDeadline keep
// working for the chat handler and its SSE stream.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	// 1xx responses are informational; the final status comes later.
	if w.status == 0 && code >= http.StatusOK {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b) //nolint:wrapcheck // a transparent wrapper
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
