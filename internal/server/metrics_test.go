package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func metricValue(t *testing.T, body, sample string) float64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, sample+" ") {
			fields := strings.Fields(line)
			require.Len(t, fields, 2)
			v, err := strconv.ParseFloat(fields[1], 64)
			require.NoError(t, err)
			return v
		}
	}
	t.Fatalf("metric %q not in scrape:\n%s", sample, body)
	return 0
}

func assertMetricAbsent(t *testing.T, body, name string) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, name) {
			t.Fatalf("metric %s unexpectedly present: %s", name, line)
		}
	}
}

func scrape(t *testing.T, metrics *server.Metrics) string {
	t.Helper()
	w := adminGet(t, newAdmin(t, nil, metrics, nil, 0), "/metrics")
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/plain")
	return w.Body.String()
}

func TestMetricsRecordCacheOutcomesPerTenant(t *testing.T) {
	metrics := server.NewMetrics()
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nope" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	proxy := newServerWithMetrics(t, discard(), srv.URL, defaultTimeout, defaultMaxRequestBytes, metrics)

	post := func(target, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := newBodyRequest(t, http.MethodPost, target, body)
		proxy.ServeHTTP(w, req)
		return w
	}

	first := post("/v1/upstream/v1/messages", `{"prompt":"prompt-secret"}`)
	assert.Equal(t, cache.Miss, first.Header().Get(cache.Header))
	second := post("/v1/upstream/v1/messages", `{"prompt":"prompt-secret"}`)
	assert.Equal(t, cache.Hit, second.Header().Get(cache.Header))

	got := httptest.NewRecorder()
	proxy.ServeHTTP(got, newRequest(t, http.MethodGet, "/v1/upstream/v1/x"))
	assert.Equal(t, cache.Bypass, got.Header().Get(cache.Header))

	missing := post("/v1/upstream/nope", `{"prompt":"prompt-secret"}`)
	assert.Equal(t, http.StatusNotFound, missing.Code)
	assert.Equal(t, cache.Miss, missing.Header().Get(cache.Header))

	body := scrape(t, metrics)
	assert.InDelta(t, 1, metricValue(t, body, `proxie_cache_hits_total{tenant="acme"}`), 0)
	assert.InDelta(t, 2, metricValue(t, body, `proxie_cache_misses_total{tenant="acme"}`), 0)
	assert.InDelta(t, 1, metricValue(t, body, `proxie_cache_bypasses_total{tenant="acme"}`), 0)
	assertMetricAbsent(t, body, "proxie_errors_total")
	assert.InDelta(t, 4, metricValue(t, body, `proxie_request_duration_seconds_count{tenant="acme"}`), 0)
	assert.Contains(t, body, "\ngo_goroutines ")
	assert.Contains(t, body, "\nprocess_resident_memory_bytes ")

	bad := httptest.NewRecorder()
	proxy.ServeHTTP(bad, newRequest(t, http.MethodGet, "/v1/upstream/%2e%2e/admin"))
	assert.Equal(t, http.StatusBadRequest, bad.Code)

	body = scrape(t, metrics)
	assert.InDelta(t, 2, metricValue(t, body, `proxie_cache_bypasses_total{tenant="acme"}`), 0)
	assert.InDelta(t, 1, metricValue(t, body, `proxie_errors_total{tenant="acme"}`), 0)
	assert.InDelta(t, 5, metricValue(t, body, `proxie_request_duration_seconds_count{tenant="acme"}`), 0)

	sum := sha256.Sum256([]byte(testKey))
	for _, secret := range []string{testKey, "prompt-secret", hex.EncodeToString(sum[:])} {
		assert.NotContains(t, body, secret)
	}
}

func TestMetricsCountDisabledCacheAsBypass(t *testing.T) {
	metrics := server.NewMetrics()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	proxy := newPassThroughServer(t, discard(), srv.URL, defaultTimeout, defaultMaxRequestBytes, metrics)

	first := httptest.NewRecorder()
	proxy.ServeHTTP(first, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"prompt":"prompt-secret"}`))
	assert.Equal(t, cache.Bypass, first.Header().Get(cache.Header))
	second := httptest.NewRecorder()
	proxy.ServeHTTP(second, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"prompt":"prompt-secret"}`))
	assert.Equal(t, cache.Bypass, second.Header().Get(cache.Header))

	body := scrape(t, metrics)
	assert.InDelta(t, 2, metricValue(t, body, `proxie_cache_bypasses_total{tenant="acme"}`), 0)
	assertMetricAbsent(t, body, "proxie_cache_hits_total")
	assertMetricAbsent(t, body, "proxie_cache_misses_total")
	assert.InDelta(t, 2, metricValue(t, body, `proxie_request_duration_seconds_count{tenant="acme"}`), 0)
}

func TestMetricsReportAuditPerTenant(t *testing.T) {
	metrics := server.NewMetrics()
	metrics.WatchAudit(auditDetail{
		StatusSnapshot: audit.StatusSnapshot{Errors: 4, LastHeartbeat: time.Unix(1_800_000_000, 500_000_000)},
		Tenants: map[string]audit.TenantStatus{
			"org-1": {QueueLen: 3, Sent: 7, Dropped: 2},
			"org-2": {Sent: 1},
		},
	})

	body := scrape(t, metrics)

	for sample, want := range map[string]float64{
		`proxie_audit_queue_length{tenant="org-1"}`:         3,
		`proxie_audit_queue_length{tenant="org-2"}`:         0,
		`proxie_audit_events_sent_total{tenant="org-1"}`:    7,
		`proxie_audit_events_sent_total{tenant="org-2"}`:    1,
		`proxie_audit_events_dropped_total{tenant="org-1"}`: 2,
		`proxie_audit_events_dropped_total{tenant="org-2"}`: 0,
		`proxie_audit_errors_total`:                         4,
		`proxie_audit_last_heartbeat_timestamp_seconds`:     1_800_000_000.5,
	} {
		assert.InDelta(t, want, metricValue(t, body, sample), 0, sample)
	}
}

func TestMetricsReportMissingHeartbeatAsZero(t *testing.T) {
	metrics := server.NewMetrics()
	metrics.WatchAudit(auditDetail{})

	assert.Zero(t, metricValue(t, scrape(t, metrics), "proxie_audit_last_heartbeat_timestamp_seconds"))
}

func TestMetricsOmitAuditWhenItIsOff(t *testing.T) {
	assertMetricAbsent(t, scrape(t, server.NewMetrics()), "proxie_audit_")
}

func TestAdminShowsAuditBackendOutageAndRecovery(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(backend.Close)
	priv, err := audit.LoadHostKey("", strings.Repeat("01", 32))
	require.NoError(t, err)
	signer, err := audit.NewSigner(priv)
	require.NoError(t, err)
	emitter, err := audit.NewEmitter(audit.Options{
		BackendURL:        mustParseURL(t, backend.URL),
		BackendAPIToken:   "tokensecret",
		Signer:            signer,
		BufferSize:        2,
		FlushInterval:     10 * time.Millisecond,
		HeartbeatInterval: 20 * time.Millisecond,
		BinaryHash:        "test",
		Logger:            discard(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = emitter.Close(t.Context()) })
	metrics := server.NewMetrics()
	metrics.WatchAudit(emitter)
	admin := newAuditAdmin(t, metrics, emitter)
	ready := func() string {
		w := adminGet(t, admin, "/readyz")
		assert.Equal(t, http.StatusOK, w.Code, "an outage must not take proxie out of the load balancer")
		return strings.TrimSpace(w.Body.String())
	}

	for range 5 {
		emitter.Emit(audit.NewEvent(audit.Fields{TenantID: "org-1", AgentID: "app-1"}))
	}

	require.Eventually(t, func() bool { return strings.Contains(ready(), `"audit":"degraded"`) }, 10*time.Second, 5*time.Millisecond)
	body := adminGet(t, admin, "/metrics").Body.String()
	assert.InDelta(t, 2, metricValue(t, body, `proxie_audit_queue_length{tenant="org-1"}`), 0)
	assert.InDelta(t, 3, metricValue(t, body, `proxie_audit_events_dropped_total{tenant="org-1"}`), 0)
	assert.Positive(t, metricValue(t, body, "proxie_audit_errors_total"))
	assert.Zero(t, metricValue(t, body, "proxie_audit_last_heartbeat_timestamp_seconds"))
	assert.NotContains(t, body, "tokensecret")

	down.Store(false)

	require.Eventually(t, func() bool {
		return strings.Contains(ready(), `"audit":"up"`) && emitter.Status().QueueLength == 0 && !emitter.Status().LastHeartbeat.IsZero()
	}, 10*time.Second, 5*time.Millisecond)
	body = adminGet(t, admin, "/metrics").Body.String()
	assert.InDelta(t, 0, metricValue(t, body, `proxie_audit_queue_length{tenant="org-1"}`), 0)
	assert.InDelta(t, 2, metricValue(t, body, `proxie_audit_events_sent_total{tenant="org-1"}`), 0)
	assert.Positive(t, metricValue(t, body, "proxie_audit_last_heartbeat_timestamp_seconds"))
}
