package server_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/server"
	"github.com/schmenniooo/proxie/internal/usage"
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
	req.Header.Set(auth.AdminHeader, "admin-secret")

	newServerWithUpstream(t, discard(), c.handler(http.StatusCreated, `{"id":"1"}`), defaultTimeout, defaultMaxRequestBytes).
		ServeHTTP(w, req)

	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Equal(t, "/v1/messages", c.path)
	assert.Equal(t, "x=1", c.query)
	assert.JSONEq(t, `{"model":"m"}`, c.body)
	assert.Equal(t, "Bearer provider-key", c.header.Get("Authorization"))
	assert.Empty(t, c.header.Values(auth.Header))
	assert.Empty(t, c.header.Values(auth.AdminHeader))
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

func TestProxyFlushesStreamPieces(t *testing.T) {
	release := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: two\n\n")
	})
	proxie := httptest.NewServer(newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0))
	t.Cleanup(proxie.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxie.URL+"/v1/upstream/v1/messages", strings.NewReader(`{"stream":true}`))
	require.NoError(t, err)
	req.Header.Set(auth.Header, testKey)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got := make([]byte, len("data: one\n\n"))
	readDone := make(chan error, 1)
	go func() {
		_, readErr := io.ReadFull(resp.Body, got)
		readDone <- readErr
	}()
	select {
	case err := <-readDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("first piece was not delivered while the upstream held the rest")
	}
	close(release)

	rest, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "data: one\n\n", string(got))
	assert.Equal(t, "data: two\n\n", string(rest))
	assert.Equal(t, cache.Miss, resp.Header.Get(cache.Header))
}

func TestProxyReplaysStreamWithoutOriginalTiming(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, "data: 2\n\n")
	})
	engine := newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0)
	for i, want := range []string{cache.Miss, cache.Hit} {
		w := httptest.NewRecorder()
		start := time.Now()

		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"stream":true}`))

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, want, w.Header().Get(cache.Header))
		assert.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
		assert.Equal(t, "data: 1\n\ndata: 2\n\n", w.Body.String())
		if i == 0 {
			assert.GreaterOrEqual(t, time.Since(start), 250*time.Millisecond)
		} else {
			assert.Less(t, time.Since(start), 150*time.Millisecond)
		}
	}
	assert.Equal(t, int32(1), calls.Load())
}

func TestProxyStreamFirstByteTimeoutIs504(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "Text/Event-Stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-time.After(400 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: late\n\n")
	})
	engine := newStreamEngine(t, upstream, 2*time.Second, 40*time.Millisecond, 2*time.Second, 0)
	for range 2 {
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"stream":true}`))

		assert.Equal(t, http.StatusGatewayTimeout, w.Code)
		assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
		assert.JSONEq(t, `{"error":"upstream timeout"}`, w.Body.String())
	}
	assert.Equal(t, int32(2), calls.Load())
}

func TestProxyStreamIdleTimeoutIsNotCached(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		if n == 1 {
			select {
			case <-time.After(400 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		_, _ = io.WriteString(w, "data: 2\n\n")
	})
	engine := newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 40*time.Millisecond, 0)
	proxie := httptest.NewServer(engine)
	t.Cleanup(proxie.Close)
	send := func() (string, string, error) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxie.URL+"/v1/upstream/v1/messages", strings.NewReader(`{"stream":true}`))
		require.NoError(t, err)
		req.Header.Set(auth.Header, testKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", "", err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return resp.Header.Get(cache.Header), string(b), err
	}

	status, body, err := send()
	require.Error(t, err)
	assert.Equal(t, cache.Miss, status)
	assert.Equal(t, "data: 1\n\n", body)

	status, body, err = send()
	require.NoError(t, err)
	assert.Equal(t, cache.Miss, status)
	assert.Equal(t, "data: 1\n\ndata: 2\n\n", body)
	assert.Equal(t, int32(2), calls.Load())
}

func TestProxyHangUpCancelsUpstreamAndSkipsCache(t *testing.T) {
	var calls atomic.Int32
	cancelled := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n > 1 {
			_, _ = io.WriteString(w, "data: again\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(cancelled)
		case <-time.After(2 * time.Second):
		}
	})
	proxie := httptest.NewServer(newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0))
	t.Cleanup(proxie.Close)
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxie.URL+"/v1/upstream/v1/messages", strings.NewReader(`{"stream":true}`))
	require.NoError(t, err)
	req.Header.Set(auth.Header, testKey)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	buf := make([]byte, len("data: 1\n\n"))
	_, err = io.ReadFull(resp.Body, buf)
	require.NoError(t, err)
	cancel()
	_ = resp.Body.Close()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request was not cancelled")
	}

	req2, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxie.URL+"/v1/upstream/v1/messages", strings.NewReader(`{"stream":true}`))
	require.NoError(t, err)
	req2.Header.Set(auth.Header, testKey)
	resp2, err := http.DefaultClient.Do(req2)
	require.NoError(t, err)
	defer func() { _ = resp2.Body.Close() }()
	b, err := io.ReadAll(resp2.Body)
	require.NoError(t, err)
	assert.Equal(t, cache.Miss, resp2.Header.Get(cache.Header))
	assert.Equal(t, "data: again\n\n", string(b))
	assert.Equal(t, int32(2), calls.Load())
}

func TestProxyBrokenStreamIsNotCached(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: partial\n\n")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	proxie := httptest.NewServer(newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0))
	t.Cleanup(proxie.Close)
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxie.URL+"/v1/upstream/v1/messages", strings.NewReader(`{"stream":true}`))
		require.NoError(t, err)
		req.Header.Set(auth.Header, testKey)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		require.Error(t, err)
	}
	assert.Equal(t, int32(2), calls.Load())
}

func TestProxyOversizedStreamIsNotStored(t *testing.T) {
	body := strings.Repeat("x", 200)
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	})
	engine := newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 32)
	for range 2 {
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"stream":true}`))

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
		assert.Equal(t, body, w.Body.String())
	}
	assert.Equal(t, int32(2), calls.Load())
}

func TestProxyDoesNotCacheNon2xxStream(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "data: no\n\n")
	})
	engine := newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0)
	for range 2 {
		w := httptest.NewRecorder()

		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"stream":true}`))

		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
		assert.Equal(t, "data: no\n\n", w.Body.String())
	}
	assert.Equal(t, int32(2), calls.Load())
}

func TestProxyLongStreamOutlivesUpstreamTimeout(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, piece := range []string{"a", "b", "c", "d", "e"} {
			_, _ = io.WriteString(w, piece)
			w.(http.Flusher).Flush()
			time.Sleep(40 * time.Millisecond)
		}
	})
	proxie := httptest.NewServer(newStreamEngine(t, upstream, 70*time.Millisecond, time.Second, time.Second, 0))
	t.Cleanup(proxie.Close)
	send := func() (int, string, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, proxie.URL+"/v1/upstream/v1/messages", strings.NewReader(`{"stream":true}`))
		require.NoError(t, err)
		req.Header.Set(auth.Header, testKey)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, resp.Header.Get(cache.Header), string(b)
	}

	code, status, body := send()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, cache.Miss, status)
	assert.Equal(t, "abcde", body)

	code, status, body = send()
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, cache.Hit, status)
	assert.Equal(t, "abcde", body)
	assert.Equal(t, int32(1), calls.Load())
}

func TestPassThroughForwardsWithoutCaching(t *testing.T) {
	var calls atomic.Int32
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Empty(t, r.Header.Values(cache.Header))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"1"}`)
	})
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	engine := newPassThroughServer(t, discard(), srv.URL, defaultTimeout, defaultMaxRequestBytes, nil)

	post := func() *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"model":"m"}`))
		return w
	}

	first, second := post(), post()
	assert.Equal(t, http.StatusOK, first.Code)
	assert.Equal(t, cache.Bypass, first.Header().Get(cache.Header))
	assert.JSONEq(t, `{"id":"1"}`, first.Body.String())
	assert.Equal(t, http.StatusOK, second.Code)
	assert.Equal(t, cache.Bypass, second.Header().Get(cache.Header))
	assert.Equal(t, int32(2), calls.Load())
}

func TestProviderPrefixStripsPrefixAndForwardsHeaders(t *testing.T) {
	for _, prefix := range []string{"/v1/openai", "/v1/anthropic", "/v1/gemini"} {
		t.Run(prefix, func(t *testing.T) {
			var c captured
			w := httptest.NewRecorder()
			req := newBodyRequest(t, http.MethodPost, prefix+"/v1/chat/completions?x=1", `{"model":"m"}`)
			req.Header.Set("Authorization", "Bearer provider-key")
			req.Header.Set("x-api-key", "provider-key")

			newServerWithUpstream(t, discard(), c.handler(http.StatusCreated, `{"id":"1"}`), defaultTimeout, defaultMaxRequestBytes).
				ServeHTTP(w, req)

			c.mu.Lock()
			defer c.mu.Unlock()
			assert.Equal(t, "/v1/chat/completions", c.path)
			assert.Equal(t, "x=1", c.query)
			assert.JSONEq(t, `{"model":"m"}`, c.body)
			assert.Equal(t, "Bearer provider-key", c.header.Get("Authorization"))
			assert.Equal(t, "provider-key", c.header.Get("x-api-key"))
			assert.Empty(t, c.header.Values(auth.Header))
			assert.Equal(t, http.StatusCreated, w.Code)
			assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
			assert.Equal(t, "r1", w.Header().Get("X-Request-Id"))
			assert.JSONEq(t, `{"id":"1"}`, w.Body.String())
		})
	}
}

func TestProviderPrefixStreamsUnchanged(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "data: two\n\n")
	})
	engine := newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0)
	w := httptest.NewRecorder()

	engine.ServeHTTP(w, newBodyRequest(t, http.MethodPost, "/v1/openai/v1/chat/completions", `{"stream":true}`))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, cache.Miss, w.Header().Get(cache.Header))
	assert.Equal(t, "text/event-stream", w.Header().Get("Content-Type"))
	assert.Equal(t, "data: one\n\ndata: two\n\n", w.Body.String())
}

func TestCustomUpstreamOverridesBuiltInProvider(t *testing.T) {
	var customHits, builtInHits atomic.Int32
	custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customHits.Add(1)
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		_, _ = io.WriteString(w, "custom")
	}))
	t.Cleanup(custom.Close)
	builtIn := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		builtInHits.Add(1)
	}))
	t.Cleanup(builtIn.Close)

	engine := newServerWithBuiltIns(t, custom.URL, map[string]string{
		"/v1/openai":    builtIn.URL,
		"/v1/anthropic": builtIn.URL,
		"/v1/gemini":    builtIn.URL,
	})
	w := httptest.NewRecorder()

	engine.ServeHTTP(w, newRequest(t, http.MethodPost, "/v1/openai/v1/chat/completions"))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "custom", w.Body.String())
	assert.Equal(t, int32(1), customHits.Load())
	assert.Equal(t, int32(0), builtInHits.Load())
}

func TestBuiltInProviderRoutingWithoutTenantUpstream(t *testing.T) {
	hits := map[string]*atomic.Int32{
		"/v1/openai":    {},
		"/v1/anthropic": {},
		"/v1/gemini":    {},
	}
	builtIns := map[string]string{}
	for prefix, counter := range hits {
		prefix, counter := prefix, counter
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			assert.Equal(t, "/v1/models", r.URL.Path)
			_, _ = io.WriteString(w, prefix)
		}))
		t.Cleanup(srv.Close)
		builtIns[prefix] = srv.URL
	}

	engine := newServerWithBuiltIns(t, "", builtIns)
	for prefix := range hits {
		t.Run(prefix, func(t *testing.T) {
			w := httptest.NewRecorder()
			engine.ServeHTTP(w, newRequest(t, http.MethodGet, prefix+"/v1/models"))
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, prefix, w.Body.String())
			assert.Equal(t, int32(1), hits[prefix].Load())
		})
	}
}

func TestUpstreamPrefixWithoutTenantUpstreamIsUnavailable(t *testing.T) {
	engine := newServerWithBuiltIns(t, "", map[string]string{
		"/v1/openai":    "http://127.0.0.1:1",
		"/v1/anthropic": "http://127.0.0.1:1",
		"/v1/gemini":    "http://127.0.0.1:1",
	})
	w := httptest.NewRecorder()

	engine.ServeHTTP(w, newRequest(t, http.MethodPost, "/v1/upstream/v1/messages"))

	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.JSONEq(t, `{"error":"upstream unavailable"}`, w.Body.String())
}

func TestPassThroughRejectsDotSegments(t *testing.T) {
	var c captured
	srv := httptest.NewServer(c.handler(http.StatusOK, "{}"))
	t.Cleanup(srv.Close)
	w := httptest.NewRecorder()

	newPassThroughServer(t, discard(), srv.URL, defaultTimeout, defaultMaxRequestBytes, nil).
		ServeHTTP(w, newRequest(t, http.MethodGet, "/v1/upstream/%2e%2e/admin"))

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, cache.Bypass, w.Header().Get(cache.Header))
	assert.JSONEq(t, `{"error":"invalid request path"}`, w.Body.String())
	c.mu.Lock()
	defer c.mu.Unlock()
	assert.Empty(t, c.path)
}

// serveUsage sends one POST through engine and returns the response and the
// usage the handler left on the Gin context. A cut-off response panics with
// http.ErrAbortHandler, which net/http would swallow.
func serveUsage(t *testing.T, engine *gin.Engine) (*httptest.ResponseRecorder, usage.Usage, bool) {
	t.Helper()
	return serveUsageOf(t, engine, newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{"model":"m"}`))
}

func serveUsageOf(t *testing.T, engine *gin.Engine, req *http.Request) (*httptest.ResponseRecorder, usage.Usage, bool) {
	t.Helper()
	w := httptest.NewRecorder()
	c := gin.CreateTestContextOnly(w, engine)
	c.Request = req
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				assert.Equal(t, http.ErrAbortHandler, rec)
			}
		}()
		engine.HandleContext(c)
	}()
	u, ok := server.UsageFrom(c)
	return w, u, ok
}

func TestProxyRecordsUsageForMissAndHit(t *testing.T) {
	for contentType, payload := range map[string]string{
		"application/json":  `{"usage":{"input_tokens":3,"output_tokens":4}}`,
		"text/event-stream": "data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\n",
	} {
		upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = io.WriteString(w, payload)
		})
		engine := newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0)
		for _, want := range []string{cache.Miss, cache.Hit} {
			w, u, ok := serveUsage(t, engine)

			assert.Equal(t, want, w.Header().Get(cache.Header))
			assert.Equal(t, payload, w.Body.String())
			assert.True(t, ok)
			assert.Equal(t, usage.Usage{InputTokens: 3, OutputTokens: 4, TotalTokens: 7, Bytes: int64(len(payload)), Reported: true, Repeated: want == cache.Hit}, u)
		}
	}
}

func TestProxyRecordsUsageWithoutCache(t *testing.T) {
	var c captured
	srv := httptest.NewServer(c.handler(http.StatusOK, `{"usage":{"input_tokens":3,"output_tokens":4}}`))
	t.Cleanup(srv.Close)

	_, u, ok := serveUsage(t, newPassThroughServer(t, discard(), srv.URL, defaultTimeout, defaultMaxRequestBytes, nil))

	assert.True(t, ok)
	assert.Equal(t, int64(7), u.TotalTokens)
	assert.False(t, u.Incomplete)
}

func TestProxyRecordsIncompleteUsageOfBrokenStream(t *testing.T) {
	piece := "data: {\"message\":{\"usage\":{\"input_tokens\":3,\"output_tokens\":1}}}\n\n"
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, piece)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})

	_, u, ok := serveUsage(t, newStreamEngine(t, upstream, 2*time.Second, 2*time.Second, 2*time.Second, 0))

	assert.True(t, ok)
	assert.Equal(t, usage.Usage{InputTokens: 3, OutputTokens: 1, TotalTokens: 4, Bytes: int64(len(piece)), Incomplete: true, Reported: true}, u)
}

func TestProxyRecordsNoBodyOnUpstreamTimeout(t *testing.T) {
	w, u, ok := serveUsage(t, newServerWithUpstream(t, discard(), sleepyUpstream(t, false), 50*time.Millisecond, defaultMaxRequestBytes))

	assert.Equal(t, http.StatusGatewayTimeout, w.Code)
	assert.True(t, ok)
	assert.Equal(t, usage.NoBody(), u)
}

func TestProxyMarksUsageOfStoredResultsAsRepeated(t *testing.T) {
	var c captured
	engine := newServerWithUpstream(t, discard(), c.handler(http.StatusOK, `{"usage":{"total_tokens":1200}}`), defaultTimeout, defaultMaxRequestBytes)

	_, u, _ := serveUsageOf(t, engine, newRequest(t, http.MethodGet, "/v1/openai/v1/responses/resp_1"))

	assert.Equal(t, int64(1200), u.TotalTokens)
	assert.True(t, u.Repeated)
}

// tripFunc is a RoundTripper made from a function.
type tripFunc func(ctx context.Context) (cache.Outcome, error)

func (f tripFunc) RoundTrip(ctx context.Context, _ config.Tenant, _ *http.Request, _ []byte, _ bool) (cache.Outcome, error) {
	return f(ctx)
}

func newTripServer(t *testing.T, trips server.RoundTripper) *gin.Engine {
	t.Helper()
	a, err := auth.New(map[string]config.Tenant{"acme": {Name: "acme", Keys: []string{testKey}}})
	require.NoError(t, err)
	return server.New(discard(), a, trips, defaultMaxRequestBytes, nil, nil)
}

func TestProxyMarksUsageOfSharedCallAsRepeated(t *testing.T) {
	for _, shared := range []bool{false, true} {
		engine := newTripServer(t, tripFunc(func(context.Context) (cache.Outcome, error) {
			body := io.NopCloser(strings.NewReader(`{"usage":{"total_tokens":5}}`))
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body}
			return cache.Outcome{Response: resp, Status: cache.Miss, Shared: shared}, nil
		}))

		_, u, ok := serveUsage(t, engine)

		assert.True(t, ok)
		assert.Equal(t, shared, u.Repeated)
	}
}

// hangUpBody ends like a clean body, but only because the caller left.
type hangUpBody struct {
	io.Reader
	leave context.CancelFunc
}

func (b hangUpBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil {
		b.leave()
	}
	return n, err
}

func (hangUpBody) Close() error { return nil }

func TestProxyRecordsIncompleteUsageWhenCallerHangsUp(t *testing.T) {
	ctx, leave := context.WithCancel(t.Context())
	engine := newTripServer(t, tripFunc(func(context.Context) (cache.Outcome, error) {
		body := hangUpBody{strings.NewReader(`{"content":"par`), leave}
		return cache.Outcome{Response: &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body}, Status: cache.Bypass}, nil
	}))
	req := newBodyRequest(t, http.MethodPost, "/v1/upstream/v1/messages", `{}`).WithContext(ctx)

	_, u, ok := serveUsageOf(t, engine, req)

	assert.True(t, ok)
	assert.True(t, u.Incomplete)
}
