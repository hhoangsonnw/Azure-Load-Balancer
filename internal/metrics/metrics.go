// Package metrics exports the proxy's Prometheus metrics and records which
// backend each request was given to.
package metrics

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/health"
	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/router"
)

// Path is served by the proxy itself, so no route may use it.
const Path = "/metrics"

const (
	backendValue = "cloudadapt.backend" // request path value carrying the assigned backend
	none         = "none"
)

var stateValues = map[health.State]float64{health.Unhealthy: 0, health.Recovering: 1, health.Healthy: 2}

type Metrics struct {
	routes      router.Routes
	policy      string
	assignments *slog.Logger // nil: the per-request record is off
	registry    *prometheus.Registry
	requests    *prometheus.CounterVec
	duration    *prometheus.HistogramVec
	decisions   *prometheus.CounterVec
}

// New builds the metrics for one proxy. status is the health checker's Status.
func New(cfg router.Config, status func(string) (health.State, time.Time, bool),
	policy string, assignments *slog.Logger) *Metrics {
	m := &Metrics{
		routes: cfg.Routes, policy: policy, assignments: assignments,
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "proxy_requests_total",
			Help: `Requests the proxy handled; code "aborted" is a reply cut after it started.`,
		}, []string{"backend", "class", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "proxy_request_duration_seconds",
			Help:    "Time the proxy spent on a request, in seconds.",
			Buckets: prometheus.DefBuckets,
		}, []string{"backend", "class"}),
		decisions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "proxy_routing_decisions_total",
			Help: "Requests given to a backend, counted when it is chosen.",
		}, []string{"backend", "class", "policy"}),
	}
	m.registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		collectors.NewGoCollector(), m.requests, m.duration, m.decisions)
	for _, backend := range cfg.Backends {
		name := backend.Name
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "proxy_backend_state", ConstLabels: prometheus.Labels{"backend": name},
			Help: "Readiness state: 0 unhealthy, 1 recovering, 2 healthy.",
		}, func() float64 {
			state, _, _ := status(name)
			return stateValues[state]
		}))
	}
	return m
}

// RegisterHALBFallbacks exposes the HALB policy's current fallback count.
func (m *Metrics) RegisterHALBFallbacks(fallbacks func() uint64) {
	m.registry.MustRegister(prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "proxy_halb_fallback_total",
		Help: "HALB choices that fell back to Least Requests because CPU data was old or missing.",
	}, func() float64 { return float64(fallbacks()) }))
}

// Assigned is the router's assignment observer.
func (m *Metrics) Assigned(r *http.Request, a router.Assignment) {
	r.SetPathValue(backendValue, a.Backend.Name)
	m.decisions.WithLabelValues(a.Backend.Name, string(a.Class), m.policy).Inc()
	if m.assignments != nil {
		m.assignments.Info("assignment", "assigned_at", a.Time.UTC(),
			"backend", a.Backend.Name, "class", a.Class, "policy", m.policy)
	}
}

// Handler serves GET /metrics and measures every other request to proxy.
func (m *Metrics) Handler(proxy http.Handler) http.Handler {
	scrape := promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == Path {
			scrape.ServeHTTP(w, r)
			return
		}
		class, ok := m.routes.Classify(r.URL.Path)
		if !ok {
			class = none
		}
		start := time.Now()
		reply := &statusWriter{ResponseWriter: w}
		returned := false
		// Deferred: the reverse proxy panics to cut a reply it cannot finish.
		defer func() {
			backend := r.PathValue(backendValue)
			if backend == "" {
				backend = none
			}
			code := "aborted"
			if returned {
				code = strconv.Itoa(reply.status)
			}
			m.requests.WithLabelValues(backend, string(class), code).Inc()
			m.duration.WithLabelValues(backend, string(class)).Observe(time.Since(start).Seconds())
		}()
		proxy.ServeHTTP(reply, r)
		returned = true
	})
}

// statusWriter remembers the final status. Unwrap keeps flushing available.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 && status >= http.StatusOK {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}
