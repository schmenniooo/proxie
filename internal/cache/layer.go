package cache

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/keygen"
	"github.com/schmenniooo/proxie/internal/proxy"
)

const (
	// Header is set on every response to Hit, Miss or Bypass. A request
	// carries the same header with the value "bypass" to skip the cache.
	Header = "X-Proxie-Cache"

	// Hit means the response was replayed from the cache.
	Hit = "HIT"
	// Miss means the response came from the upstream. A later identical
	// POST may hit.
	Miss = "MISS"
	// Bypass means the cache was not consulted and nothing was stored.
	Bypass = "BYPASS"
)

// Forwarder sends a request to a tenant's upstream. *proxy.Forwarder
// implements it.
type Forwarder interface {
	Forward(ctx context.Context, tenant config.Tenant, r *http.Request) (*http.Response, error)
}

var _ Forwarder = (*proxy.Forwarder)(nil)

// LayerOptions configures a Layer. TTL and MaxEntryBytes come from
// PROXIE_CACHE_TTL and PROXIE_MAX_ENTRY_BYTES.
type LayerOptions struct {
	TTL           time.Duration
	MaxEntryBytes int64
	// KeyHeaders is the header allow-list for the cache key. Empty means
	// no headers are part of the key.
	KeyHeaders []string
	// IgnoreFields are top-level JSON body fields left out of the cache key.
	IgnoreFields []string
}

// Layer is the hit/miss flow. It asks the cache, replays a hit, and on a
// miss forwards to the upstream and stores a copy when the response may be
// cached. Concurrent identical non-streaming misses share one upstream call.
// Redis errors are logged and treated as a miss: the request is still
// forwarded.
//
// A Layer must not be copied after it is first used: flights holds the
// calls that are running in this process.
type Layer struct {
	cache         Cache
	fwd           Forwarder
	ttl           time.Duration
	maxEntryBytes int64
	keyHeaders    []string
	ignoreFields  []string
	logger        *slog.Logger
	mu            sync.Mutex
	flights       map[string]*flight
}

// Outcome is one trip through the Layer. Response is nil when the error is
// not. Status is set in both cases, so a caller that turns the error into
// its own response can still label it. Shared is set when another caller
// already received this upstream response, so its cost is not counted twice.
// Body is the whole response body when the call was shared, else nil. It has
// the token counts also when the caller leaves while receiving Response.
type Outcome struct {
	Response *http.Response
	Status   string
	Shared   bool
	Body     []byte
}

// NewLayer returns a Layer. A nil logger uses slog.Default.
func NewLayer(logger *slog.Logger, c Cache, fwd Forwarder, opts LayerOptions) *Layer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Layer{
		cache:         c,
		fwd:           fwd,
		ttl:           opts.TTL,
		maxEntryBytes: opts.MaxEntryBytes,
		keyHeaders:    opts.KeyHeaders,
		ignoreFields:  opts.IgnoreFields,
		logger:        logger,
		flights:       map[string]*flight{},
	}
}

// RoundTrip answers r from the cache or the upstream.
//
// body is the buffered request body from proxy.ReadBody. oversize means the
// body was larger than the request limit and is already streaming on r.Body;
// such a request cannot be keyed, so it is forwarded and not stored.
//
// Only a POST whose upstream responds 2xx is stored, and only when the
// stored entry is at most MaxEntryBytes. Anything else is forwarded with
// Bypass (the request asked to skip, is not a POST, or has an oversize
// body) or Miss (the cache was consulted and did not serve the response).
// A request header X-Proxie-Cache: bypass skips the lookup and the store,
// so it neither returns nor overwrites a cached response.
//
// Identical non-streaming misses (the same cache key) that overlap in this
// process share one upstream call. A JSON body with a top-level stream
// value of true is forwarded on its own: streaming responses are not
// coalesced. The shared call is not tied to the caller's context, so one
// caller leaving does not fail the others, and the result is still cached.
func (l *Layer) RoundTrip(ctx context.Context, tenant config.Tenant, r *http.Request, body []byte, oversize bool) (Outcome, error) {
	if err := proxy.CheckPath(r.URL.Path); err != nil {
		return Outcome{Status: Bypass}, err
	}
	skip := oversize || r.Method != http.MethodPost || bypassRequested(r)
	// The header is proxie's, not the upstream's.
	r.Header.Del(Header)

	if skip {
		// The caller writes the response and closes the body. Closing it
		// here would discard the bytes before they are sent.
		resp, err := l.fwd.Forward(ctx, tenant, r) //nolint:bodyclose // caller closes
		if err != nil {
			return Outcome{Status: Bypass}, err
		}
		stamp(resp, Bypass)
		return Outcome{Response: resp, Status: Bypass}, nil
	}

	key := keygen.Key(tenant, r, body, l.keyHeaders, l.ignoreFields)
	if resp, ok := l.lookup(ctx, tenant, r, key); ok { //nolint:bodyclose // caller closes
		return Outcome{Response: resp, Status: Hit}, nil
	}
	if streamingRequest(body) {
		return l.forwardMiss(ctx, tenant, r, key)
	}
	return l.coalesce(ctx, tenant, r, body, key)
}

// forwardMiss sends r upstream for this caller only. Closing the body
// stores a cacheable copy. Streaming misses use this path so each caller
// keeps its own upstream call and its own cancellation.
func (l *Layer) forwardMiss(ctx context.Context, tenant config.Tenant, r *http.Request, key string) (Outcome, error) {
	resp, err := l.fwd.Forward(ctx, tenant, r) //nolint:bodyclose // caller closes; Close stores a 2xx copy
	if err != nil {
		return Outcome{Status: Miss}, err
	}
	l.capture(ctx, tenant, r, key, resp)
	return Outcome{Response: resp, Status: Miss}, nil
}

// lookup returns a cached response. A Redis error or a value we cannot read
// is a miss: the caller forwards the request.
func (l *Layer) lookup(ctx context.Context, tenant config.Tenant, r *http.Request, key string) (*http.Response, bool) {
	val, found, err := l.cache.Get(ctx, key)
	if err != nil {
		l.warn(ctx, tenant, r, "cache get failed", err)
		return nil, false
	}
	if !found {
		return nil, false
	}
	resp, err := decodeEntry(val)
	if err != nil {
		l.warn(ctx, tenant, r, "cache entry unreadable", err)
		return nil, false
	}
	stamp(resp, Hit)
	return resp, true
}

// capture stamps a miss and, for a 2xx response, stores a copy after the
// body has been read in full. The body is still streamed to the caller; the
// copy is kept alongside it.
func (l *Layer) capture(ctx context.Context, tenant config.Tenant, r *http.Request, key string, resp *http.Response) {
	stored := stamp(resp, Miss)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= 300 {
		return
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	resp.Body = &storeOnEOF{
		ReadCloser: resp.Body,
		max:        l.maxEntryBytes,
		ctx:        ctx,
		cache:      l.cache,
		key:        key,
		ttl:        l.ttl,
		status:     resp.StatusCode,
		header:     stored,
		logger:     l.logger,
		tenant:     tenant.Name,
		path:       r.URL.Path,
	}
}

func (l *Layer) warn(ctx context.Context, tenant config.Tenant, r *http.Request, msg string, err error) {
	l.logger.WarnContext(ctx, msg,
		slog.String("tenant", tenant.Name),
		slog.String("path", r.URL.Path),
		slog.Any("error", err),
	)
}

// bypassRequested reports whether the caller opted out with
// X-Proxie-Cache: bypass. The match is case-insensitive.
func bypassRequested(r *http.Request) bool {
	for _, v := range r.Header.Values(Header) {
		if strings.EqualFold(strings.TrimSpace(v), "bypass") {
			return true
		}
	}
	return false
}

// stamp sets the cache status and returns the headers worth storing: no
// hop-by-hop headers and no cache status, which is chosen again on the way
// out. The stored header is a clone, so later changes to resp.Header do
// not affect it.
func stamp(resp *http.Response, status string) http.Header {
	if resp.Header == nil {
		resp.Header = http.Header{}
	}
	proxy.RemoveHopHeaders(resp.Header)
	resp.Header.Del(Header)
	stored := resp.Header.Clone()
	resp.Header.Set(Header, status)
	return stored
}

// storeOnEOF buffers a response while it is read and stores it when the
// body is closed after a clean EOF, the status was 2xx and the encoded
// entry fits in max. A short read, a read error or an oversized body stores
// nothing. Close is idempotent: the response writer and the handler both
// close the body.
type storeOnEOF struct {
	io.ReadCloser

	max    int64
	buf    bytes.Buffer
	n      int64
	tooBig bool
	eof    bool
	failed bool
	once   sync.Once
	ctx    context.Context
	cache  Cache
	key    string
	ttl    time.Duration
	status int
	header http.Header
	logger *slog.Logger
	tenant string
	path   string
}

func (s *storeOnEOF) Read(p []byte) (int, error) {
	n, err := s.ReadCloser.Read(p)
	if n > 0 && !s.tooBig {
		// Stop buffering once the body alone exceeds the limit. The encoded
		// entry is larger than the body, so it cannot fit either, and the
		// caller still receives every byte.
		if s.n+int64(n) > s.max {
			s.tooBig = true
			s.buf.Reset()
		} else {
			s.buf.Write(p[:n])
			s.n += int64(n)
		}
	}
	switch {
	case errors.Is(err, io.EOF):
		s.eof = true
	case err != nil:
		s.failed = true
	}
	return n, err
}

func (s *storeOnEOF) Close() error {
	var err error
	s.once.Do(func() {
		s.store()
		err = s.ReadCloser.Close()
	})
	return err
}

func (s *storeOnEOF) store() {
	// The caller leaving wins over a clean end. Cancelling the upstream
	// request can make its handler return, which looks like EOF, and that
	// partial body must not be stored.
	if !s.eof || s.failed || s.tooBig || s.ctx.Err() != nil {
		return
	}
	encoded, err := encodeEntry(s.status, s.header, s.buf.Bytes())
	if err != nil {
		s.warn("cache entry encode failed", err)
		return
	}
	if int64(len(encoded)) > s.max {
		return
	}
	if err := s.cache.Set(s.ctx, s.key, encoded, s.ttl); err != nil {
		// The caller already has the response. Losing the copy only means
		// the next request is a miss.
		s.warn("cache set failed", err)
	}
}

func (s *storeOnEOF) warn(msg string, err error) {
	s.logger.WarnContext(s.ctx, msg,
		slog.String("tenant", s.tenant),
		slog.String("path", s.path),
		slog.Any("error", err),
	)
}
