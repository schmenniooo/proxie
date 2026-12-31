package cache_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errUpstream is a failed shared call. It must reach every waiter and must
// not be cached or retried.
var errUpstream = errors.New("upstream unavailable")

// releaseOnce closes ch the first time it is called.
func releaseOnce(ch chan struct{}) func() {
	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func TestLayerCoalescesIdenticalMisses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{
			body:   "shared-body",
			header: http.Header{"Content-Type": {"application/json"}, "X-Request-Id": {"r1"}},
			block:  block,
		}
		c := newMapCache()
		l := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const n = 8
		type result struct {
			trip trip
			err  error
		}
		out := make(chan result, n)
		// Same cache key: equivalent JSON, and Authorization is not part of it.
		bodies := []string{`{"b":1,"a":2}`, `{"a":2,"b":1}`}
		for i := range n {
			go func() {
				tr, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", bodies[i%2], http.Header{"Authorization": {"Bearer " + string(rune('a'+i))}}, false)
				out <- result{tr, err}
			}()
		}

		synctest.Wait()
		calls := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, 1, calls, "concurrent identical misses share one upstream call")
		owners := 0
		for range n {
			got := <-out
			if !got.trip.shared {
				owners++
			}
			require.NoError(t, got.err)
			assert.Equal(t, http.StatusOK, got.trip.code)
			assert.Equal(t, "shared-body", got.trip.body)
			assert.Equal(t, cache.Miss, got.trip.status)
			assert.Equal(t, cache.Miss, got.trip.header.Get(cache.Header))
			assert.Equal(t, "application/json", got.trip.header.Get("Content-Type"))
			assert.Equal(t, "r1", got.trip.header.Get("X-Request-Id"))
		}
		assert.Equal(t, 1, owners, "one caller owns the upstream call")
		assert.Equal(t, 1, fwd.callCount())
		assert.Equal(t, 1, c.count())

		hit, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"a":2,"b":1}`, nil, false)
		require.NoError(t, err)
		assert.Equal(t, cache.Hit, hit.status)
		assert.Equal(t, "shared-body", hit.body)
		assert.Equal(t, 1, fwd.callCount())
	})
}

func TestLayerFlightIgnoresCallerCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{body: "kept", block: block}
		c := newMapCache()
		l := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		leaderErr := make(chan error, 1)
		go func() {
			_, err := doTrip(leaderCtx, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
			leaderErr <- err
		}()

		const waiters = 3
		waiterCtx, cancelWaiters := context.WithCancel(context.Background())
		defer cancelWaiters()
		type result struct {
			trip trip
			err  error
		}
		out := make(chan result, waiters)
		for range waiters {
			go func() {
				tr, err := doTrip(waiterCtx, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
				out <- result{tr, err}
			}()
		}

		synctest.Wait()
		require.Equal(t, 1, fwd.callCount())
		require.NoError(t, fwd.flightCtx().Err())

		cancelLeader()
		synctest.Wait()
		require.ErrorIs(t, <-leaderErr, context.Canceled)
		// The shared call is still running, on a context the leader no longer owns.
		require.NoError(t, fwd.flightCtx().Err())
		assert.Equal(t, 0, c.count())

		release()
		synctest.Wait()

		owners := 0
		for range waiters {
			got := <-out
			require.NoError(t, got.err)
			if !got.trip.shared {
				owners++
			}
			assert.Equal(t, "kept", got.trip.body)
			assert.Equal(t, cache.Miss, got.trip.status)
		}
		assert.Equal(t, 1, owners, "a waiter owns the call its starter left")
		assert.Equal(t, 1, fwd.callCount())
		assert.Equal(t, 1, c.count())

		hit, err := doTrip(waiterCtx, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
		require.NoError(t, err)
		assert.Equal(t, cache.Hit, hit.status)
		assert.Equal(t, "kept", hit.body)
		assert.Equal(t, 1, fwd.callCount())
	})
}

func TestLayerCachesFlightAfterEveryCallerLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{body: "kept", block: block}
		c := newMapCache()
		l := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")

		const n = 4
		ctx, cancel := context.WithCancel(context.Background())
		errs := make(chan error, n)
		for range n {
			go func() {
				_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
				errs <- err
			}()
		}

		synctest.Wait()
		require.Equal(t, 1, fwd.callCount())

		cancel()
		synctest.Wait()
		for range n {
			require.ErrorIs(t, <-errs, context.Canceled)
		}
		require.NoError(t, fwd.flightCtx().Err())
		assert.Equal(t, 0, c.count())

		release()
		synctest.Wait()
		assert.Equal(t, 1, c.count())
		assert.Equal(t, 1, fwd.callCount())

		fresh, stop := context.WithCancel(context.Background())
		defer stop()
		hit, err := doTrip(fresh, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
		require.NoError(t, err)
		assert.Equal(t, cache.Hit, hit.status)
		assert.Equal(t, "kept", hit.body)
		assert.Equal(t, 1, fwd.callCount())
	})
}

func TestLayerSharedFailureIsNotRetriedOrCached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{err: errUpstream, block: block}
		c := newMapCache()
		l := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const n = 5
		errs := make(chan error, n)
		for range n {
			go func() {
				_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
				errs <- err
			}()
		}

		synctest.Wait()
		calls := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, 1, calls)
		for range n {
			require.ErrorIs(t, <-errs, errUpstream)
		}
		assert.Equal(t, 1, fwd.callCount(), "a failed shared call is not retried")
		assert.Equal(t, 0, c.count())

		_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
		require.ErrorIs(t, err, errUpstream)
		assert.Equal(t, 2, fwd.callCount(), "a later request may try again")
		assert.Equal(t, 0, c.count())
	})
}

func TestLayerCoalescedReadErrorIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{
			block:  block,
			reader: func() io.ReadCloser { return &errAfter{n: 2} },
		}
		c := newMapCache()
		l := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const n = 3
		errs := make(chan error, n)
		for range n {
			go func() {
				_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
				errs <- err
			}()
		}

		synctest.Wait()
		calls := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, 1, calls)
		for range n {
			require.ErrorContains(t, <-errs, "broken upstream")
		}
		assert.Equal(t, 0, c.count())
	})
}

func TestLayerDoesNotCoalesceDifferentKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{body: "ok", block: block}
		l := newLayer(newMapCache(), fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		bodies := []string{`{"a":1}`, `{"a":2}`}
		const each = 3
		out := make(chan error, len(bodies)*each)
		for _, body := range bodies {
			for range each {
				go func() {
					_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", body, nil, false)
					out <- err
				}()
			}
		}

		synctest.Wait()
		calls := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, len(bodies), calls)
		for range len(bodies) * each {
			require.NoError(t, <-out)
		}
		assert.Equal(t, len(bodies), fwd.callCount())
	})
}

func TestLayerDoesNotCoalesceStreamsOrBypass(t *testing.T) {
	tenBody := `{"model":"m","stream":true}`
	cases := []struct {
		name   string
		method string
		body   string
		header http.Header
	}{
		{name: "stream true", method: http.MethodPost, body: tenBody},
		{name: "stream true only", method: http.MethodPost, body: `{"stream":true}`},
		{name: "bypass", method: http.MethodPost, body: `{"a":1}`, header: http.Header{cache.Header: {"bypass"}}},
		{name: "GET", method: http.MethodGet, body: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				block := make(chan struct{})
				release := releaseOnce(block)
				defer release()

				fwd := &fakeFwd{body: "ok", block: block}
				l := newLayer(newMapCache(), fwd, cache.LayerOptions{})
				ten := acme(t, "https://api.anthropic.com")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				const n = 4
				out := make(chan error, n)
				for range n {
					go func() {
						_, err := doTrip(ctx, l, ten, tc.method, "/v1/messages", tc.body, tc.header, false)
						out <- err
					}()
				}

				synctest.Wait()
				calls := fwd.callCount()
				release()
				synctest.Wait()

				require.Equal(t, n, calls)
				for range n {
					require.NoError(t, <-out)
				}
			})
		})
	}
}

func TestLayerEventStreamResponseIsNotShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{
			body:   "data: one\n\n",
			header: http.Header{"Content-Type": {"text/event-stream"}},
			block:  block,
		}
		l := newLayer(newMapCache(), fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const n = 2
		out := make(chan error, n)
		for range n {
			go func() {
				_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
				out <- err
			}()
		}

		synctest.Wait()
		inFlight := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, 1, inFlight, "the response type is not known until the first call returns")
		require.Equal(t, n, fwd.callCount(), "an event stream is not given to every waiter")
		for range n {
			require.NoError(t, <-out)
		}
	})
}

func TestLayerCoalescesNonStreamJSON(t *testing.T) {
	bodies := []string{
		`{"stream":false,"model":"m"}`,
		`{"stream":"true","model":"m"}`,
		`{"options":{"stream":true},"model":"m"}`,
		`not-json`,
	}
	for _, body := range bodies {
		t.Run(body, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				block := make(chan struct{})
				release := releaseOnce(block)
				defer release()

				fwd := &fakeFwd{body: "ok", block: block}
				l := newLayer(newMapCache(), fwd, cache.LayerOptions{})
				ten := acme(t, "https://api.anthropic.com")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				const n = 4
				out := make(chan error, n)
				for range n {
					go func() {
						_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", body, nil, false)
						out <- err
					}()
				}

				synctest.Wait()
				calls := fwd.callCount()
				release()
				synctest.Wait()

				require.Equal(t, 1, calls)
				for range n {
					require.NoError(t, <-out)
				}
			})
		})
	}
}

func TestLayerCoalescingIsPerLayer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{body: "ok", block: block}
		c := newMapCache()
		a := newLayer(c, fwd, cache.LayerOptions{})
		b := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		out := make(chan error, 2)
		for _, l := range []*cache.Layer{a, b} {
			go func() {
				_, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"a":1}`, nil, false)
				out <- err
			}()
		}

		synctest.Wait()
		calls := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, 2, calls)
		require.NoError(t, <-out)
		require.NoError(t, <-out)
	})
}

func TestLayerCoalescedNon2xxIsSharedAndNotStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		fwd := &fakeFwd{status: http.StatusTooManyRequests, body: `{"error":"slow"}`, block: block}
		c := newMapCache()
		l := newLayer(c, fwd, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const n = 4
		type result struct {
			trip trip
			err  error
		}
		out := make(chan result, n)
		for range n {
			go func() {
				tr, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"a":1}`, nil, false)
				out <- result{tr, err}
			}()
		}

		synctest.Wait()
		calls := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, 1, calls)
		for range n {
			got := <-out
			require.NoError(t, got.err)
			assert.Equal(t, http.StatusTooManyRequests, got.trip.code)
			assert.JSONEq(t, `{"error":"slow"}`, got.trip.body)
			assert.Equal(t, cache.Miss, got.trip.status)
		}
		assert.Equal(t, 0, c.count())

		again, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"a":1}`, nil, false)
		require.NoError(t, err)
		assert.Equal(t, cache.Miss, again.status)
		assert.Equal(t, 2, fwd.callCount())
	})
}

func TestLayerCoalescedOversizeResponseIsSharedAndNotStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()

		const body = "0123456789abcdef"
		fwd := &fakeFwd{body: body, block: block}
		c := newMapCache()
		l := newLayer(c, fwd, cache.LayerOptions{MaxEntryBytes: 8})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		const n = 3
		out := make(chan resultTrip, n)
		for range n {
			go func() {
				tr, err := doTrip(ctx, l, ten, http.MethodPost, "/v1/messages", `{"a":1}`, nil, false)
				out <- resultTrip{tr, err}
			}()
		}

		synctest.Wait()
		calls := fwd.callCount()
		release()
		synctest.Wait()

		require.Equal(t, 1, calls)
		for range n {
			got := <-out
			require.NoError(t, got.err)
			assert.Equal(t, body, got.trip.body)
			assert.Equal(t, cache.Miss, got.trip.status)
		}
		assert.Equal(t, 0, c.count())
	})
}

type resultTrip struct {
	trip trip
	err  error
}

// abandonedBodies collects what OnAbandoned reports, per starter.
type abandonedBodies struct {
	mu  sync.Mutex
	got []string
}

func (a *abandonedBodies) watch(ctx context.Context, name string) context.Context {
	return cache.OnAbandoned(ctx, func(resp *http.Response) {
		b, _ := io.ReadAll(resp.Body)
		a.mu.Lock()
		defer a.mu.Unlock()
		a.got = append(a.got, name+":"+string(b))
	})
}

func (a *abandonedBodies) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.got...)
}

func TestLayerReportsAbandonedCallOnceToItsStarter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()
		l := newLayer(newMapCache(), &fakeFwd{body: "spent", block: block}, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var abandoned abandonedBodies
		join := func(name string) {
			go func() {
				_, _ = doTrip(abandoned.watch(ctx, name), l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
			}()
			synctest.Wait()
		}

		join("starter")
		join("second")
		cancel()
		synctest.Wait()
		assert.Empty(t, abandoned.all(), "the call is still running")
		release()
		synctest.Wait()

		assert.Equal(t, []string{"starter:spent"}, abandoned.all())
	})
}

func TestLayerDoesNotReportCallThatACallerReceived(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()
		l := newLayer(newMapCache(), &fakeFwd{body: "spent", block: block}, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var abandoned abandonedBodies
		go func() {
			_, _ = doTrip(abandoned.watch(ctx, "starter"), l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
		}()
		synctest.Wait()
		got := make(chan trip, 1)
		go func() {
			tr, _ := doTrip(abandoned.watch(context.Background(), "stayer"), l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
			got <- tr
		}()
		synctest.Wait()

		cancel()
		synctest.Wait()
		release()
		synctest.Wait()

		tr := <-got
		assert.Equal(t, "spent", tr.body)
		assert.False(t, tr.shared, "the caller who stayed counts the call")
		assert.Empty(t, abandoned.all())
	})
}

func TestLayerCallIsCountedOnceWhenCallersLeaveAsItEnds(t *testing.T) {
	// Leaving and finishing race on purpose: exactly one side counts the call.
	for range 200 {
		synctest.Test(t, func(t *testing.T) {
			block := make(chan struct{})
			fwd := &fakeFwd{body: "spent", block: block}
			l := newLayer(newMapCache(), fwd, cache.LayerOptions{})
			ten := acme(t, "https://api.anthropic.com")
			ctx, cancel := context.WithCancel(context.Background())
			counted := make(chan string, 8)
			watched := cache.OnAbandoned(ctx, func(*http.Response) { counted <- "abandoned" })
			for range 3 {
				go func() {
					tr, err := doTrip(watched, l, ten, http.MethodPost, "/v1/messages", `{"m":"x"}`, nil, false)
					if err == nil && !tr.shared {
						counted <- "received"
					}
				}()
			}
			synctest.Wait()
			require.Equal(t, 1, fwd.callCount())

			go close(block)
			go cancel()
			synctest.Wait()

			assert.Len(t, counted, 1)
		})
	}
}

// closeSignal reports when a body is closed.
type closeSignal struct {
	io.Reader
	closed *atomic.Bool
}

func (c closeSignal) Close() error {
	c.closed.Store(true)
	return nil
}

func TestLayerClosesStreamThatNobodyTakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		block := make(chan struct{})
		release := releaseOnce(block)
		defer release()
		var closed atomic.Bool
		l := newLayer(newMapCache(), &fakeFwd{
			header: http.Header{"Content-Type": {"text/event-stream"}},
			block:  block,
			reader: func() io.ReadCloser { return closeSignal{strings.NewReader("data: x\n\n"), &closed} },
		}, cache.LayerOptions{})
		ten := acme(t, "https://api.anthropic.com")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var abandoned abandonedBodies
		go func() {
			_, _ = doTrip(abandoned.watch(ctx, "starter"), l, ten, http.MethodPost, "/v1/messages", `{}`, nil, false)
		}()
		synctest.Wait()

		cancel()
		synctest.Wait()
		release()
		synctest.Wait()

		assert.True(t, closed.Load(), "the live upstream response must not leak")
		assert.Empty(t, abandoned.all(), "its counts are unknown")
	})
}
