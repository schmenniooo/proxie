package server_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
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

// *cache.Redis is what serve passes to the admin listener.
var _ server.Pinger = (*cache.Redis)(nil)

// testKey is the proxie key of tenant "acme" in newServer.
const testKey = "acme-key"

const (
	defaultTimeout         = 120 * time.Second
	defaultMaxRequestBytes = 10485760
	defaultMaxEntryBytes   = 10485760
)

// memCache is an in-memory cache so server tests can exercise hit and miss
// without Redis.
type memCache struct {
	mu sync.Mutex
	m  map[string][]byte
}

func newMemCache() *memCache { return &memCache{m: map[string][]byte{}} }

func (m *memCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.m[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), v...), true, nil
}

func (m *memCache) Set(_ context.Context, key string, val []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m[key] = append([]byte(nil), val...)
	return nil
}

func (m *memCache) Ping(context.Context) error { return nil }
func (m *memCache) Close() error               { return nil }

// fakeUpstream answers 200 "ok" on every path except /nope, which answers
// 404 "not found".
var fakeUpstream = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/nope" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	_, _ = io.WriteString(w, "ok")
})

// newServer returns the engine with one tenant, "acme", using testKey and
// forwarding to fakeUpstream.
func newServer(t *testing.T, logger *slog.Logger) *gin.Engine {
	t.Helper()
	return newServerWithUpstream(t, logger, fakeUpstream, defaultTimeout, defaultMaxRequestBytes)
}

// newServerWithUpstream returns the engine with tenant "acme" forwarding to
// a test server running upstream.
func newServerWithUpstream(t *testing.T, logger *slog.Logger, upstream http.Handler, timeout time.Duration, maxRequestBytes int64) *gin.Engine {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	return newServerWithMetrics(t, logger, srv.URL, timeout, maxRequestBytes, nil)
}

// newStreamEngine returns the engine with stream timeouts and a stored-entry
// limit. A zero maxEntry uses the default. Stream timeouts of zero keep the
// single upstream timeout, which is how newServerWithURL behaves.
func newStreamEngine(t *testing.T, upstream http.Handler, timeout, first, idle time.Duration, maxEntry int64) *gin.Engine {
	t.Helper()
	if maxEntry == 0 {
		maxEntry = defaultMaxEntryBytes
	}
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	a, err := auth.New(map[string]config.Tenant{"acme": {Name: "acme", Keys: []string{testKey}, UpstreamURL: u}})
	require.NoError(t, err)
	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{
		Timeout:                timeout,
		StreamFirstByteTimeout: first,
		StreamIdleTimeout:      idle,
	}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: maxEntry,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	return server.New(discard(), a, layer, defaultMaxRequestBytes, server.NewMetrics(), nil)
}

// newServerWithURL returns the engine with tenant "acme" forwarding to
// rawURL.
func newServerWithURL(t *testing.T, logger *slog.Logger, rawURL string, timeout time.Duration, maxRequestBytes int64) *gin.Engine {
	t.Helper()
	return newServerWithMetrics(t, logger, rawURL, timeout, maxRequestBytes, nil)
}

// newServerWithMetrics is newServerWithURL with a shared metrics registry.
// A nil metrics still records, on a registry the caller cannot see.
func newServerWithMetrics(t *testing.T, logger *slog.Logger, rawURL string, timeout time.Duration, maxRequestBytes int64, metrics *server.Metrics) *gin.Engine {
	t.Helper()
	if metrics == nil {
		metrics = server.NewMetrics()
	}
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	a, err := auth.New(map[string]config.Tenant{"acme": {Name: "acme", Keys: []string{testKey}, UpstreamURL: u}})
	require.NoError(t, err)
	layer := cache.NewLayer(logger, newMemCache(), proxy.New(proxy.Options{Timeout: timeout}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	return server.New(logger, a, layer, maxRequestBytes, metrics, nil)
}

// newPassThroughServer returns the engine with tenant "acme" forwarding to
// rawURL without a cache. Every proxied response is a bypass.
func newPassThroughServer(t *testing.T, logger *slog.Logger, rawURL string, timeout time.Duration, maxRequestBytes int64, metrics *server.Metrics) *gin.Engine {
	t.Helper()
	if metrics == nil {
		metrics = server.NewMetrics()
	}
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	a, err := auth.New(map[string]config.Tenant{"acme": {Name: "acme", Keys: []string{testKey}, UpstreamURL: u}})
	require.NoError(t, err)
	fwd := proxy.New(proxy.Options{Timeout: timeout})
	return server.New(logger, a, server.NewPassThrough(fwd), maxRequestBytes, metrics, nil)
}

// newServerWithBuiltIns returns the engine whose built-in provider prefixes
// point at builtIns. An empty customURL leaves the tenant without an
// upstream, so provider prefixes use the built-in hosts.
func newServerWithBuiltIns(t *testing.T, customURL string, builtIns map[string]string) *gin.Engine {
	t.Helper()
	tenant := config.Tenant{Name: "acme", Keys: []string{testKey}}
	if customURL != "" {
		u, err := url.Parse(customURL)
		require.NoError(t, err)
		tenant.UpstreamURL = u
	}
	a, err := auth.New(map[string]config.Tenant{"acme": tenant})
	require.NoError(t, err)
	parsed := map[string]*url.URL{}
	for prefix, raw := range builtIns {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		parsed[prefix] = u
	}
	layer := cache.NewLayer(discard(), newMemCache(), proxy.New(proxy.Options{Timeout: defaultTimeout}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	return server.NewWithBuiltIns(discard(), a, layer, defaultMaxRequestBytes, server.NewMetrics(), nil, parsed)
}

// newRequest returns a request that carries testKey.
func newRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, nil)
	req.Header.Set(auth.Header, testKey)
	return req
}

func TestUnknownRouteGetsUpstream404(t *testing.T) {
	w := httptest.NewRecorder()
	req := newRequest(t, http.MethodGet, "/v1/upstream/nope")

	newServer(t, slog.New(slog.DiscardHandler)).ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "not found\n", w.Body.String())
}

func TestUnknownRouteWithoutKeyReturns401(t *testing.T) {
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nope", nil)

	newServer(t, slog.New(slog.DiscardHandler)).ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
}
