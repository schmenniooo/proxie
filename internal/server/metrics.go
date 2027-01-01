package server

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/schmenniooo/proxie/internal/cache"
)

// latencyBuckets span a cache hit (milliseconds) through the default
// upstream timeout (120s).
var latencyBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

// Metrics holds the Prometheus series for proxied requests. The Go runtime
// and process collectors are registered on the same scrape. Every series of a
// proxied request has a tenant label. WatchAudit adds the audit series.
type Metrics struct {
	hits     *prometheus.CounterVec
	misses   *prometheus.CounterVec
	bypasses *prometheus.CounterVec
	errors   *prometheus.CounterVec
	latency  *prometheus.HistogramVec
	reg      *prometheus.Registry
	h        http.Handler
}

// NewMetrics returns an empty registry with the proxie series and the Go
// runtime and process collectors.
func NewMetrics() *Metrics {
	hits := newCounter("proxie_cache_hits_total", "Proxied requests answered from the cache.")
	misses := newCounter("proxie_cache_misses_total", "Proxied requests forwarded because the cache had no entry.")
	bypasses := newCounter("proxie_cache_bypasses_total", "Proxied requests that did not consult the cache.")
	errs := newCounter("proxie_errors_total", "Proxied requests proxie failed itself, before or instead of forwarding a response.")
	latency := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "proxie_request_duration_seconds",
		Help:    "Latency of proxied requests, including reading the upstream body.",
		Buckets: latencyBuckets,
	}, []string{"tenant"})

	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		hits, misses, bypasses, errs, latency,
	)
	return &Metrics{
		hits:     hits,
		misses:   misses,
		bypasses: bypasses,
		errors:   errs,
		latency:  latency,
		reg:      reg,
		h:        promhttp.HandlerFor(reg, promhttp.HandlerOpts{}),
	}
}

func newCounter(name, help string) *prometheus.CounterVec {
	return prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, []string{"tenant"})
}

// Observe records one proxied request. cacheStatus is cache.Hit, cache.Miss,
// cache.Bypass, or empty when the cache was not reached. failed counts
// toward proxie_errors_total: an upstream HTTP status that was forwarded is
// not a failure. A nil Metrics records nothing.
func (m *Metrics) Observe(tenant, cacheStatus string, failed bool, latency time.Duration) {
	if m == nil {
		return
	}
	labels := prometheus.Labels{"tenant": tenant}
	switch cacheStatus {
	case cache.Hit:
		m.hits.With(labels).Inc()
	case cache.Miss:
		m.misses.With(labels).Inc()
	case cache.Bypass:
		m.bypasses.With(labels).Inc()
	}
	if failed {
		m.errors.With(labels).Inc()
	}
	m.latency.With(labels).Observe(latency.Seconds())
}

// handler serves the Prometheus text scrape. A nil Metrics answers 500.
func (m *Metrics) handler() http.Handler {
	if m == nil || m.h == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "metrics unavailable", http.StatusInternalServerError)
		})
	}
	return m.h
}

// WatchAudit adds the audit series to the scrape. They are read from a at
// scrape time. Call it at most once, and only when audit is on.
func (m *Metrics) WatchAudit(a AuditStatus) {
	m.reg.MustRegister(auditCollector{a})
}

// Events belong to a tenant. A request to the audit backend can carry events
// of several tenants, and a heartbeat none, so their series have no label.
var (
	auditQueueLength = prometheus.NewDesc("proxie_audit_queue_length",
		"Audit events waiting to be sent.", []string{"tenant"}, nil)
	auditSent = prometheus.NewDesc("proxie_audit_events_sent_total",
		"Audit events the backend accepted.", []string{"tenant"}, nil)
	auditDropped = prometheus.NewDesc("proxie_audit_events_dropped_total",
		"Audit events lost because the queue was full or the backend rejected them.", []string{"tenant"}, nil)
	auditErrors = prometheus.NewDesc("proxie_audit_errors_total",
		"Failed attempts to reach the audit backend, including retries.", nil, nil)
	auditLastHeartbeat = prometheus.NewDesc("proxie_audit_last_heartbeat_timestamp_seconds",
		"Unix time of the last heartbeat the audit backend accepted, 0 if there was none.", nil, nil)
)

// auditCollector turns one snapshot of the emitter into the audit series.
type auditCollector struct{ status AuditStatus }

// Describe sends the descriptions of the audit series.
func (auditCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{auditQueueLength, auditSent, auditDropped, auditErrors, auditLastHeartbeat} {
		ch <- d
	}
}

// Collect sends the current values of the audit series.
func (a auditCollector) Collect(ch chan<- prometheus.Metric) {
	d := a.status.Detail()
	for name, t := range d.Tenants {
		ch <- prometheus.MustNewConstMetric(auditQueueLength, prometheus.GaugeValue, float64(t.QueueLen), name)
		ch <- prometheus.MustNewConstMetric(auditSent, prometheus.CounterValue, float64(t.Sent), name)
		ch <- prometheus.MustNewConstMetric(auditDropped, prometheus.CounterValue, float64(t.Dropped), name)
	}
	ch <- prometheus.MustNewConstMetric(auditErrors, prometheus.CounterValue, float64(d.Errors))
	var last float64
	if !d.LastHeartbeat.IsZero() {
		last = float64(d.LastHeartbeat.UnixMilli()) / 1000
	}
	ch <- prometheus.MustNewConstMetric(auditLastHeartbeat, prometheus.GaugeValue, last)
}
