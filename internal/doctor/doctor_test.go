package doctor_test

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/doctor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

// closedAddr returns a local address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())
	return addr
}

// newConfig returns a valid config with one tenant per upstream URL and a
// Redis at redisAddr.
func newConfig(t *testing.T, redisAddr string, upstreams ...string) config.Config {
	t.Helper()
	tenants := map[string]config.Tenant{}
	for i, raw := range upstreams {
		name := string(rune('a' + i))
		tenants[name] = config.Tenant{Name: name, Keys: []string{"key-secret-" + name}, UpstreamURL: mustURL(t, raw)}
	}
	return config.Config{
		Tenants:      tenants,
		CacheEnabled: true,
		RedisURL:     config.URL{URL: mustURL(t, "redis://"+redisAddr)},
		RedisTimeout: 200 * time.Millisecond,
		Log:          config.Log{Format: "json", FileMaxMB: 1},
	}
}

func byCheck(results []doctor.Result) map[string]doctor.Result {
	m := map[string]doctor.Result{}
	for _, r := range results {
		m[r.Check] = r
	}
	return m
}

func TestRunConfigError(t *testing.T) {
	t.Parallel()

	results := doctor.Run(t.Context(), config.Config{}, errors.New("a: required\nb: required"))

	assert.Equal(t, []doctor.Result{{Check: "config", Status: doctor.Fail, Detail: "a: required\nb: required"}}, results)
	assert.True(t, doctor.Failed(results))
}

func TestRunAllPassOrWarn(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	upstream := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(upstream.Close)
	cfg := newConfig(t, mr.Addr(), upstream.URL, upstream.URL)
	cfg.Log.File = filepath.Join(t.TempDir(), "proxie.log")

	results := doctor.Run(t.Context(), cfg, nil)
	got := byCheck(results)

	assert.False(t, doctor.Failed(results))
	assert.Equal(t, doctor.Pass, got["config"].Status)
	assert.Equal(t, "2 tenant(s)", got["config"].Detail)
	assert.Equal(t, doctor.Pass, got["log file"].Status)
	assert.Equal(t, doctor.Pass, got["redis"].Status)
	// miniredis has no CONFIG command.
	assert.Equal(t, doctor.Warn, got["redis maxmemory-policy"].Status)
	// Both tenants share the upstream, so it is checked once.
	assert.Len(t, results, 5)
	assert.Equal(t, doctor.Pass, got["upstream "+upstream.URL].Status)
	assert.Contains(t, got["upstream "+upstream.URL].Detail, "HTTP 404")
}

func TestRunUpstreamAuthRequiredIsExpected(t *testing.T) {
	t.Parallel()

	mr := miniredis.RunT(t)
	status := func(code int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
		t.Cleanup(srv.Close)
		return srv
	}
	unauthorized, forbidden := status(http.StatusUnauthorized), status(http.StatusForbidden)
	cfg := newConfig(t, mr.Addr(), unauthorized.URL, forbidden.URL)

	got := byCheck(doctor.Run(t.Context(), cfg, nil))

	for code, srv := range map[int]*httptest.Server{401: unauthorized, 403: forbidden} {
		r := got["upstream "+srv.URL]
		assert.Equal(t, doctor.Pass, r.Status, code)
		assert.Contains(t, r.Detail, fmt.Sprintf("reachable, auth required: HTTP %d in ", code))
	}
}

func TestRunFailures(t *testing.T) {
	t.Parallel()

	tlsUpstream := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsUpstream.Close)
	down := "http://" + closedAddr(t)
	cfg := newConfig(t, closedAddr(t), tlsUpstream.URL, down, "http://proxie-doctor-test.invalid")
	cfg.Log.File = filepath.Join(t.TempDir(), "missing", "proxie.log")

	results := doctor.Run(t.Context(), cfg, nil)
	got := byCheck(results)

	assert.True(t, doctor.Failed(results))
	assert.Equal(t, doctor.Fail, got["log file"].Status)
	assert.Equal(t, doctor.Fail, got["redis"].Status)
	assert.NotContains(t, got, "redis maxmemory-policy", "skipped when Redis is down")
	assert.Equal(t, doctor.Fail, got["upstream "+tlsUpstream.URL].Status)
	assert.Contains(t, got["upstream "+tlsUpstream.URL].Detail, "TLS:", "self-signed certificate")
	assert.Equal(t, doctor.Fail, got["upstream "+down].Status)
	assert.Contains(t, got["upstream "+down].Detail, "HTTP:")
	assert.Equal(t, doctor.Fail, got["upstream http://proxie-doctor-test.invalid"].Status)
	assert.Contains(t, got["upstream http://proxie-doctor-test.invalid"].Detail, "DNS:")
}

func TestRunSkipsRedisWhenCacheDisabled(t *testing.T) {
	t.Parallel()

	upstream := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(upstream.Close)
	cfg := newConfig(t, closedAddr(t), upstream.URL)
	cfg.CacheEnabled = false

	results := doctor.Run(t.Context(), cfg, nil)
	got := byCheck(results)

	assert.False(t, doctor.Failed(results))
	assert.Equal(t, doctor.Pass, got["config"].Status)
	assert.NotContains(t, got, "redis")
	assert.NotContains(t, got, "redis maxmemory-policy")
	assert.Equal(t, doctor.Pass, got["upstream "+upstream.URL].Status)
}

func TestRunHidesSecrets(t *testing.T) {
	t.Parallel()

	addr := closedAddr(t)
	cfg := newConfig(t, closedAddr(t), "http://user:upstreamsecret@"+addr+"/v1?key=querysecret")
	cfg.RedisURL = config.URL{URL: mustURL(t, "redis://:redissecret@"+closedAddr(t))}
	cfg.RedisPassword = "envsecret"

	var buf bytes.Buffer
	require.NoError(t, doctor.WriteJSON(&buf, doctor.Run(t.Context(), cfg, nil)))

	for _, secret := range []string{"upstreamsecret", "querysecret", "redissecret", "envsecret", "key-secret"} {
		assert.NotContains(t, buf.String(), secret)
	}
	assert.Contains(t, buf.String(), addr+"/v1")
}

func TestWriteTable(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	require.NoError(t, doctor.WriteTable(&buf, []doctor.Result{
		{Check: "config", Status: doctor.Fail, Detail: "a: required\nb: required"},
		{Check: "redis", Status: doctor.Pass, Detail: "PING in 1ms"},
	}))

	assert.Equal(t, ""+
		"STATUS  CHECK   DETAIL\n"+
		"fail    config  a: required\n"+
		"                b: required\n"+
		"pass    redis   PING in 1ms\n", buf.String())
}

func TestWriteJSON(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	require.NoError(t, doctor.WriteJSON(&buf, []doctor.Result{{Check: "config", Status: doctor.Pass}}))

	var got []map[string]string
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	assert.Equal(t, []map[string]string{{"check": "config", "status": "pass"}}, got)
}

func TestRunChecksTheTenantStore(t *testing.T) {
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	if raw == "" {
		t.Skip("PROXIE_TEST_TENANT_STORE_URL not set")
	}

	mr := miniredis.RunT(t)
	upstream := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(upstream.Close)
	cfg := newConfig(t, mr.Addr(), upstream.URL)
	cfg.Audit.Enabled = true
	cfg.Tenants = map[string]config.Tenant{}
	cfg.TenantStoreURL = config.URL{URL: mustURL(t, raw)}

	db, err := sql.Open("pgx", raw)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `SELECT pg_advisory_lock(8742301)`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), `SELECT pg_advisory_unlock(8742301)`)
		_ = db.Close()
	})
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE IF NOT EXISTS caller_apps (
			organisation_id TEXT NOT NULL,
			caller_app_id TEXT NOT NULL,
			key_hash BYTEA NOT NULL UNIQUE,
			upstream_url TEXT NOT NULL DEFAULT '',
			revoked BOOLEAN NOT NULL DEFAULT false
		)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM caller_apps`)
	require.NoError(t, err)
	sum := sha256.Sum256([]byte("stored-secret"))
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO caller_apps (organisation_id, caller_app_id, key_hash, upstream_url, revoked)
		VALUES ($1, $2, $3, $4, false)`, "org-1", "app-1", sum[:], upstream.URL)
	require.NoError(t, err)

	results := doctor.Run(t.Context(), cfg, nil)
	got := byCheck(results)

	assert.False(t, doctor.Failed(results))
	assert.Equal(t, "1 tenant(s)", got["config"].Detail)
	assert.Equal(t, doctor.Pass, got["tenant store"].Status)
	assert.Contains(t, got["tenant store"].Detail, "1 stored caller")
	assert.NotContains(t, got["tenant store"].Detail, "stored-secret")
	assert.NotContains(t, got["tenant store"].Detail, "proxie:proxie")
}

func TestRunSkipsTheTenantStoreWhenAuditIsOff(t *testing.T) {
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	if raw == "" {
		t.Skip("PROXIE_TEST_TENANT_STORE_URL not set")
	}
	mr := miniredis.RunT(t)
	upstream := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(upstream.Close)
	cfg := newConfig(t, mr.Addr(), upstream.URL)
	cfg.TenantStoreURL = config.URL{URL: mustURL(t, raw)}

	results := doctor.Run(t.Context(), cfg, nil)
	_, ok := byCheck(results)["tenant store"]
	assert.False(t, ok)
}

// auditConfig returns a config with audit on and the given backend.
func auditConfig(t *testing.T, backend string) config.Config {
	t.Helper()
	return config.Config{Audit: config.Audit{
		Enabled:         true,
		BackendURL:      config.URL{URL: mustURL(t, backend)},
		BackendAPIToken: "tokensecret",
		HostKey:         strings.Repeat("01", 32),
		RegisterToken:   "registersecret",
	}}
}

func TestRunChecksTheAuditBackend(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		code   int
		status string
		detail string
	}{
		"accepted":     {http.StatusNoContent, doctor.Pass, "heartbeat accepted in "},
		"unauthorized": {http.StatusUnauthorized, doctor.Fail, "is reachable, but it did not accept the API token or the host key"},
		"forbidden":    {http.StatusForbidden, doctor.Fail, "start proxie once"},
		"broken":       {http.StatusBadGateway, doctor.Fail, "502"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			type request struct{ path, token string }
			seen := make(chan request, 10)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- request{r.URL.Path, r.Header.Get("X-Audit-Backend-Api-Token")}
				w.WriteHeader(tc.code)
			}))
			t.Cleanup(backend.Close)

			got := byCheck(doctor.Run(t.Context(), auditConfig(t, backend.URL), nil))["audit backend"]

			assert.Equal(t, tc.status, got.Status)
			assert.Contains(t, got.Detail, tc.detail)
			if assert.Len(t, seen, 1, "doctor must not register the key") {
				assert.Equal(t, request{"/v1/heartbeats", "tokensecret"}, <-seen)
			}
		})
	}
}

func TestRunHidesAuditSecretsWhenTheBackendIsDown(t *testing.T) {
	t.Parallel()
	addr := closedAddr(t)
	cfg := auditConfig(t, "http://user:backendsecret@"+addr+"/?key=querysecret")

	got := byCheck(doctor.Run(t.Context(), cfg, nil))["audit backend"]

	assert.Equal(t, doctor.Fail, got.Status)
	assert.Contains(t, got.Detail, addr)
	for _, secret := range []string{"backendsecret", "querysecret", "tokensecret", "registersecret", cfg.Audit.HostKey} {
		assert.NotContains(t, got.Detail, secret)
	}
}

func TestRunSkipsTheAuditBackendWhenAuditIsOff(t *testing.T) {
	t.Parallel()
	cfg := auditConfig(t, "http://"+closedAddr(t))
	cfg.Audit.Enabled = false

	assert.NotContains(t, byCheck(doctor.Run(t.Context(), cfg, nil)), "audit backend")
}
