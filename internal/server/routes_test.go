package server_test

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/stretchr/testify/assert"
)

func TestEveryMethodIsProxied(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			var (
				mu   sync.Mutex
				seen string
			)
			upstream := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				seen = r.Method + " " + r.URL.Path
			})
			w := httptest.NewRecorder()

			newServerWithUpstream(t, slog.New(slog.DiscardHandler), upstream, defaultTimeout, defaultMaxRequestBytes).
				ServeHTTP(w, newRequest(t, method, "/v1/upstream/v1/x"))

			assert.Equal(t, http.StatusOK, w.Code)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, method+" /v1/x", seen)
		})
	}
}

func TestPathOutsidePrefixIsNotProxied(t *testing.T) {
	called := false
	upstream := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
	w := httptest.NewRecorder()

	newServerWithUpstream(t, slog.New(slog.DiscardHandler), upstream, defaultTimeout, defaultMaxRequestBytes).
		ServeHTTP(w, newRequest(t, http.MethodPost, "/v1/messages"))

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
	assert.JSONEq(t, `{"error":"not found"}`, w.Body.String())
	assert.False(t, called)
}

func TestProviderPrefixIsProxied(t *testing.T) {
	for _, prefix := range []string{"/v1/openai", "/v1/anthropic", "/v1/gemini"} {
		t.Run(prefix, func(t *testing.T) {
			var (
				mu   sync.Mutex
				seen string
			)
			upstream := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				seen = r.URL.Path
			})
			w := httptest.NewRecorder()

			newServerWithUpstream(t, slog.New(slog.DiscardHandler), upstream, defaultTimeout, defaultMaxRequestBytes).
				ServeHTTP(w, newRequest(t, http.MethodPost, prefix+"/v1/chat"))

			assert.Equal(t, http.StatusOK, w.Code)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, "/v1/chat", seen)
		})
	}
}

func TestProxyPortDoesNotServeAdminEndpoints(t *testing.T) {
	engine := newServer(t, slog.New(slog.DiscardHandler))
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/config", "/tenants", "/admin/tenants"} {
		t.Run(path+" without key", func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)

			engine.ServeHTTP(w, req)

			assert.Equal(t, http.StatusUnauthorized, w.Code)
			assert.NotContains(t, w.Body.String(), `"redis"`)
			assert.NotContains(t, w.Body.String(), "proxie_cache_hits_total")
		})
		t.Run(path+" with key", func(t *testing.T) {
			w := httptest.NewRecorder()

			engine.ServeHTTP(w, newRequest(t, http.MethodGet, path))

			assert.Equal(t, http.StatusNotFound, w.Code)
			assert.JSONEq(t, `{"error":"not found"}`, w.Body.String())
			assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
		})
	}
}
