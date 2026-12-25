package server_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/schmenniooo/proxie/internal/server"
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
	assert.Equal(t, auth.Identity{TenantID: testCustomerID, AgentID: "acme"}, id)
	assert.Equal(t, map[string]string{"tenant_id": testCustomerID, "agent_id": "acme"}, id.Meta())
}

func TestIdentityIndependentOfPath(t *testing.T) {
	r := newServer(t, slog.New(slog.DiscardHandler))
	got := map[string]auth.Identity{}
	record := func(c *gin.Context) {
		id, ok := server.IdentityFrom(c)
		require.True(t, ok)
		got[c.Request.URL.Path] = id
	}
	r.GET("/echo", record)
	// Provider-style paths are not routed yet; identity is still taken
	// from the key, so registering them here is enough to observe it.
	r.GET("/v1/openai/v1/chat/completions", record)
	r.GET("/v1/anthropic/v1/messages", record)
	r.GET("/v1/gemini/v1/models", record)

	for _, path := range []string{
		"/echo",
		"/v1/openai/v1/chat/completions",
		"/v1/anthropic/v1/messages",
		"/v1/gemini/v1/models",
	} {
		w := httptest.NewRecorder()
		req := newRequest(t, http.MethodGet, path)
		r.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code, path)
	}

	want := auth.Identity{TenantID: testCustomerID, AgentID: "acme"}
	for path, id := range got {
		assert.Equal(t, want, id, path)
	}
	assert.Len(t, got, 4)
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
	a, err := auth.New(tenants, testCustomerID)
	require.NoError(t, err)
	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{Timeout: defaultTimeout}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	r := server.New(discard(), a, layer, defaultMaxRequestBytes, server.NewMetrics())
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
	assert.Equal(t, auth.Identity{TenantID: testCustomerID, AgentID: "gamma"}, id)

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
