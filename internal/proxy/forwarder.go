package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/schmenniooo/proxie/internal/config"
)

// maxIdleConnsPerHost is the pool of kept-alive connections per upstream.
// Go's default of 2 is far too small for a proxy talking to few hosts.
const maxIdleConnsPerHost = 100

// hopHeaders apply to a single connection and are never forwarded, in
// either direction (RFC 9110, section 7.6.1).
var hopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Connection",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

// ErrInvalidPath means the request path contains a "." or ".." segment
// (also with ";" parameters, like "..;") or a backslash. Upstream servers
// may resolve those to a path outside the upstream base path, so such
// requests are not sent.
var ErrInvalidPath error = invalidPathError{}

type invalidPathError struct{}

func (invalidPathError) Error() string {
	return "request path must not contain dot segments or backslashes"
}

// InvalidRequest tells audit.ErrorClass that the caller is at fault. audit
// cannot import this package.
func (invalidPathError) InvalidRequest() bool { return true }

// Options configures a Forwarder.
type Options struct {
	// Timeout bounds a non-streaming exchange, including reading the body.
	// A stream uses StreamFirstByteTimeout and StreamIdleTimeout instead
	// when both are set. With either unset, a stream uses Timeout too.
	Timeout time.Duration
	// StreamFirstByteTimeout is how long a stream may take to produce its
	// first piece, measured from the start of the request.
	StreamFirstByteTimeout time.Duration
	// StreamIdleTimeout is the longest a stream may stay silent between
	// pieces. It replaces Timeout for the rest of the stream.
	StreamIdleTimeout time.Duration
}

// Forwarder sends requests to a tenant's upstream.
type Forwarder struct {
	client      *http.Client
	timeout     time.Duration
	streamFirst time.Duration
	streamIdle  time.Duration
}

// New returns a Forwarder with its own connection pool.
func New(opts Options) *Forwarder {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Ask for and pass on the bytes exactly as the upstream sends them.
	transport.DisableCompression = true
	transport.MaxIdleConnsPerHost = maxIdleConnsPerHost
	return &Forwarder{
		client: &http.Client{
			Transport: transport,
			// Redirects are passed back to the caller, not followed.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		timeout:     opts.Timeout,
		streamFirst: opts.StreamFirstByteTimeout,
		streamIdle:  opts.StreamIdleTimeout,
	}
}

// streaming reports whether stream timeouts are configured. Without them a
// stream keeps the single upstream timeout.
func (f *Forwarder) streaming() bool {
	return f.streamFirst > 0 && f.streamIdle > 0
}

// Forward sends r to the tenant's upstream and returns its response. The
// caller must close the returned body. Cancelling ctx cancels the upstream
// call.
//
// For a non-stream, Timeout covers the whole exchange, including the body.
// For a stream (Content-Type: text/event-stream, when the stream timeouts
// are set), StreamFirstByteTimeout bounds the wait for the first piece and
// StreamIdleTimeout the silence between later pieces. A stream that keeps
// producing pieces is not cut by Timeout.
//
// A stream that produces no piece in time, or whose headers arrive too late
// for the first piece, is returned as a timeout with no response, so the
// caller can still answer 504. A later silence is an error on the body,
// because the status was already delivered with the first piece.
//
// Returned errors never contain the upstream URL, which may carry
// credentials in its query.
func (f *Forwarder) Forward(ctx context.Context, tenant config.Tenant, r *http.Request) (*http.Response, error) {
	if tenant.UpstreamURL == nil {
		return nil, fmt.Errorf("tenant %q has no upstream URL", tenant.Name)
	}
	if err := CheckPath(r.URL.Path); err != nil {
		return nil, err
	}
	start := time.Now()
	ctx, cancel := context.WithCancelCause(ctx)
	clock := newTimeoutClock(cancel)
	clock.arm(f.timeout)

	out, err := http.NewRequestWithContext(ctx, r.Method, upstreamURL(tenant.UpstreamURL, r.URL).String(), r.Body)
	if err != nil {
		clock.stop()
		cancel(context.Canceled)
		return nil, hideURL(err)
	}
	out.ContentLength = r.ContentLength
	out.Header = r.Header.Clone()
	RemoveHopHeaders(out.Header)
	out.Header.Set("Accept-Encoding", "identity")

	resp, err := f.client.Do(out)
	if err != nil {
		clock.stop()
		timedOut := clock.fired()
		cancel(context.Canceled)
		if timedOut {
			return nil, upstreamTimeout()
		}
		return nil, hideURL(err)
	}
	if eventStream(resp.Header) && f.streaming() {
		// The total timeout must not end a stream that is still producing
		// pieces. The first piece has its own budget, counted from the start.
		clock.stop()
		if ctx.Err() != nil {
			_ = resp.Body.Close()
			if clock.fired() {
				return nil, upstreamTimeout()
			}
			return nil, hideURL(context.Cause(ctx))
		}
		buf := make([]byte, pieceChunk)
		n, err := readOnce(ctx, resp.Body, buf, f.streamFirst-time.Since(start), cancel)
		if err != nil && !errors.Is(err, io.EOF) {
			_ = resp.Body.Close()
			cancel(context.Canceled)
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, upstreamTimeout()
			}
			return nil, hideURL(err)
		}
		resp.Body = &streamBody{
			rc:      resp.Body,
			pending: append([]byte(nil), buf[:n]...),
			eof:     errors.Is(err, io.EOF),
			idle:    f.streamIdle,
			ctx:     ctx,
			cancel:  cancel,
		}
		return resp, nil
	}
	resp.Body = cancelOnClose{
		ReadCloser: resp.Body,
		cancel: func() {
			clock.stop()
			cancel(context.Canceled)
		},
		clock: clock,
	}
	return resp, nil
}

// upstreamTimeout is a deadline that carries no URL.
func upstreamTimeout() error {
	return fmt.Errorf("upstream: %w", context.DeadlineExceeded)
}

// timeoutClock cancels its context when the armed duration passes. arm
// replaces the previous deadline. stop disarms it, including a firing that
// is already in flight. fired reports whether a firing won the race.
type timeoutClock struct {
	mu       sync.Mutex
	gen      uint64
	timer    *time.Timer
	cancel   context.CancelCauseFunc
	timedOut bool
}

func newTimeoutClock(cancel context.CancelCauseFunc) *timeoutClock {
	return &timeoutClock{cancel: cancel}
}

func (c *timeoutClock) arm(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.timedOut = false
	gen := c.gen
	if c.timer != nil {
		c.timer.Stop()
	}
	// A fresh timer so the callback observes this generation. Reset would
	// keep the previous callback, which cannot tell a stale firing from a new one.
	c.timer = time.AfterFunc(d, func() { c.fire(gen) })
}

func (c *timeoutClock) fire(gen uint64) {
	c.mu.Lock()
	if c.gen != gen {
		c.mu.Unlock()
		return
	}
	c.timedOut = true
	c.gen++
	cancel := c.cancel
	c.mu.Unlock()
	cancel(context.DeadlineExceeded)
}

func (c *timeoutClock) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	if c.timer != nil {
		c.timer.Stop()
	}
}

func (c *timeoutClock) fired() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timedOut
}

// readOnce reads from r, giving up after wait. The context is cancelled only
// when the wait elapses, so a piece that arrives in time leaves the stream
// usable. A cancelled context is an error even when the read also reports
// EOF: the caller left, or the deadline fired, and that must not look like
// a clean end.
func readOnce(ctx context.Context, r io.Reader, p []byte, wait time.Duration, cancel context.CancelCauseFunc) (int, error) {
	if ctx.Err() != nil {
		return 0, deadlineOr(ctx)
	}
	if wait <= 0 {
		return 0, context.DeadlineExceeded
	}
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		n, err := r.Read(p)
		ch <- result{n, err}
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case got := <-ch:
		if ctx.Err() != nil && (got.err == nil || errors.Is(got.err, io.EOF) || errors.Is(got.err, context.Canceled)) {
			return got.n, deadlineOr(ctx)
		}
		return got.n, got.err
	case <-timer.C:
		cancel(context.DeadlineExceeded)
		<-ch
		return 0, context.DeadlineExceeded
	case <-ctx.Done():
		got := <-ch
		if got.n > 0 && got.err != nil && !errors.Is(got.err, io.EOF) && !errors.Is(got.err, context.Canceled) {
			return got.n, got.err
		}
		return got.n, deadlineOr(ctx)
	}
}

func deadlineOr(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return ctx.Err()
}

// streamBody is an upstream event stream. The first piece is already in
// pending. Later reads fail when the upstream stays silent for idle, and
// Close cancels the upstream request.
type streamBody struct {
	rc      io.ReadCloser
	pending []byte
	eof     bool
	err     error
	idle    time.Duration
	ctx     context.Context
	cancel  context.CancelCauseFunc
	once    sync.Once
}

func (b *streamBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if len(b.pending) > 0 {
		n := copy(p, b.pending)
		b.pending = b.pending[n:]
		if len(b.pending) == 0 && b.eof {
			return n, io.EOF
		}
		return n, nil
	}
	if b.eof {
		return 0, io.EOF
	}
	n, err := readOnce(b.ctx, b.rc, p, b.idle, b.cancel)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	if errors.Is(err, io.EOF) {
		b.eof = true
	}
	return n, err
}

func (b *streamBody) Close() error {
	var err error
	b.once.Do(func() {
		b.cancel(context.Canceled)
		err = b.rc.Close()
	})
	return err
}

// upstreamURL joins the upstream base URL with the path and query of the
// request: the operator configures only the base (for example
// https://api.anthropic.com), the caller supplies the endpoint path (for
// example /v1/messages), giving https://api.anthropic.com/v1/messages. The
// caller's percent-encoding is kept as sent.
func upstreamURL(base, req *url.URL) *url.URL {
	u := *base
	u.Path = strings.TrimSuffix(base.Path, "/") + req.Path
	u.RawPath = strings.TrimSuffix(base.EscapedPath(), "/") + req.EscapedPath()
	var query []string
	for _, q := range []string{base.RawQuery, req.RawQuery} {
		if q != "" {
			query = append(query, q)
		}
	}
	u.RawQuery = strings.Join(query, "&")
	u.Fragment, u.RawFragment = "", ""
	return &u
}

// CheckPath returns ErrInvalidPath when path, the decoded request path (so
// %2e, %2F and %5C are already resolved), has a "." or ".." segment or a
// backslash. The cache checks it before a hit, and Forward checks it again
// before sending, so neither path serves or forwards such a request.
func CheckPath(path string) error {
	if !safePath(path) {
		return ErrInvalidPath
	}
	return nil
}

// safePath reports whether path holds no dot segment and no backslash.
func safePath(path string) bool {
	if strings.Contains(path, `\`) {
		return false
	}
	for seg := range strings.SplitSeq(path, "/") {
		seg, _, _ = strings.Cut(seg, ";")
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// RemoveHopHeaders deletes the hop-by-hop headers from h, including the
// ones named in its Connection header.
func RemoveHopHeaders(h http.Header) {
	for _, v := range h.Values("Connection") {
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopHeaders {
		h.Del(name)
	}
}

// hideURL strips the *url.Error wrapper, whose message holds the full URL.
func hideURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("upstream %s: %w", strings.ToLower(ue.Op), ue.Err)
	}
	return err
}

// cancelOnClose releases the timeout context once the body is closed.
// Forward returns before the body is read, so it cannot cancel the context
// itself: that would abort the body read. Cancelling on Close lets the
// timeout cover the whole exchange and still frees its timer right after.
// A read that the timeout interrupted is reported as a deadline, because
// cancelling the context otherwise looks like the caller hanging up.
type cancelOnClose struct {
	io.ReadCloser

	cancel context.CancelFunc
	clock  *timeoutClock
}

func (c cancelOnClose) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if err != nil && errors.Is(err, context.Canceled) && c.clock != nil && c.clock.fired() {
		return n, upstreamTimeout()
	}
	return n, err
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}
