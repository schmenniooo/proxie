package cache_test

import (
	"net/http"
	"testing"

	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/stretchr/testify/assert"
)

func TestEntryRoundTripPreservesStatusHeadersAndBody(t *testing.T) {
	c := newMapCache()
	body := "data: {\"a\":1}\n\n\x00\xff"
	fwd := &fakeFwd{
		status: http.StatusCreated,
		header: http.Header{
			"Content-Type": {"application/json"},
			"X-Request-Id": {"r1", "r2"},
			"Connection":   {"close, X-Hop"},
			"X-Hop":        {"1"},
			"Keep-Alive":   {"timeout=5"},
			cache.Header:   {"HIT"},
		},
		body: body,
	}
	l := newLayer(c, fwd, cache.LayerOptions{})
	ten := acme(t, "https://api.anthropic.com")

	first := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
	second := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)

	assert.Equal(t, cache.Miss, first.status)
	assert.Equal(t, cache.Miss, first.header.Get(cache.Header))
	assert.Equal(t, cache.Hit, second.status)
	assert.Equal(t, http.StatusCreated, second.code)
	assert.Equal(t, body, second.body)
	assert.Equal(t, "application/json", second.header.Get("Content-Type"))
	assert.Equal(t, []string{"r1", "r2"}, second.header.Values("X-Request-Id"))
	assert.Equal(t, cache.Hit, second.header.Get(cache.Header))
	for _, name := range []string{"Connection", "X-Hop", "Keep-Alive"} {
		assert.Empty(t, second.header.Values(name), name)
		assert.Empty(t, first.header.Values(name), name)
	}
	assert.Equal(t, 1, fwd.calls)
}

func TestEntryEmptyBodyIsAHit(t *testing.T) {
	c := newMapCache()
	fwd := &fakeFwd{status: http.StatusNoContent}
	l := newLayer(c, fwd, cache.LayerOptions{})

	first := roundTrip(t, l, acme(t, "https://api.anthropic.com"), http.MethodPost, "/v1/messages", `{}`, nil, false)
	second := roundTrip(t, l, acme(t, "https://api.anthropic.com"), http.MethodPost, "/v1/messages", `{}`, nil, false)

	assert.Equal(t, http.StatusNoContent, first.code)
	assert.Empty(t, first.body)
	assert.Equal(t, cache.Hit, second.status)
	assert.Empty(t, second.body)
	assert.Equal(t, 1, fwd.calls)
}

func TestUnreadableEntryIsAMiss(t *testing.T) {
	for _, junk := range [][]byte{[]byte("nope"), []byte("PX1"), nil} {
		c := newMapCache()
		c.forceOn = true
		c.force = junk
		fwd := &fakeFwd{body: "fresh"}
		l := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")

		got := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, cache.Miss, got.status)
		assert.Equal(t, "fresh", got.body)

		c.forceOn = false
		hit := roundTrip(t, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		assert.Equal(t, cache.Hit, hit.status)
		assert.Equal(t, "fresh", hit.body)
		assert.Equal(t, 1, fwd.calls)
	}
}
