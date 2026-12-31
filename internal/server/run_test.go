package server_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return ln
}

// slowHandler signals when a request arrived and answers once release closes.
func slowHandler(arrived chan<- struct{}, release <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
		_, _ = io.WriteString(w, "done")
	})
}

func get(ctx context.Context, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestRunFinishesInFlightRequestsOnShutdown(t *testing.T) {
	ln := listen(t)
	arrived, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.Run(ctx, ln, slowHandler(arrived, release), slog.New(slog.DiscardHandler), 5*time.Second)
	}()

	body := make(chan string, 1)
	go func() {
		b, err := get(t.Context(), "http://"+ln.Addr().String())
		assert.NoError(t, err)
		body <- b
	}()
	<-arrived
	cancel()
	close(release)

	assert.Equal(t, "done", <-body)
	require.NoError(t, <-runErr)
}

func TestRunStopsAcceptingAfterShutdown(t *testing.T) {
	ln := listen(t)
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.Run(ctx, ln, http.NotFoundHandler(), slog.New(slog.DiscardHandler), time.Second)
	}()

	cancel()
	require.NoError(t, <-runErr)

	_, err := get(t.Context(), "http://"+ln.Addr().String())
	assert.Error(t, err)
}

func TestRunReturnsErrorWhenShutdownTimesOut(t *testing.T) {
	ln := listen(t)
	arrived, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.Run(ctx, ln, slowHandler(arrived, release), slog.New(slog.DiscardHandler), 50*time.Millisecond)
	}()

	go func() { _, _ = get(t.Context(), "http://"+ln.Addr().String()) }()
	<-arrived
	cancel()

	err := <-runErr
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRunAllFinishesInFlightRequestsOnBothListeners(t *testing.T) {
	first, second := listen(t), listen(t)
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.RunAll(ctx, []server.Endpoint{
			{Listener: first, Handler: slowHandler(arrived, release)},
			{Listener: second, Handler: slowHandler(arrived, release)},
		}, slog.New(slog.DiscardHandler), 5*time.Second)
	}()

	bodies := make(chan string, 2)
	for _, ln := range []net.Listener{first, second} {
		go func() {
			body, err := get(t.Context(), "http://"+ln.Addr().String())
			assert.NoError(t, err)
			bodies <- body
		}()
	}
	<-arrived
	<-arrived
	cancel()
	close(release)

	assert.Equal(t, "done", <-bodies)
	assert.Equal(t, "done", <-bodies)
	require.NoError(t, <-runErr)
}

func TestRunAllDrainsWithinTheShutdownTimeout(t *testing.T) {
	const timeout = time.Second
	ln := listen(t)
	arrived, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithCancel(t.Context())
	var left time.Duration
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.RunAll(ctx, []server.Endpoint{
			{Listener: ln, Handler: slowHandler(arrived, release)},
		}, slog.New(slog.DiscardHandler), timeout, func(ctx context.Context) {
			deadline, _ := ctx.Deadline()
			left = time.Until(deadline)
			<-ctx.Done()
		})
	}()
	go func() { _, _ = get(t.Context(), "http://"+ln.Addr().String()) }()
	<-arrived

	start := time.Now()
	cancel()
	require.ErrorIs(t, <-runErr, context.DeadlineExceeded) // the stuck request

	assert.Positive(t, left)
	assert.Less(t, time.Since(start), timeout+timeout/2)
}

func TestRunAllDrainsAfterCutOffHandlersFinished(t *testing.T) {
	ln := listen(t)
	arrived := make(chan struct{})
	var finished, seen atomic.Bool
	handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		<-r.Context().Done() // the connection was cut
		time.Sleep(30 * time.Millisecond)
		finished.Store(true)
	})
	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- server.RunAll(ctx, []server.Endpoint{{Listener: ln, Handler: handler}},
			slog.New(slog.DiscardHandler), time.Second, func(context.Context) { seen.Store(finished.Load()) })
	}()
	go func() { _, _ = get(t.Context(), "http://"+ln.Addr().String()) }()
	<-arrived
	cancel()

	require.ErrorIs(t, <-runErr, context.DeadlineExceeded)
	assert.True(t, seen.Load(), "the drain must see what the handler left behind")
}

func TestRunAllStopsTheOtherWhenOneListenerFails(t *testing.T) {
	healthy, dead := listen(t), listen(t)
	require.NoError(t, dead.Close())

	err := server.RunAll(t.Context(), []server.Endpoint{
		{Listener: healthy, Handler: http.NotFoundHandler()},
		{Listener: dead, Handler: http.NotFoundHandler()},
	}, slog.New(slog.DiscardHandler), 200*time.Millisecond)

	require.Error(t, err)
	_, getErr := get(t.Context(), "http://"+healthy.Addr().String())
	assert.Error(t, getErr)
}

func TestRunReturnsErrorWhenListenerFails(t *testing.T) {
	ln := listen(t)
	require.NoError(t, ln.Close())

	err := server.Run(t.Context(), ln, http.NotFoundHandler(), slog.New(slog.DiscardHandler), time.Second)

	assert.ErrorIs(t, err, net.ErrClosed)
}
