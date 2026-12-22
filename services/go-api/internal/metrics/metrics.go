// Package metrics holds go-api's Prometheus metrics (ADR-011). They are served on the
// internal listener only (:8092 /metrics), never on the public :8090.
//
// Every label value is bounded: a route is a registered chi pattern with its method, or
// RouteUnmatched. No site key, session ID, request ID or client-chosen method ever becomes
// a label.
package metrics

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	// RouteUnmatched is the route label of a request that the router answers with 404 or 405.
	RouteUnmatched = "unmatched"
	// StatusClientGone is the status label of a request that ended before a response started,
	// because the client left or the handler aborted. 499 is nginx's "client closed request";
	// the gateway uses the same value.
	StatusClientGone = 499

	healthPathPrefix = "/health/"
)

// durationBuckets are the gateway's: a question may take GO_API_MESSAGE_DEADLINE, 60s by
// default.
var durationBuckets = []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 20, 30, 60}

// Metrics holds the go-api metrics and their registry. A private registry keeps tests
// independent of each other and of other packages' global collectors.
type Metrics struct {
	reg             *prometheus.Registry
	requests        *prometheus.CounterVec
	requestDuration *prometheus.HistogramVec
	inFlight        prometheus.Gauge
	limiterDegraded prometheus.Gauge
}

// New returns the metrics, registered together with the Go runtime and process collectors.
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "go_api_http_requests_total",
			Help: "Requests on the public listener, by route and HTTP status. Health probes are not counted.",
		}, []string{"route", "status"}),
		requestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "go_api_http_request_duration_seconds",
			Help:    "Time from arrival until the handler returns on the public listener, by route.",
			Buckets: durationBuckets,
		}, []string{"route"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "go_api_http_requests_in_flight",
			Help: "Requests the public listener is serving now, without health probes.",
		}),
		limiterDegraded: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "go_api_rate_limiter_degraded",
			Help: "1 while Redis does not answer and the rate limits are counted in memory, else 0.",
		}),
	}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests, m.requestDuration, m.inFlight, m.limiterDegraded,
	)
	return m
}

// SetRateLimiterDegraded sets go_api_rate_limiter_degraded; it is the hook of ratelimit.Fallback.
func (m *Metrics) SetRateLimiterDegraded(degraded bool) {
	value := 0.0
	if degraded {
		value = 1
	}
	m.limiterDegraded.Set(value)
}

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{Registry: m.reg})
}

// Routes returns a route-label function for router: the method and pattern of the route that
// serves the request, or RouteUnmatched where the router answers 404 or 405.
func Routes(router chi.Routes) func(*http.Request) string {
	return func(r *http.Request) string {
		// The path that chi itself routes by.
		path := r.URL.RawPath
		if path == "" {
			path = r.URL.Path
		}
		rctx := chi.NewRouteContext()
		if !router.Match(rctx, r.Method, path) {
			return RouteUnmatched
		}
		// The method is bounded too: Match is true only for a registered one.
		return r.Method + " " + rctx.RoutePattern()
	}
}

// Middleware counts the requests of next by route and status, and tracks their duration and
// the number in flight. route must return bounded values (Routes). Health probes are not
// counted: Compose polls them every few seconds, and they would hide the real traffic.
func (m *Metrics) Middleware(route func(*http.Request) string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, healthPathPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rt := route(r)
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		completed := false
		m.inFlight.Inc()
		// Deferred without a recover: an aborted request (http.ErrAbortHandler) is counted too,
		// and its panic goes on to net/http.
		defer func() {
			m.inFlight.Dec()
			status := ww.Status()
			if status == 0 {
				// Nothing written: net/http sends an implicit 200, unless nobody gets it.
				status = http.StatusOK
				if !completed || r.Context().Err() != nil {
					status = StatusClientGone
				}
			}
			m.requests.WithLabelValues(rt, strconv.Itoa(status)).Inc()
			m.requestDuration.WithLabelValues(rt).Observe(time.Since(start).Seconds())
		}()
		next.ServeHTTP(ww, r)
		completed = true
	})
}
