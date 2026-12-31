package cache_test

import (
	"context"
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

	"github.com/alicebob/miniredis/v2"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func acme(t *testing.T, rawURL string) config.Tenant {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	return config.Tenant{Name: "acme", UpstreamURL: u}
}

// mapCache is an in-memory Cache for the flow tests.
type mapCache struct {
	mu      sync.Mutex
	m       map[string][]byte
	ttl     time.Duration
	getErr  error
	setErr  error
	force   []byte
	forceOn bool
}

func newMapCache() *mapCache { return &mapCache{m: map[string][]byte{}} }

func (m *mapCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	if m.getErr != nil {
		return nil, false, m.getErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.forceOn {
		return append([]byte(nil), m.force...), true, nil
	}
	v, ok := m.m[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), v...), true, nil
}

func (m *mapCache) Set(_ context.Context, key string, val []byte, ttl time.Duration) error {
	if m.setErr != nil {
		return m.setErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.m[key] = append([]byte(nil), val...)
	m.ttl = ttl
	return nil
}

func (m *mapCache) Ping(context.Context) error { return nil }
func (m *mapCache) Close() error               { return nil }

func (m *mapCache) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.m)
}

func (m *mapCache) only() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.m {
		return append([]byte(nil), v...)
	}
	return nil
}

// fakeFwd is an upstream that records what it was sent.
type fakeFwd struct {
	mu       sync.Mutex
	calls    int
	got      []fwdReq
	contexts []context.Context
	status   int
	header   http.Header
	body     string
	bodies   []string
	reader   func() io.ReadCloser
	err      error
	// block, when set, holds each Forward until it is closed. A cancelled
	// ctx ends that wait, the way a real upstream call would.
	block chan struct{}
}

type fwdReq struct {
	tenant string
	path   string
	header http.Header
	body   string
}

func (f *fakeFwd) Forward(ctx context.Context, tenant config.Tenant, r *http.Request) (*http.Response, error) {
	var sent []byte
	if r.Body != nil {
		var err error
		sent, err = io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	f.calls++
	f.got = append(f.got, fwdReq{tenant: tenant.Name, path: r.URL.Path, header: r.Header.Clone(), body: string(sent)})
	f.contexts = append(f.contexts, ctx)
	block := f.block
	err := f.err
	body := f.body
	if len(f.bodies) > 0 {
		body = f.bodies[min(f.calls-1, len(f.bodies)-1)]
	}
	reader := f.reader
	header := f.header.Clone()
	status := f.status
	f.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	rc := io.NopCloser(strings.NewReader(body))
	if reader != nil {
		rc = reader()
	}
	if header == nil {
		header = http.Header{}
	}
	if status == 0 {
		status = http.StatusOK
	}
	return &http.Response{
		StatusCode:    status,
		Header:        header,
		Body:          rc,
		ContentLength: int64(len(body)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
	}, nil
}

func (f *fakeFwd) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// flightCtx is the context of the first Forward. It is nil when nothing
// has been forwarded.
func (f *fakeFwd) flightCtx() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.contexts) == 0 {
		return nil
	}
	return f.contexts[0]
}

func newLayer(c cache.Cache, fwd cache.Forwarder, opts cache.LayerOptions) *cache.Layer {
	if opts.TTL == 0 {
		opts.TTL = time.Hour
	}
	if opts.MaxEntryBytes == 0 {
		opts.MaxEntryBytes = 1 << 20
	}
	return cache.NewLayer(discardLogger(), c, fwd, opts)
}

type trip struct {
	code   int
	header http.Header
	body   string
	status string
	shared bool
}

func roundTrip(t *testing.T, l *cache.Layer, ten config.Tenant, method, target, body string, header http.Header, oversize bool) trip {
	t.Helper()
	got, err := doTrip(t.Context(), l, ten, method, target, body, header, oversize)
	require.NoError(t, err)
	return got
}

// doTrip is roundTrip that returns the error instead of failing the test,
// so a caller in another goroutine can report it back.
func doTrip(ctx context.Context, l *cache.Layer, ten config.Tenant, method, target, body string, header http.Header, oversize bool) (trip, error) {
	req := httptest.NewRequestWithContext(ctx, method, "http://proxie"+target, strings.NewReader(body))
	u, err := url.ParseRequestURI(target)
	if err != nil {
		return trip{}, err
	}
	req.URL = u
	if header != nil {
		req.Header = header.Clone()
	}
	raw := []byte(body)
	if oversize {
		raw = nil
	}
	res, err := l.RoundTrip(ctx, ten, req, raw, oversize)
	if err != nil {
		return trip{status: res.Status}, err
	}
	defer func() { _ = res.Response.Body.Close() }()
	b, err := io.ReadAll(res.Response.Body)
	if err != nil {
		return trip{status: res.Status}, err
	}
	return trip{code: res.Response.StatusCode, header: res.Response.Header.Clone(), body: string(b), status: res.Status, shared: res.Shared}, nil
}

func TestLayerHitAndMiss(t *testing.T) {
	c := newMapCache()
	fwd := &fakeFwd{
		status: http.StatusCreated,
		header: http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"r1", "r2"}},
		body:   "data: {\"a\":1}\n\n\x00\xff",
	}
	l := newLayer(c, fwd, cache.LayerOptions{KeyHeaders: config.DefaultKeyHeaders})
	ten := acme(t, "https://api.anthropic.com")

	first := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"b":1,"a":2}`, nil, false)
	second := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"a":2,"b":1}`, nil, false)

	assert.Equal(t, cache.Miss, first.status)
	assert.Equal(t, cache.Hit, second.status)
	assert.Equal(t, http.StatusCreated, second.code)
	assert.Equal(t, first.body, second.body)
	assert.Equal(t, "application/json", second.header.Get("Content-Type"))
	assert.Equal(t, []string{"r1", "r2"}, second.header.Values("X-Request-Id"))
	assert.Equal(t, cache.Hit, second.header.Get(cache.Header))
	assert.Equal(t, 1, fwd.calls)
	assert.Equal(t, time.Hour, c.ttl)
	assert.Equal(t, 1, c.count())
}

func TestLayerSkipsNonPostErrorsBypassAndOversize(t *testing.T) {
	ten := acme(t, "https://api.anthropic.com")

	t.Run("non-2xx is not stored", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{status: http.StatusTooManyRequests, body: `{"error":"slow"}`}
		l := newLayer(c, fwd, cache.LayerOptions{})
		for range 2 {
			got := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
			assert.Equal(t, cache.Miss, got.status)
			assert.Equal(t, http.StatusTooManyRequests, got.code)
		}
		assert.Equal(t, 2, fwd.calls)
		assert.Equal(t, 0, c.count())
	})

	t.Run("GET is bypass", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{body: "ok"}
		l := newLayer(c, fwd, cache.LayerOptions{})
		for range 2 {
			got := roundTrip(t, l, ten, http.MethodGet, "/v1/models", "", nil, false)
			assert.Equal(t, cache.Bypass, got.status)
			assert.Equal(t, cache.Bypass, got.header.Get(cache.Header))
		}
		assert.Equal(t, 2, fwd.calls)
		assert.Equal(t, 0, c.count())
	})

	t.Run("bypass header skips lookup and store", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{bodies: []string{"one", "two"}}
		l := newLayer(c, fwd, cache.LayerOptions{})
		first := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"a":1}`, nil, false)
		second := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"a":1}`, http.Header{cache.Header: {"Bypass"}}, false)
		third := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"a":1}`, nil, false)

		assert.Equal(t, cache.Miss, first.status)
		assert.Equal(t, "one", first.body)
		assert.Equal(t, cache.Bypass, second.status)
		assert.Equal(t, "two", second.body)
		assert.Equal(t, cache.Hit, third.status)
		assert.Equal(t, "one", third.body)
		assert.Equal(t, 2, fwd.calls)
		require.Len(t, fwd.got, 2)
		assert.Empty(t, fwd.got[1].header.Values(cache.Header))
	})

	t.Run("oversize body is not stored", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{body: "ok"}
		l := newLayer(c, fwd, cache.LayerOptions{})
		for range 2 {
			got := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", strings.Repeat("x", 30), nil, true)
			assert.Equal(t, cache.Bypass, got.status)
		}
		assert.Equal(t, 2, fwd.calls)
		assert.Equal(t, 0, c.count())
	})
}

func TestLayerRespectsEntryLimit(t *testing.T) {
	ten := acme(t, "https://api.anthropic.com")

	t.Run("oversized response is returned and not stored", func(t *testing.T) {
		c := newMapCache()
		body := strings.Repeat("x", 50)
		fwd := &fakeFwd{body: body}
		l := newLayer(c, fwd, cache.LayerOptions{MaxEntryBytes: 10})
		got := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		again := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)

		assert.Equal(t, body, got.body)
		assert.Equal(t, cache.Miss, got.status)
		assert.Equal(t, cache.Miss, again.status)
		assert.Equal(t, 2, fwd.calls)
		assert.Equal(t, 0, c.count())
	})

	t.Run("entry at the limit is stored and one byte over is not", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{body: "hello", header: http.Header{"Content-Type": {"text/plain"}}}
		l := newLayer(c, fwd, cache.LayerOptions{MaxEntryBytes: 1 << 20})
		roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		n := len(c.only())
		require.Positive(t, n)

		at := newMapCache()
		fwdAt := &fakeFwd{body: "hello", header: http.Header{"Content-Type": {"text/plain"}}}
		lAt := newLayer(at, fwdAt, cache.LayerOptions{MaxEntryBytes: int64(n)})
		roundTrip(t, lAt, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		hit := roundTrip(t, lAt, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, cache.Hit, hit.status)
		assert.Equal(t, "hello", hit.body)
		assert.Equal(t, 1, fwdAt.calls)
		assert.Equal(t, 1, at.count())

		over := newMapCache()
		fwdOver := &fakeFwd{body: "hello", header: http.Header{"Content-Type": {"text/plain"}}}
		lOver := newLayer(over, fwdOver, cache.LayerOptions{MaxEntryBytes: int64(n - 1)})
		got := roundTrip(t, lOver, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, "hello", got.body)
		assert.Equal(t, 0, over.count())
	})
}

func TestLayerTTLExpires(t *testing.T) {
	mr := miniredis.RunT(t)
	c, err := cache.NewRedis(cache.RedisOptions{URL: &url.URL{Scheme: "redis", Host: mr.Addr()}, Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	fwd := &fakeFwd{body: "ok"}
	l := newLayer(c, fwd, cache.LayerOptions{TTL: time.Minute})
	ten := acme(t, "https://api.anthropic.com")

	first := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
	assert.Equal(t, cache.Miss, first.status)
	keys := mr.Keys()
	require.Len(t, keys, 1)
	assert.Equal(t, time.Minute, mr.TTL(keys[0]))
	assert.Regexp(t, `^proxie_v1_acme_[0-9a-f]{64}$`, keys[0])

	second := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
	assert.Equal(t, cache.Hit, second.status)
	assert.Equal(t, 1, fwd.calls)

	mr.FastForward(time.Minute + time.Second)
	third := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
	assert.Equal(t, cache.Miss, third.status)
	assert.Equal(t, 2, fwd.calls)
}

func TestLayerRedisFailureFailsOpen(t *testing.T) {
	ten := acme(t, "https://user:s3cret@api.anthropic.com/v1")
	body := `{"prompt":"prompt-secret"}`

	t.Run("get error still forwards and stores", func(t *testing.T) {
		var logs strings.Builder
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		c := newMapCache()
		c.getErr = errors.New("redis down")
		fwd := &fakeFwd{body: "response-secret", header: http.Header{"Authorization": {"Bearer response"}}}
		l := cache.NewLayer(logger, c, fwd, cache.LayerOptions{TTL: time.Hour, MaxEntryBytes: 1 << 20})

		reqHeader := http.Header{"Authorization": {"Bearer provider-secret"}}
		got := roundTrip(t, l, ten, http.MethodPost, "/v1/messages?key=querysecret", body, reqHeader, false)

		assert.Equal(t, cache.Miss, got.status)
		assert.Equal(t, "response-secret", got.body)
		assert.Equal(t, 1, fwd.calls)
		assert.Equal(t, 1, c.count())
		assert.Contains(t, logs.String(), "cache get failed")
		assert.Contains(t, logs.String(), `"tenant":"acme"`)
		assert.Contains(t, logs.String(), `"/v1/messages"`)
		for _, secret := range []string{"s3cret", "prompt-secret", "provider-secret", "querysecret", "response-secret"} {
			assert.NotContains(t, logs.String(), secret)
		}

		c.getErr = nil
		hit := roundTrip(t, l, ten, http.MethodPost, "/v1/messages?key=querysecret", body, reqHeader, false)
		assert.Equal(t, cache.Hit, hit.status)
		assert.Equal(t, 1, fwd.calls)
	})

	t.Run("set error still returns the upstream response", func(t *testing.T) {
		var logs strings.Builder
		logger := slog.New(slog.NewJSONHandler(&logs, nil))
		c := newMapCache()
		c.setErr = errors.New("redis down")
		fwd := &fakeFwd{body: "ok"}
		l := cache.NewLayer(logger, c, fwd, cache.LayerOptions{TTL: time.Hour, MaxEntryBytes: 1 << 20})

		got := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, http.StatusOK, got.code)
		assert.Equal(t, cache.Miss, got.status)
		assert.Equal(t, "ok", got.body)
		assert.Equal(t, 0, c.count())
		assert.Contains(t, logs.String(), "cache set failed")

		c.setErr = nil
		again := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, cache.Miss, again.status)
		assert.Equal(t, 2, fwd.calls)
	})
}

func TestLayerKeyUsesTenantUpstreamAndHeaders(t *testing.T) {
	t.Run("tenants do not share entries", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{body: "ok"}
		l := newLayer(c, fwd, cache.LayerOptions{})
		roundTrip(t, l, acme(t, "https://api.anthropic.com"), http.MethodPost, "/v1/messages", `{}`, nil, false)
		other := acme(t, "https://api.anthropic.com")
		other.Name = "other"
		roundTrip(t, l, other, http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, 2, fwd.calls)
		assert.Equal(t, 2, c.count())
	})

	t.Run("a changed upstream does not reuse entries", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{body: "ok"}
		l := newLayer(c, fwd, cache.LayerOptions{})
		roundTrip(t, l, acme(t, "https://api.anthropic.com"), http.MethodPost, "/v1/messages", `{}`, nil, false)
		roundTrip(t, l, acme(t, "https://api.openai.com"), http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, 2, fwd.calls)
	})

	t.Run("auth headers are not part of the key", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{body: "ok"}
		l := newLayer(c, fwd, cache.LayerOptions{KeyHeaders: config.DefaultKeyHeaders})
		ten := acme(t, "https://api.anthropic.com")
		h := http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer one"}, "Anthropic-Version": {"2023-06-01"}}
		roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, h, false)
		h2 := h.Clone()
		h2.Set("Authorization", "Bearer two")
		hit := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, h2, false)
		assert.Equal(t, cache.Hit, hit.status)
		assert.Equal(t, 1, fwd.calls)

		h3 := h.Clone()
		h3.Set("Anthropic-Version", "2024-01-01")
		miss := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, h3, false)
		assert.Equal(t, cache.Miss, miss.status)
		assert.Equal(t, 2, fwd.calls)
	})

	t.Run("ignored body fields do not change the key", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{body: "ok"}
		l := newLayer(c, fwd, cache.LayerOptions{IgnoreFields: []string{"user", "metadata"}})
		ten := acme(t, "https://api.anthropic.com")
		roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"model":"m","user":"a"}`, nil, false)
		hit := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"user":"b","model":"m","metadata":{"k":1}}`, nil, false)
		assert.Equal(t, cache.Hit, hit.status)
		miss := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{"model":"other","user":"a"}`, nil, false)
		assert.Equal(t, cache.Miss, miss.status)
		assert.Equal(t, 2, fwd.calls)
	})
}

func TestLayerDoesNotStoreAPartialBody(t *testing.T) {
	ten := acme(t, "https://api.anthropic.com")

	t.Run("non-streaming read error fails the call", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{reader: func() io.ReadCloser { return &errAfter{n: 2} }}
		l := newLayer(c, fwd, cache.LayerOptions{})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://proxie/v1/messages", strings.NewReader(`{}`))
		u, err := url.ParseRequestURI("/v1/messages")
		require.NoError(t, err)
		req.URL = u

		res, err := l.RoundTrip(t.Context(), ten, req, []byte(`{}`), false)

		require.ErrorContains(t, err, "broken upstream")
		assert.Equal(t, cache.Miss, res.Status)
		assert.Nil(t, res.Response)
		assert.Equal(t, 0, c.count())
	})

	t.Run("streaming read error is not stored", func(t *testing.T) {
		c := newMapCache()
		fwd := &fakeFwd{reader: func() io.ReadCloser { return &errAfter{n: 2} }}
		l := newLayer(c, fwd, cache.LayerOptions{})
		body := []byte(`{"stream":true}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://proxie/v1/messages", strings.NewReader(string(body)))
		u, err := url.ParseRequestURI("/v1/messages")
		require.NoError(t, err)
		req.URL = u

		res, err := l.RoundTrip(t.Context(), ten, req, body, false)
		require.NoError(t, err)
		_, err = io.ReadAll(res.Response.Body)
		require.ErrorContains(t, err, "broken upstream")
		require.NoError(t, res.Response.Body.Close())

		assert.Equal(t, cache.Miss, res.Status)
		assert.Equal(t, 0, c.count())
	})
}

// eofAfterCancel yields one byte, then cancels ctx and reports a clean end.
// That is the race where the caller is already gone and the upstream finishes
// only because its request was cancelled.
type eofAfterCancel struct {
	ctx    context.Context
	cancel context.CancelFunc
	n      int
}

func (e *eofAfterCancel) Read(p []byte) (int, error) {
	if e.n == 0 {
		e.n++
		p[0] = 'a'
		return 1, nil
	}
	e.cancel()
	return 0, io.EOF
}

func (e *eofAfterCancel) Close() error { return nil }

func TestLayerDoesNotStoreWhenCallerLeavesAsStreamEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := newMapCache()
	fwd := &fakeFwd{
		header: http.Header{"Content-Type": {"text/event-stream"}},
		reader: func() io.ReadCloser { return &eofAfterCancel{ctx: ctx, cancel: cancel} },
	}
	l := newLayer(c, fwd, cache.LayerOptions{})
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://proxie/v1/messages", strings.NewReader(`{}`))
	u, err := url.ParseRequestURI("/v1/messages")
	require.NoError(t, err)
	req.URL = u

	res, err := l.RoundTrip(ctx, acme(t, "https://api.anthropic.com"), req, []byte(`{}`), false)
	require.NoError(t, err)
	body, err := io.ReadAll(res.Response.Body)
	require.NoError(t, err)
	require.NoError(t, res.Response.Body.Close())

	assert.Equal(t, "a", string(body))
	assert.Equal(t, cache.Miss, res.Status)
	assert.Equal(t, 0, c.count())
}

func TestLayerInvalidPathDoesNotForward(t *testing.T) {
	fwd := &fakeFwd{body: "ok"}
	l := newLayer(newMapCache(), fwd, cache.LayerOptions{})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://proxie/", strings.NewReader(`{}`))
	req.URL = &url.URL{Path: "/../admin"}

	res, err := l.RoundTrip(t.Context(), acme(t, "https://api.anthropic.com"), req, []byte(`{}`), false)

	require.ErrorIs(t, err, proxy.ErrInvalidPath)
	assert.Equal(t, cache.Bypass, res.Status)
	assert.Nil(t, res.Response)
	assert.Equal(t, 0, fwd.calls)
}

func TestLayerUpstreamErrorIsAMiss(t *testing.T) {
	c := newMapCache()
	fwd := &fakeFwd{err: context.DeadlineExceeded}
	l := newLayer(c, fwd, cache.LayerOptions{})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://proxie/v1/messages", strings.NewReader(`{}`))
	u, err := url.ParseRequestURI("/v1/messages")
	require.NoError(t, err)
	req.URL = u

	res, err := l.RoundTrip(t.Context(), acme(t, "https://api.anthropic.com"), req, []byte(`{}`), false)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, cache.Miss, res.Status)
	assert.Nil(t, res.Response)
	assert.Equal(t, 0, c.count())
}

// errAfter yields n bytes and then a read error, like an upstream that dies
// mid-body.
type errAfter struct{ n int }

func (e *errAfter) Read(p []byte) (int, error) {
	if e.n == 0 {
		return 0, errors.New("broken upstream")
	}
	e.n--
	p[0] = 'x'
	return 1, nil
}

func (e *errAfter) Close() error { return nil }
