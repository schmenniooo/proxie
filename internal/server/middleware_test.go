package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/schmenniooo/proxie/internal/server"
	"github.com/schmenniooo/proxie/internal/tenants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bufferLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewJSONHandler(&buf, nil)), &buf
}

func TestAccessLogFields(t *testing.T) {
	logger, buf := bufferLogger()
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/v1/upstream/v1/x")

	newServer(t, logger).ServeHTTP(w, req)

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	assert.Equal(t, "INFO", line["level"])
	assert.Equal(t, "request", line["msg"])
	assert.Equal(t, "GET", line["method"])
	assert.Equal(t, "/v1/upstream/v1/x", line["path"])
	assert.InDelta(t, http.StatusOK, line["status"], 0)
	assert.Contains(t, line, "latency_ms")
	assert.InDelta(t, w.Body.Len(), line["bytes"], 0)
}

func TestAccessLogLevelFollowsStatus(t *testing.T) {
	logger, buf := bufferLogger()
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/v1/upstream/nope")

	newServer(t, logger).ServeHTTP(w, req)

	assert.Contains(t, buf.String(), `"level":"WARN"`)
}

func TestAccessLogCountsNotFoundBytes(t *testing.T) {
	logger, buf := bufferLogger()
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/v1/upstream/nope")

	newServer(t, logger).ServeHTTP(w, req)

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	assert.InDelta(t, http.StatusNotFound, line["status"], 0)
	assert.InDelta(t, w.Body.Len(), line["bytes"], 0)
	assert.Positive(t, w.Body.Len())
}

func TestAccessLogOmitsQueryAndHeaders(t *testing.T) {
	logger, buf := bufferLogger()
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/v1/upstream/v1/x?key=querysecret")
	req.Header.Set("Authorization", "Bearer authsecret")
	req.Header.Set("X-Api-Key", "apisecret")
	req.Header.Set("X-Proxie-Key", "proxiesecret")

	newServer(t, logger).ServeHTTP(w, req)

	for _, secret := range []string{"querysecret", "authsecret", "apisecret", "proxiesecret"} {
		assert.NotContains(t, buf.String(), secret)
	}
}

func TestRecoveryReturns500AndLogsWithoutHeaders(t *testing.T) {
	logger, buf := bufferLogger()
	r := newServer(t, logger)
	r.GET("/panic", func(*gin.Context) { panic("boom") })
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/panic")
	req.Header.Set("X-Api-Key", "apisecret")

	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
	assert.Contains(t, buf.String(), `"msg":"panic recovered"`)
	assert.Contains(t, buf.String(), `"error":"boom"`)
	assert.Contains(t, buf.String(), `"status":500`)
	assert.NotContains(t, buf.String(), "apisecret")
}

func TestRecoveryRepanicsAbortHandler(t *testing.T) {
	logger, buf := bufferLogger()
	r := newServer(t, logger)
	r.GET("/abort", func(*gin.Context) { panic(http.ErrAbortHandler) })
	req := newRequest(t, http.MethodGet, "/abort")

	assert.PanicsWithError(t, http.ErrAbortHandler.Error(), func() {
		r.ServeHTTP(httptest.NewRecorder(), req)
	})
	assert.NotContains(t, buf.String(), "panic recovered")
}

func TestRequireProxieKeyRejects(t *testing.T) {
	for name, keys := range map[string][]string{
		"missing":   nil,
		"empty":     {""},
		"unknown":   {"wrong-key"},
		"duplicate": {testKey, testKey},
	} {
		t.Run(name, func(t *testing.T) {
			logger, buf := bufferLogger()
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/x", nil)
			for _, k := range keys {
				req.Header.Add(auth.Header, k)
			}

			newServer(t, logger).ServeHTTP(w, req)

			assert.Equal(t, http.StatusUnauthorized, w.Code)
			assert.JSONEq(t, `{"error":"missing or invalid proxie key"}`, w.Body.String())
			assert.NotContains(t, buf.String(), "wrong-key")
			assert.NotContains(t, buf.String(), testKey)
			assert.NotContains(t, buf.String(), `"tenant"`)
		})
	}
}

func TestRequireProxieKeyResolvesTenantAndStripsHeader(t *testing.T) {
	logger, buf := bufferLogger()
	r := newServer(t, logger)
	var (
		tenant     config.Tenant
		found      bool
		seenHeader http.Header
	)
	r.GET("/echo", func(c *gin.Context) {
		tenant, found = server.TenantFrom(c)
		seenHeader = c.Request.Header.Clone()
	})
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/echo")
	req.Header.Set("Authorization", "Bearer provider-key")
	req.Header.Set("X-Api-Key", "provider-key")

	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	require.True(t, found)
	assert.Equal(t, "acme", tenant.Name)
	assert.Empty(t, seenHeader.Values(auth.Header))
	assert.Equal(t, "Bearer provider-key", seenHeader.Get("Authorization"))
	assert.Equal(t, "provider-key", seenHeader.Get("X-Api-Key"))
	assert.Contains(t, buf.String(), `"tenant":"acme"`)
	assert.NotContains(t, buf.String(), testKey)
}

func TestRequireProxieKeyMapsIdentity(t *testing.T) {
	r := newServer(t, slog.New(slog.DiscardHandler))
	var (
		id    auth.Identity
		found bool
	)
	r.GET("/echo", func(c *gin.Context) {
		id, found = server.IdentityFrom(c)
	})
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/echo")
	req.Header.Set("X-Tenant-Id", "forged-tenant")
	req.Header.Set("X-Agent-Id", "forged-agent")

	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	require.True(t, found)
	assert.Equal(t, auth.Identity{TenantID: "acme", AgentID: "acme"}, id)
	assert.Equal(t, map[string]string{"tenant_id": "acme", "agent_id": "acme"}, id.Meta())
}

func TestIdentityIndependentOfPath(t *testing.T) {
	logger, buf := bufferLogger()
	r := newServer(t, logger)
	var (
		id    auth.Identity
		found bool
	)
	r.GET("/echo", func(c *gin.Context) {
		id, found = server.IdentityFrom(c)
	})

	want := auth.Identity{TenantID: "acme", AgentID: "acme"}
	for _, path := range []string{
		"/echo",
		"/v1/openai/v1/chat/completions",
		"/v1/anthropic/v1/messages",
		"/v1/gemini/v1/models",
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, newRequest(t, http.MethodGet, path))
		assert.Equal(t, http.StatusOK, w.Code, path)
	}

	require.True(t, found)
	assert.Equal(t, want, id)

	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
		var entry map[string]any
		require.NoError(t, json.Unmarshal(line, &entry))
		assert.Equal(t, "acme", entry["tenant"], entry["path"])
	}
}

func TestMissingOrForeignKeySetsNoIdentity(t *testing.T) {
	r := newServer(t, slog.New(slog.DiscardHandler))
	var found bool
	r.GET("/echo", func(c *gin.Context) {
		_, found = server.IdentityFrom(c)
	})

	for _, key := range []string{"", "other-agent-key"} {
		found = false
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/echo", nil)
		if key != "" {
			req.Header.Set(auth.Header, key)
		}
		r.ServeHTTP(w, req)

		assert.Equal(t, http.StatusUnauthorized, w.Code, key)
		assert.False(t, found, key)
	}
}

func TestIdentityFollowsRuntimeKeyChanges(t *testing.T) {
	u, err := url.Parse("http://upstream.example")
	require.NoError(t, err)
	tenants := map[string]config.Tenant{
		"acme": {Name: "acme", Keys: []string{testKey}, UpstreamURL: u},
	}
	a, err := auth.New(tenants)
	require.NoError(t, err)
	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{Timeout: defaultTimeout}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	r := server.New(discard(), a, layer, defaultMaxRequestBytes, server.NewMetrics(), nil)
	var id auth.Identity
	r.GET("/echo", func(c *gin.Context) {
		id, _ = server.IdentityFrom(c)
	})

	serve := func(key string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/echo", nil)
		req.Header.Set(auth.Header, key)
		r.ServeHTTP(w, req)
		return w
	}

	require.Equal(t, http.StatusOK, serve(testKey).Code)
	assert.Equal(t, "acme", id.AgentID)

	tenants["gamma"] = config.Tenant{Name: "gamma", Keys: []string{"gamma-key"}, UpstreamURL: u}
	require.NoError(t, a.Replace(tenants))
	require.Equal(t, http.StatusOK, serve("gamma-key").Code)
	assert.Equal(t, auth.Identity{TenantID: "gamma", AgentID: "gamma"}, id)

	tenants["gamma"] = config.Tenant{Name: "gamma", Keys: []string{"gamma-new"}, UpstreamURL: u}
	require.NoError(t, a.Replace(tenants))
	assert.Equal(t, http.StatusUnauthorized, serve("gamma-key").Code)
	require.Equal(t, http.StatusOK, serve("gamma-new").Code)
	assert.Equal(t, "gamma", id.AgentID)

	delete(tenants, "gamma")
	require.NoError(t, a.Replace(tenants))
	assert.Equal(t, http.StatusUnauthorized, serve("gamma-new").Code)
	require.Equal(t, http.StatusOK, serve(testKey).Code)
	assert.Equal(t, "acme", id.AgentID)
}

func TestRequireProxieKeyMapsStoreIdentity(t *testing.T) {
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	if raw == "" {
		t.Skip("PROXIE_TEST_TENANT_STORE_URL not set")
	}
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

	u, err := url.Parse("http://upstream.example")
	require.NoError(t, err)
	sum := sha256.Sum256([]byte("store-key"))
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO caller_apps (organisation_id, caller_app_id, key_hash, upstream_url, revoked)
		VALUES ($1, $2, $3, $4, false)`, "org-7", "app-7", sum[:], u.String())
	require.NoError(t, err)

	store, err := tenants.OpenPostgres(t.Context(), raw)
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), map[string]config.Tenant{
		"acme": {Name: "acme", Keys: []string{testKey}, UpstreamURL: u},
	}, store, u)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{Timeout: defaultTimeout}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	r := server.New(discard(), dir, layer, defaultMaxRequestBytes, server.NewMetrics(), nil)
	var id auth.Identity
	r.GET("/echo", func(c *gin.Context) {
		id, _ = server.IdentityFrom(c)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/echo", nil)
	req.Header.Set(auth.Header, "store-key")
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, auth.Identity{TenantID: "org-7", AgentID: "app-7"}, id)

	w = httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/echo", nil)
	req.Header.Set(auth.Header, testKey)
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestRequireProxieKeyFailsClosedWhenStoreIsDown(t *testing.T) {
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	if raw == "" {
		t.Skip("PROXIE_TEST_TENANT_STORE_URL not set")
	}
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
	sum := sha256.Sum256([]byte("store-key"))
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO caller_apps (organisation_id, caller_app_id, key_hash, upstream_url, revoked)
		VALUES ($1, $2, $3, $4, false)`, "org-7", "app-7", sum[:], "http://upstream.example")
	require.NoError(t, err)

	store, err := tenants.OpenPostgres(t.Context(), raw)
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), nil, store, nil)
	require.NoError(t, err)

	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{Timeout: defaultTimeout}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	r := server.New(discard(), dir, layer, defaultMaxRequestBytes, server.NewMetrics(), nil)

	ok := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, "store-key")
	r.ServeHTTP(ok, req)
	assert.NotEqual(t, http.StatusUnauthorized, ok.Code)

	require.NoError(t, store.Close())
	down := httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, "store-key")
	r.ServeHTTP(down, req)
	assert.Equal(t, http.StatusServiceUnavailable, down.Code)
	assert.NotContains(t, down.Body.String(), "store-key")
}

func TestUsageFromIsMissingWithoutProxiedResponse(t *testing.T) {
	c := gin.CreateTestContextOnly(httptest.NewRecorder(), gin.New())

	_, ok := server.UsageFrom(c)

	assert.False(t, ok)
}

// eventLog is an audit.Emitter that keeps the events in memory.
type eventLog struct {
	audit.NopEmitter
	mu     sync.Mutex
	events []audit.Event
}

func (l *eventLog) Emit(ev audit.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, ev)
}

func (l *eventLog) all() []audit.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]audit.Event(nil), l.events...)
}

// only returns the single event that was emitted.
func (l *eventLog) only(t *testing.T) audit.Event {
	t.Helper()
	events := l.all()
	require.Len(t, events, 1)
	return events[0]
}

// brokenEmitter fails on every event.
type brokenEmitter struct{ audit.NopEmitter }

func (brokenEmitter) Emit(audit.Event) { panic("audit is broken") }

// newAuditServer returns the engine with audit on. Its caller has a tenant_id
// and agent_id that differ, as in a tenant store.
func newAuditServer(t *testing.T, trips server.RoundTripper, upstream string, emitter audit.Emitter) *gin.Engine {
	t.Helper()
	u, err := url.Parse(upstream)
	require.NoError(t, err)
	a, err := auth.New(map[string]config.Tenant{"acme": {
		Name: "acme", OrganisationID: "org-1", CallerAppID: "app-1", Keys: []string{testKey}, UpstreamURL: u,
	}})
	require.NoError(t, err)
	return server.New(discard(), a, trips, 1<<10, server.NewMetrics(), emitter)
}

// newAuditProxy is newAuditServer with a cache in front of upstream.
func newAuditProxy(t *testing.T, upstream http.Handler, emitter audit.Emitter) *gin.Engine {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{Timeout: 100 * time.Millisecond}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
	})
	return newAuditServer(t, layer, srv.URL, emitter)
}

// serveAborted serves req and reports whether the connection was cut.
func serveAborted(engine http.Handler, req *http.Request) (w *httptest.ResponseRecorder, aborted bool) {
	w = httptest.NewRecorder()
	defer func() {
		if rec := recover(); rec != nil {
			err, ok := rec.(error)
			aborted = ok && errors.Is(err, http.ErrAbortHandler)
		}
	}()
	engine.ServeHTTP(w, req)
	return w, false
}

const usageReply = `{"usage":{"input_tokens":3,"output_tokens":4}}`

func TestAuditRecordsRequestMetadata(t *testing.T) {
	var log eventLog
	var c captured
	engine := newAuditProxy(t, c.handler(http.StatusOK, usageReply), &log)

	for range 2 {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/anthropic/v1/messages?key=secret", `{"model":"claude-x","messages":["prompt"]}`))
		require.JSONEq(t, usageReply, w.Body.String())
	}

	events := log.all()
	require.Len(t, events, 2)
	for i, wantCache := range []string{cache.Miss, cache.Hit} {
		ev := events[i]
		assert.Equal(t, audit.TypeHTTPRequest, ev.Type)
		assert.Equal(t, "org-1", ev.TenantID)
		assert.Equal(t, "app-1", ev.AgentID)
		assert.Equal(t, http.MethodPost, ev.Meta.Method)
		assert.Equal(t, "/v1/anthropic/v1/messages", ev.Meta.Path)
		assert.Contains(t, ev.Meta.DestHost, "127.0.0.1:")
		assert.Equal(t, audit.ProviderAnthropic, ev.Meta.Provider)
		assert.Equal(t, "claude-x", ev.Meta.Model)
		assert.Equal(t, http.StatusOK, ev.Meta.Status)
		assert.EqualValues(t, len(usageReply), ev.Meta.Bytes)
		assert.Equal(t, wantCache, ev.Meta.Cache)
		assert.Empty(t, ev.Meta.ErrorClass)
		assert.Equal(t, audit.TokenUsage{Input: 3, Output: 4, Total: 7, Reported: true, Repeated: wantCache == cache.Hit}, ev.Meta.Tokens)
		raw, err := ev.Marshal()
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "prompt")
		assert.NotContains(t, string(raw), "secret")
	}
}

func TestAuditRecordsDurationFromTheStart(t *testing.T) {
	var log eventLog
	before := time.Now().UTC()
	engine := newAuditProxy(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(20 * time.Millisecond)
	}), &log)

	engine.ServeHTTP(httptest.NewRecorder(), newRequest(t, http.MethodPost, "/v1/upstream/x"))

	ev := log.only(t)
	assert.GreaterOrEqual(t, ev.Meta.DurationMS, int64(20))
	ts, err := time.Parse(time.RFC3339, ev.TSHost)
	require.NoError(t, err)
	assert.WithinDuration(t, before, ts, 15*time.Millisecond, "the time is the start of the request")
}

func TestAuditRecordsOneEventPerOutcome(t *testing.T) {
	reply := func(status int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
	}
	for _, tc := range []struct {
		name     string
		upstream http.Handler
		method   string
		target   string
		body     io.Reader
		status   int
		class    string
		cache    string
		oversize bool
	}{
		{name: "upstream 4xx", upstream: reply(http.StatusTooManyRequests), status: http.StatusTooManyRequests, cache: cache.Miss},
		{name: "upstream 5xx", upstream: reply(http.StatusInternalServerError), status: http.StatusInternalServerError, cache: cache.Miss},
		{name: "timeout", upstream: sleepyUpstream(t, false), status: http.StatusGatewayTimeout, class: audit.ErrorTimeout, cache: cache.Miss},
		{name: "unreachable", upstream: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }), status: http.StatusBadGateway, class: audit.ErrorUnreachable, cache: cache.Miss},
		{name: "invalid path", target: "/v1/upstream/%2e%2e/admin", status: http.StatusBadRequest, class: audit.ErrorInvalidRequest, cache: cache.Bypass},
		{name: "unreadable body", body: io.MultiReader(strings.NewReader("x"), errReader{}), status: http.StatusBadRequest, class: audit.ErrorInvalidRequest, cache: cache.Bypass},
		{name: "oversize body", body: strings.NewReader(strings.Repeat("x", 2<<10)), status: http.StatusOK, cache: cache.Bypass, oversize: true},
		{name: "unknown route", method: http.MethodGet, target: "/nope", status: http.StatusNotFound, cache: cache.Bypass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log eventLog
			upstream := tc.upstream
			if upstream == nil {
				upstream = reply(http.StatusOK)
			}
			method, target := tc.method, tc.target
			if method == "" {
				method = http.MethodPost
			}
			if target == "" {
				target = "/v1/upstream/v1/messages"
			}
			req := httptest.NewRequestWithContext(t.Context(), method, target, tc.body)
			req.Header.Set(auth.Header, testKey)

			w, aborted := serveAborted(newAuditProxy(t, upstream, &log), req)

			assert.False(t, aborted)
			assert.Equal(t, tc.status, w.Code)
			ev := log.only(t)
			assert.Equal(t, tc.status, ev.Meta.Status)
			assert.Equal(t, tc.class, ev.Meta.ErrorClass)
			assert.Equal(t, tc.cache, ev.Meta.Cache)
			assert.Equal(t, tc.oversize, ev.Meta.Oversize)
			assert.EqualValues(t, w.Body.Len(), ev.Meta.Bytes)
			assert.False(t, ev.Meta.Tokens.Reported)
		})
	}
}

// errReader fails on the first read.
type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("malformed chunk") }

func TestAuditIgnoresRequestsWithoutIdentity(t *testing.T) {
	var log eventLog
	engine := newAuditProxy(t, fakeUpstream, &log)
	for _, target := range []string{"/v1/upstream/v1/messages", "/nope"} {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, target, nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	}
	assert.Empty(t, log.all())
}

func TestAuditRecordsAbortMidStream(t *testing.T) {
	var log eventLog
	piece := "data: {\"message\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n"
	engine := newAuditProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, piece)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}), &log)

	_, aborted := serveAborted(engine, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"stream":true}`))

	assert.True(t, aborted)
	ev := log.only(t)
	assert.Equal(t, http.StatusOK, ev.Meta.Status)
	assert.Equal(t, audit.ErrorUnreachable, ev.Meta.ErrorClass)
	assert.EqualValues(t, len(piece), ev.Meta.Bytes)
	assert.Equal(t, audit.TokenUsage{Input: 3, Output: 1, Total: 4, Incomplete: true, Reported: true}, ev.Meta.Tokens)
}

func TestAuditRecordsCallerThatHangsUp(t *testing.T) {
	t.Run("before the response", func(t *testing.T) {
		var log eventLog
		ctx, leave := context.WithCancel(t.Context())
		engine := newAuditServer(t, tripFunc(func(context.Context) (cache.Outcome, error) {
			leave()
			return cache.Outcome{Status: cache.Miss}, context.Canceled
		}), "http://upstream.example", &log)

		engine.ServeHTTP(httptest.NewRecorder(), newBodyRequest(t, http.MethodPost, "/v1/upstream/x", `{}`).WithContext(ctx))

		ev := log.only(t)
		assert.Equal(t, http.StatusRequestTimeout, ev.Meta.Status)
		assert.Equal(t, audit.ErrorCanceled, ev.Meta.ErrorClass)
	})
	t.Run("during the response", func(t *testing.T) {
		// Cancelling the upstream request can look like a clean end.
		var log eventLog
		ctx, leave := context.WithCancel(t.Context())
		engine := newAuditServer(t, tripFunc(func(context.Context) (cache.Outcome, error) {
			body := hangUpBody{strings.NewReader("par"), leave}
			return cache.Outcome{Response: &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body}, Status: cache.Miss}, nil
		}), "http://upstream.example", &log)

		engine.ServeHTTP(httptest.NewRecorder(), newBodyRequest(t, http.MethodPost, "/v1/upstream/x", `{}`).WithContext(ctx))

		ev := log.only(t)
		assert.Equal(t, http.StatusOK, ev.Meta.Status)
		assert.Equal(t, audit.ErrorCanceled, ev.Meta.ErrorClass)
		assert.True(t, ev.Meta.Tokens.Incomplete)
	})
}

// cutWriter is a caller that leaves after the first piece of the response.
type cutWriter struct {
	*httptest.ResponseRecorder
	leave context.CancelFunc
}

func (w cutWriter) Write(p []byte) (int, error) {
	if w.Body.Len() > 0 {
		w.leave()
		return 0, errors.New("broken pipe")
	}
	return w.ResponseRecorder.Write(p)
}

func TestAuditCountsSharedCallWhenItsOwnerLeavesMidResponse(t *testing.T) {
	var log eventLog
	reply := `{"data":"` + strings.Repeat("x", 200<<10) + `","usage":{"input_tokens":3,"output_tokens":4}}`
	engine := newAuditProxy(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, reply)
	}), &log)
	ctx, leave := context.WithCancel(t.Context())
	w := cutWriter{httptest.NewRecorder(), leave}

	assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/embeddings", `{}`).WithContext(ctx))
	})

	ev := log.only(t)
	assert.Equal(t, audit.ErrorCanceled, ev.Meta.ErrorClass)
	assert.EqualValues(t, w.Body.Len(), ev.Meta.Bytes)
	assert.Less(t, w.Body.Len(), len(reply))
	assert.Equal(t, audit.TokenUsage{Input: 3, Output: 4, Total: 7, Reported: true}, ev.Meta.Tokens)
}

func TestAuditRecordsCallerThatHangsUpDuringTheUpload(t *testing.T) {
	// The body limit of the server is 1 KiB, so the second body is streamed.
	for name, size := range map[string]int{"buffered body": 1000, "oversize body": 100 << 10} {
		t.Run(name, func(t *testing.T) {
			var log eventLog
			proxie := httptest.NewServer(newAuditProxy(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
			}), &log))
			t.Cleanup(proxie.Close)
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", proxie.Listener.Addr().String())
			require.NoError(t, err)
			_, err = fmt.Fprintf(conn, "POST /v1/upstream/x HTTP/1.1\r\nHost: p\r\n%s: %s\r\nContent-Length: %d\r\n\r\n%s",
				auth.Header, testKey, size, strings.Repeat("x", size/2))
			require.NoError(t, err)
			require.NoError(t, conn.Close())

			require.Eventually(t, func() bool { return len(log.all()) == 1 }, 5*time.Second, 5*time.Millisecond)
			ev := log.only(t)
			assert.Equal(t, http.StatusRequestTimeout, ev.Meta.Status)
			assert.Equal(t, audit.ErrorCanceled, ev.Meta.ErrorClass)
		})
	}
}

func TestAuditMarksTokensTheRequestDidNotSpend(t *testing.T) {
	for name, tc := range map[string]struct {
		method string
		shared bool
		want   bool
	}{
		"own call":        {method: http.MethodPost},
		"shared response": {method: http.MethodPost, shared: true, want: true},
		"stored result":   {method: http.MethodGet, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			var log eventLog
			engine := newAuditServer(t, tripFunc(func(context.Context) (cache.Outcome, error) {
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(usageReply))}
				return cache.Outcome{Response: resp, Status: cache.Miss, Shared: tc.shared}, nil
			}), "http://upstream.example", &log)

			engine.ServeHTTP(httptest.NewRecorder(), newRequest(t, tc.method, "/v1/upstream/x"))

			tokens := log.only(t).Meta.Tokens
			assert.True(t, tokens.Reported)
			assert.Equal(t, tc.want, tokens.Repeated)
		})
	}
}

func TestAuditRecordsPanicAs500(t *testing.T) {
	var log eventLog
	engine := newAuditServer(t, tripFunc(func(context.Context) (cache.Outcome, error) { panic("bug") }), "http://upstream.example", &log)

	w, _ := serveAborted(engine, newRequest(t, http.MethodPost, "/v1/upstream/x"))

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, http.StatusInternalServerError, log.only(t).Meta.Status)
}

func TestAuditFailureDoesNotChangeTheResponse(t *testing.T) {
	engine := newAuditProxy(t, fakeUpstream, brokenEmitter{})
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, newRequest(t, http.MethodPost, "/v1/upstream/x"))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "ok", w.Body.String())

	_, aborted := serveAborted(newAuditProxy(t, sleepyUpstream(t, true), brokenEmitter{}),
		newBodyRequest(t, http.MethodPost, "/v1/upstream/x", `{"stream":true}`))
	assert.True(t, aborted, "a cut connection stays cut")
}

func TestAuditRecordsSpendOfAbandonedCallOnce(t *testing.T) {
	var log eventLog
	started, finish := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started) // a second call would panic here
		<-finish
		_, _ = io.WriteString(w, usageReply)
	}))
	t.Cleanup(srv.Close)
	defer release()
	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{Timeout: defaultTimeout}), cache.LayerOptions{
		TTL: time.Hour, MaxEntryBytes: defaultMaxEntryBytes,
	})
	engine := newAuditServer(t, layer, srv.URL, &log)
	ctx, leave := context.WithCancel(t.Context())
	var callers sync.WaitGroup
	for range 2 {
		req := newBodyRequest(t, http.MethodPost, "/v1/openai/v1/chat/completions?key=secret", `{"model":"gpt-x"}`).WithContext(ctx)
		callers.Go(func() { engine.ServeHTTP(httptest.NewRecorder(), req) })
	}

	<-started
	leave()
	callers.Wait()
	for _, ev := range log.all() {
		assert.Equal(t, audit.TypeHTTPRequest, ev.Type)
		assert.Equal(t, http.StatusRequestTimeout, ev.Meta.Status)
		assert.False(t, ev.Meta.Tokens.Reported)
	}
	require.Len(t, log.all(), 2)
	release()

	require.Eventually(t, func() bool { return len(log.all()) == 3 }, 5*time.Second, 5*time.Millisecond)
	call := log.all()[2]
	assert.Equal(t, audit.TypeUpstreamCall, call.Type)
	assert.Equal(t, "org-1", call.TenantID)
	assert.Equal(t, "app-1", call.AgentID)
	assert.Equal(t, "/v1/openai/v1/chat/completions", call.Meta.Path)
	assert.Equal(t, "gpt-x", call.Meta.Model)
	assert.Equal(t, audit.ProviderOpenAI, call.Meta.Provider)
	assert.Equal(t, http.StatusOK, call.Meta.Status)
	assert.Equal(t, cache.Miss, call.Meta.Cache)
	assert.Empty(t, call.Meta.ErrorClass)
	assert.EqualValues(t, len(usageReply), call.Meta.Bytes)
	assert.Equal(t, audit.TokenUsage{Input: 3, Output: 4, Total: 7, Reported: true}, call.Meta.Tokens)

	engine.ServeHTTP(httptest.NewRecorder(), newBodyRequest(t, http.MethodPost, "/v1/openai/v1/chat/completions?key=secret", `{"model":"gpt-x"}`))
	hit := log.all()[3]
	assert.Equal(t, cache.Hit, hit.Meta.Cache)
	assert.True(t, hit.Meta.Tokens.Repeated)
}
