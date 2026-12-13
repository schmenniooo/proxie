package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captured is what the upstream received.
type captured struct {
	mu     sync.Mutex
	path   string
	query  string
	header http.Header
	body   string
}

func (c *captured) handler(status int, respBody string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.path, c.query, c.header, c.body = r.URL.Path, r.URL.RawQuery, r.Header.Clone(), string(b)
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "r1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	})
}

func newBodyRequest(t *testing.T, method, target, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	req.Header.Set(auth.Header, testKey)
	return req
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestProxyForwardsRequest(t *testing.T) {
	var c captured
	w := httptest.NewRecorder()
	req := newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages?x=1", `{"model":"m"}`)
	req.Header.Set("Authorization", "Bearer provider-key")

	newServerWithUpstream(t, discard(), c.handler(http.StatusCreated, `{"id":"1"}`), defaultTimeout, defaultMaxRequestBytes).
		ServeHTTP(w, req)

	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Equal(t, "/v1/messages", c.path)
	assert.Equal(t, "x=1", c.query)
	assert.JSONEq(t, `{"model":"m"}`, c.body)
	assert.Equal(t, "Bearer provider-key", c.header.Get("Authorization"))
	assert.Empty(t, c.header.Values(auth.Header))
	assert.Equal(t, http.StatusCreated, w.Code)
	assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
	assert.Equal(t, "r1", w.Header().Get("X-Request-Id"))
	assert.JSONEq(t, `{"id":"1"}`, w.Body.String())
}

func TestProxyPassesUpstreamErrors(t *testing.T) {
	var c captured
	w := httptest.NewRecorder()

	newServerWithUpstream(t, discard(), c.handler(http.StatusTooManyRequests, `{"error":"slow down"}`), defaultTimeout, defaultMaxRequestBytes).
		ServeHTTP(w, newRequest(t, http.MethodPost, "/v1/upstream/v1/messages"))

	assert.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
	assert.JSONEq(t, `{"error":"slow down"}`, w.Body.String())
}

func TestProxyForwardsOversizeBody(t *testing.T) {
	var c captured
	body := strings.Repeat("x", 25)
	w := httptest.NewRecorder()

	newServerWithUpstream(t, discard(), c.handler(http.StatusOK, "{}"), defaultTimeout, 10).
		ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", body))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Equal(t, body, c.body)
}

func TestProxyRejectsDotSegments(t *testing.T) {
	var c captured
	w := httptest.NewRecorder()

	newServerWithUpstream(t, discard(), c.handler(http.StatusOK, "{}"), defaultTimeout, defaultMaxRequestBytes).
		ServeHTTP(w, newRequest(t, http.MethodGet, "/v1/upstream/%2e%2e/admin"))

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
	assert.JSONEq(t, `{"error":"invalid request path"}`, w.Body.String())
	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Empty(t, c.path)
}

// sleepyUpstream optionally sends part of a response, then sleeps until the
// test ends or 500ms pass.
func sleepyUpstream(t *testing.T, partial bool) http.Handler {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if partial {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "0123456789")
			w.(http.Flusher).Flush()
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-done:
		}
	})
}

func TestProxyUpstreamTimeoutReturns504(t *testing.T) {
	w := httptest.NewRecorder()

	newServerWithUpstream(t, discard(), sleepyUpstream(t, false), 50*time.Millisecond, defaultMaxRequestBytes).
		ServeHTTP(w, newRequest(t, http.MethodPost, "/v1/upstream/v1/messages"))

	assert.Equal(t, http.StatusGatewayTimeout, w.Code)
	assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
	assert.JSONEq(t, `{"error":"upstream timeout"}`, w.Body.String())
}

func TestProxyUpstreamDownReturns502(t *testing.T) {
	logger, buf := bufferLogger()
	w := httptest.NewRecorder()

	newServerWithURL(t, logger, "http://127.0.0.1:1/?key=s3cret", defaultTimeout, defaultMaxRequestBytes).
		ServeHTTP(w, newRequest(t, http.MethodPost, "/v1/upstream/v1/messages"))

	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
	assert.JSONEq(t, `{"error":"upstream unavailable"}`, w.Body.String())
	assert.Contains(t, buf.String(), `"msg":"upstream request failed"`)
	assert.Contains(t, buf.String(), `"tenant":"acme"`)
	assert.NotContains(t, buf.String(), "s3cret")
}

func TestProxyTimeoutMidBodyBreaksConnection(t *testing.T) {
	engine := newServerWithUpstream(t, discard(), sleepyUpstream(t, true), 50*time.Millisecond, defaultMaxRequestBytes)
	proxie := httptest.NewServer(engine)
	t.Cleanup(proxie.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxie.URL+"/v1/upstream/v1/x", nil)
	require.NoError(t, err)
	req.Header.Set(auth.Header, testKey)

	// Depending on buffering, the cut shows up before the headers or while
	// reading the body. Either way the caller must see an error, never a
	// clean end.
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		_, err = io.ReadAll(resp.Body)
	}

	assert.Error(t, err)
}

func TestProxyPassesEmptyUpstream404(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusNotFound)
	})
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			w := httptest.NewRecorder()

			newServerWithUpstream(t, discard(), upstream, defaultTimeout, defaultMaxRequestBytes).
				ServeHTTP(w, newRequest(t, method, "/v1/upstream/v1/missing"))

			assert.Equal(t, http.StatusNotFound, w.Code)
			assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
			assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
			assert.Empty(t, w.Body.String())
		})
	}
}

func TestProxyCallerGoneLogs408(t *testing.T) {
	logger, buf := bufferLogger()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := newRequest(t, http.MethodPost, "/v1/upstream/v1/messages").WithContext(ctx)

	newServer(t, logger).ServeHTTP(httptest.NewRecorder(), req)

	assert.Contains(t, buf.String(), `"status":408`)
	assert.NotContains(t, buf.String(), `"status":404`)
}

func TestProxyStripsPrefixAndKeepsEncoding(t *testing.T) {
	var (
		mu  sync.Mutex
		uri string
	)
	upstream := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		uri = r.RequestURI
	})

	newServerWithUpstream(t, discard(), upstream, defaultTimeout, defaultMaxRequestBytes).
		ServeHTTP(httptest.NewRecorder(), newRequest(t, http.MethodGet, "/v1/upstream/files/a%2Fb?x=1"))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "/files/a%2Fb?x=1", uri)
}

func TestProxyReplaysCachedPost(t *testing.T) {
	var calls int
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Empty(t, r.Header.Values(cache.Header))
		w.Header().Set("X-Request-Id", "r1")
		_, _ = io.WriteString(w, `{"id":"1"}`)
	})
	engine := newServerWithUpstream(t, discard(), upstream, defaultTimeout, defaultMaxRequestBytes)
	bodies := []string{`{"b":1,"a":2}`, `{"a":2,"b": 1}`}
	for i, want := range []string{cache.Miss, cache.Hit} {
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", bodies[i]))

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, want, w.Header().Get(cache.Header))
		assert.Equal(t, "r1", w.Header().Get("X-Request-Id"))
		assert.JSONEq(t, `{"id":"1"}`, w.Body.String())
	}
	assert.Equal(t, 1, calls)
}

func TestProxyBypassSkipsCache(t *testing.T) {
	var calls int
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Empty(t, r.Header.Values(cache.Header))
		_, _ = io.WriteString(w, "v"+string(rune('0'+calls)))
	})
	engine := newServerWithUpstream(t, discard(), upstream, defaultTimeout, defaultMaxRequestBytes)
	send := func(bypass string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"a":1}`)
		if bypass != "" {
			req.Header.Set(cache.Header, bypass)
		}
		engine.ServeHTTP(w, req)
		return w
	}

	first, second, third := send(""), send("bypass"), send("")

	assert.Equal(t, cache.Miss, first.Header().Get(cache.Header))
	assert.Equal(t, "v1", first.Body.String())
	assert.Equal(t, cache.Bypass, second.Header().Get(cache.Header))
	assert.Equal(t, "v2", second.Body.String())
	assert.Equal(t, cache.Hit, third.Header().Get(cache.Header))
	assert.Equal(t, "v1", third.Body.String())
	assert.Equal(t, 2, calls)
}

func TestProxyDoesNotCacheUpstreamErrorOrGet(t *testing.T) {
	t.Run("upstream error", func(t *testing.T) {
		var calls int
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			http.Error(w, "nope", http.StatusBadGateway)
		})
		engine := newServerWithUpstream(t, discard(), upstream, defaultTimeout, defaultMaxRequestBytes)
		for range 2 {
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{}`))
			assert.Equal(t, http.StatusBadGateway, w.Code)
			assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
		}
		assert.Equal(t, 2, calls)
	})

	t.Run("GET", func(t *testing.T) {
		var calls int
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			_, _ = io.WriteString(w, "ok")
		})
		engine := newServerWithUpstream(t, discard(), upstream, defaultTimeout, defaultMaxRequestBytes)
		for range 2 {
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, newRequest(t, http.MethodGet, "/v1/upstream/v1/models"))
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
			assert.Equal(t, "ok", w.Body.String())
		}
		assert.Equal(t, 2, calls)
	})
}

type pingFunc func(context.Context) error

func (f pingFunc) Ping(ctx context.Context) error { return f(ctx) }

func adminConfig(t *testing.T) *config.Config {
	t.Helper()
	upstream := mustParseURL(t, "https://user:upstreamsecret@api.example.com/v1?key=querysecret")
	zeta := mustParseURL(t, "http://10.0.0.5:8000")
	redisURL := mustParseURL(t, "redis://user:urlsecret@cache:6379/0")
	return &config.Config{
		RedisURL:               config.URL{URL: redisURL},
		RedisPassword:          "envsecret",
		CacheTTL:               time.Hour,
		IgnoreFields:           []string{},
		KeyHeaders:             config.DefaultKeyHeaders,
		MaxRequestBytes:        10,
		MaxEntryBytes:          10,
		Addr:                   ":8080",
		AdminAddr:              ":9090",
		UpstreamTimeout:        time.Second,
		StreamFirstByteTimeout: time.Second,
		StreamIdleTimeout:      time.Second,
		RedisTimeout:           200 * time.Millisecond,
		ShutdownTimeout:        time.Second,
		Log:                    config.Log{Level: slog.LevelInfo, Format: "json"},
		Tenants: map[string]config.Tenant{
			"zeta": {Name: "zeta", Keys: []string{"zetasecret"}, UpstreamURL: zeta},
			"acme": {Name: "acme", Keys: []string{"keysecret1", "keysecret2"}, UpstreamURL: upstream},
		},
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

func newAdmin(t *testing.T, logger *slog.Logger, metrics *server.Metrics, ping server.Pinger, timeout time.Duration) *gin.Engine {
	t.Helper()
	if logger == nil {
		logger = discard()
	}
	if metrics == nil {
		metrics = server.NewMetrics()
	}
	if ping == nil {
		ping = pingFunc(func(context.Context) error { return nil })
	}
	if timeout == 0 {
		timeout = time.Second
	}
	return server.NewAdmin(logger, server.AdminOptions{
		Config:       adminConfig(t),
		Pinger:       ping,
		RedisTimeout: timeout,
		Metrics:      metrics,
	})
}

func adminGet(t *testing.T, engine *gin.Engine, target string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	engine.ServeHTTP(w, req)
	return w
}

func TestHealthzIsOpenAndDoesNotCheckRedis(t *testing.T) {
	engine := newAdmin(t, nil, nil, pingFunc(func(context.Context) error {
		t.Fatal("healthz checked redis")
		return nil
	}), 0)
	w := adminGet(t, engine, "/healthz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"ok"}`, w.Body.String())
	assert.Empty(t, w.Header().Get(cache.Header))
}

func TestReadyzReportsRedisUp(t *testing.T) {
	logger, buf := bufferLogger()
	w := adminGet(t, newAdmin(t, logger, nil, nil, 0), "/readyz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"ok","redis":"up"}`, w.Body.String())
	assert.NotContains(t, buf.String(), "redis unreachable")
}

func TestReadyzDegradedWhenRedisIsDown(t *testing.T) {
	logger, buf := bufferLogger()
	w := adminGet(t, newAdmin(t, logger, nil, pingFunc(func(context.Context) error {
		return errors.New("dial redis://:supersecret@cache:6379: connection refused")
	}), 0), "/readyz?key=querysecret")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"degraded","redis":"down"}`, w.Body.String())
	assert.Contains(t, buf.String(), "redis unreachable")
	assert.NotContains(t, w.Body.String()+buf.String(), "supersecret")
	assert.NotContains(t, w.Body.String()+buf.String(), "querysecret")
}

func TestReadyzBoundsThePing(t *testing.T) {
	const timeout = 80 * time.Millisecond
	var remaining time.Duration
	ping := pingFunc(func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("no deadline")
		}
		remaining = time.Until(deadline)
		<-ctx.Done()
		return ctx.Err()
	})
	start := time.Now()
	w := adminGet(t, newAdmin(t, nil, nil, ping, timeout), "/readyz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"degraded","redis":"down"}`, w.Body.String())
	assert.Less(t, time.Since(start), time.Second)
	assert.Greater(t, remaining, time.Duration(0))
	assert.LessOrEqual(t, remaining, timeout)
}

func TestAdminEndpointsNeedNoKeyAndAreReadOnly(t *testing.T) {
	engine := newAdmin(t, nil, nil, nil, 0)
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/config", "/tenants"} {
		t.Run("get "+path, func(t *testing.T) {
			w := adminGet(t, engine, path)
			assert.Equal(t, http.StatusOK, w.Code)
			assert.NotContains(t, w.Body.String(), "proxie key")
		})
		t.Run("post "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{"x":1}`))
			engine.ServeHTTP(w, req)
			assert.Equal(t, http.StatusNotFound, w.Code)
			assert.NotContains(t, w.Body.String(), `"status":"ok"`)
		})
	}
}

func TestAdminUnknownPathIs404(t *testing.T) {
	w := adminGet(t, newAdmin(t, nil, nil, nil, 0), "/nope")

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.JSONEq(t, `{"error":"not found"}`, w.Body.String())
}

func TestAdminAccessLogOmitsQuery(t *testing.T) {
	logger, buf := bufferLogger()
	w := adminGet(t, newAdmin(t, logger, nil, nil, 0), "/healthz?key=querysecret")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, buf.String(), `"path":"/healthz"`)
	assert.Contains(t, buf.String(), `"status":200`)
	assert.NotContains(t, buf.String(), "querysecret")
}

func TestAdminRecoveryDoesNotLogHeaders(t *testing.T) {
	logger, buf := bufferLogger()
	engine := newAdmin(t, logger, nil, nil, 0)
	engine.GET("/panic", func(*gin.Context) { panic("boom") })
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/panic", nil)
	req.Header.Set("X-Api-Key", "apisecret")

	engine.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, buf.String(), `"msg":"panic recovered"`)
	assert.NotContains(t, buf.String(), "apisecret")
}

func TestConfigEndpointMatchesMaskedJSON(t *testing.T) {
	cfg := adminConfig(t)
	engine := server.NewAdmin(discard(), server.AdminOptions{
		Config:       cfg,
		Pinger:       pingFunc(func(context.Context) error { return nil }),
		RedisTimeout: time.Second,
		Metrics:      server.NewMetrics(),
	})
	var want bytes.Buffer
	require.NoError(t, cfg.WriteMaskedJSON(&want))

	w := adminGet(t, engine, "/config")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "application/json")
	assert.Equal(t, want.String(), w.Body.String())
}

func TestTenantsListsCountsAndRedactedUpstreams(t *testing.T) {
	cfg := adminConfig(t)
	w := adminGet(t, newAdmin(t, nil, nil, nil, 0), "/tenants")

	assert.Equal(t, http.StatusOK, w.Code)
	var got []map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, []map[string]any{
		{
			"name":         "acme",
			"keys":         float64(2),
			"upstream_url": config.RedactURL(cfg.Tenants["acme"].UpstreamURL),
		},
		{
			"name":         "zeta",
			"keys":         float64(1),
			"upstream_url": config.RedactURL(cfg.Tenants["zeta"].UpstreamURL),
		},
	}, got)
}

func TestAdminConfigAndTenantsHideSecrets(t *testing.T) {
	engine := newAdmin(t, nil, nil, nil, 0)
	sum := sha256.Sum256([]byte("keysecret1"))
	hash := hex.EncodeToString(sum[:])
	for _, path := range []string{"/config", "/tenants", "/healthz", "/readyz", "/metrics"} {
		body := adminGet(t, engine, path+"?key=querysecret").Body.String()
		for _, secret := range []string{"keysecret1", "keysecret2", "zetasecret", "upstreamsecret", "querysecret", "urlsecret", "envsecret", hash} {
			assert.NotContains(t, body, secret, path)
		}
	}
}
