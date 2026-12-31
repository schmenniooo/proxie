package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// readHeaderTimeout bounds how long a client may take to send request
// headers, which protects against slowloris style connections.
const readHeaderTimeout = 10 * time.Second

// handlerPoll is how often RunAll checks whether cut off handlers finished.
const handlerPoll = 5 * time.Millisecond

// Endpoint is one listener and the handler served on it.
type Endpoint struct {
	Listener net.Listener
	Handler  http.Handler
}

func newHTTPServer(handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}
}

// Run serves handler on ln until ctx is cancelled, then shuts down
// gracefully: it stops accepting connections and waits up to shutdownTimeout
// for in-flight requests before closing the rest. It returns nil after a
// clean shutdown.
func Run(ctx context.Context, ln net.Listener, handler http.Handler, logger *slog.Logger, shutdownTimeout time.Duration) error {
	srv := newHTTPServer(handler, logger)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}

	logger.Info("shutting down", slog.String("timeout", shutdownTimeout.String()))
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return errors.Join(fmt.Errorf("shutdown: %w", err), srv.Close())
	}
	if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// RunAll serves every endpoint until ctx is cancelled or one of them stops
// serving, then shuts all of them down within shutdownTimeout. It returns
// nil after a clean shutdown. One listener dying stops the others, so the
// proxy and admin ports leave together.
//
// drains run after the servers stopped, for work that requests leave behind.
// They share shutdownTimeout with the requests: a fifth of it is reserved for
// them, plus whatever the requests did not use. Handlers whose connection was
// cut get up to half of that fifth to finish before the drains start.
func RunAll(ctx context.Context, endpoints []Endpoint, logger *slog.Logger, shutdownTimeout time.Duration, drains ...func(context.Context)) error {
	servers := make([]*http.Server, len(endpoints))
	serveErr := make(chan error, len(endpoints))
	var running atomic.Int64
	for i, ep := range endpoints {
		srv := newHTTPServer(countRunning(ep.Handler, &running), logger)
		servers[i] = srv
		go func() { serveErr <- srv.Serve(ep.Listener) }()
	}

	var failed []error
	pending := len(endpoints)
	collect := func(err error) {
		pending--
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed = append(failed, err)
		}
	}

	select {
	case err := <-serveErr:
		collect(err)
	case <-ctx.Done():
	}

	logger.Info("shutting down", slog.String("timeout", shutdownTimeout.String()))
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	requestTimeout := shutdownTimeout
	if len(drains) > 0 {
		requestTimeout -= shutdownTimeout / 5
	}
	requestCtx, cancelRequests := context.WithTimeout(shutdownCtx, requestTimeout)
	defer cancelRequests()

	var shutdownErr error
	for _, srv := range servers {
		if err := srv.Shutdown(requestCtx); err != nil {
			shutdownErr = errors.Join(shutdownErr, fmt.Errorf("shutdown: %w", err), srv.Close())
		}
	}
	for pending > 0 {
		collect(<-serveErr)
	}
	if len(drains) > 0 {
		// srv.Close cuts connections but does not wait for their handlers.
		for end := time.Now().Add(shutdownTimeout / 10); running.Load() > 0 && time.Now().Before(end); {
			time.Sleep(handlerPoll)
		}
	}
	for _, drain := range drains {
		drain(shutdownCtx)
	}
	if shutdownErr != nil {
		return errors.Join(append([]error{shutdownErr}, failed...)...)
	}
	if len(failed) > 0 {
		return fmt.Errorf("serve: %w", errors.Join(failed...))
	}
	return nil
}

// countRunning keeps the number of requests that next is serving in running.
func countRunning(next http.Handler, running *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running.Add(1)
		defer running.Add(-1)
		next.ServeHTTP(w, r)
	})
}
