package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sync"

	"github.com/schmenniooo/proxie/internal/config"
)

// sharedResponse is the upstream result of one flight. Each waiter gets its
// own replay, so reading one response cannot drain another.
type sharedResponse struct {
	status int
	header http.Header
	body   []byte
}

func (s *sharedResponse) replay() *http.Response {
	header := s.header.Clone()
	if header == nil {
		header = http.Header{}
	}
	header.Set(Header, Miss)
	body := s.body
	if body == nil {
		body = []byte{}
	}
	return &http.Response{
		StatusCode:    s.status,
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
	}
}

// flight is one upstream call and the callers waiting for it. Every caller
// ends its wait with take or leave.
type flight struct {
	// done is closed when the call ended. val and err are set before that.
	done chan struct{}
	val  any
	err  error
	// abandoned receives val when the call succeeded and nobody took it.
	abandoned func(val any)

	// Layer.mu guards the fields below.
	waiting int
	ended   bool
	taken   bool
}

// join adds the caller to the running flight of key, or starts one with call.
func (l *Layer) join(key string, call func() (any, error), abandoned func(val any)) *flight {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f, ok := l.flights[key]; ok {
		f.waiting++
		return f
	}
	f := &flight{done: make(chan struct{}), abandoned: abandoned, waiting: 1}
	l.flights[key] = f
	go func() {
		val, err := call()
		l.mu.Lock()
		f.val, f.err, f.ended = val, err, true
		delete(l.flights, key)
		unwanted := f.unwanted()
		l.mu.Unlock()
		close(f.done)
		if unwanted {
			f.abandoned(val)
		}
	}()
	return f
}

// take ends the wait of a caller that receives the result of f. It reports
// whether the caller is the first one, who counts the cost of the call.
func (l *Layer) take(f *flight) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	first := !f.taken
	f.taken = true
	f.waiting--
	return first
}

// leave ends the wait of a caller that is gone.
func (l *Layer) leave(f *flight) {
	l.mu.Lock()
	f.waiting--
	unwanted := f.unwanted()
	l.mu.Unlock()
	if unwanted {
		f.abandoned(f.val)
	}
}

// unwanted reports whether f succeeded and every caller left without its
// result. Nobody can join a flight that ended, so this becomes true at most
// once: when the call ends, or when the last caller leaves after that. The
// caller holds Layer.mu.
func (f *flight) unwanted() bool {
	return f.ended && f.err == nil && f.waiting == 0 && !f.taken
}

// coalesce runs one upstream call for key and shares it with every caller
// that arrives while it is in flight. The call outlives the caller who
// started it, so that caller can leave without stopping the call or failing
// the others. A caller whose own context is already done receives the
// cancellation instead of the response; the call still finishes and is cached.
//
// A failed call is returned to every waiter still waiting. It is not retried
// and not cached, so a later request starts a new call.
func (l *Layer) coalesce(ctx context.Context, tenant config.Tenant, r *http.Request, body []byte, key string) (Outcome, error) {
	// Snapshot the request before waiting. The caller may return, and the
	// server may finish with r, while this call is still reading.
	req := requestForFlight(ctx, r, body)
	f := l.join(key, func() (any, error) {
		return l.share(tenant, req, key)
	}, func(val any) { abandon(req.Context(), val) })
	select {
	case <-ctx.Done():
		l.leave(f)
		return Outcome{Status: Miss}, context.Cause(ctx)
	case <-f.done:
	}
	if err := ctx.Err(); err != nil {
		l.leave(f)
		return Outcome{Status: Miss}, err
	}
	// The first waiter still here owns the upstream call, so its cost is
	// counted once. That need not be the caller who started it.
	first := l.take(f)
	if f.err != nil {
		return Outcome{Status: Miss}, f.err
	}
	if handoff, ok := f.val.(*streamHandoff); ok {
		return l.finishStream(ctx, tenant, r, key, handoff)
	}
	shared, ok := f.val.(*sharedResponse)
	if !ok {
		return Outcome{Status: Miss}, errors.New("coalesced upstream result is missing")
	}
	// The caller writes this response and closes its body.
	return Outcome{Response: shared.replay(), Status: Miss, Shared: !first, Body: shared.body}, nil //nolint:bodyclose // caller closes
}

// abandon deals with a result that no caller took. A live stream is closed,
// which stops the provider; its token counts stay unknown. Any other response
// goes to the function that the starter of the call set with OnAbandoned.
func abandon(ctx context.Context, val any) {
	switch v := val.(type) {
	case *streamHandoff:
		if resp, ok := v.take(); ok {
			_ = resp.Body.Close()
		}
	case *sharedResponse:
		if fn, ok := ctx.Value(abandonedKey{}).(func(*http.Response)); ok {
			fn(v.replay()) //nolint:bodyclose // in memory, nothing to release
		}
	}
}

// finishStream gives the live event stream to one caller. The others each
// make their own upstream call: a stream is not a result that can be copied
// out to every waiter.
func (l *Layer) finishStream(ctx context.Context, tenant config.Tenant, r *http.Request, key string, handoff *streamHandoff) (Outcome, error) {
	resp, ok := handoff.take() //nolint:bodyclose // caller closes the taken body
	if ok {
		l.capture(ctx, tenant, r, key, resp)
		return Outcome{Response: resp, Status: Miss}, nil
	}
	return l.forwardMiss(ctx, tenant, r, key)
}

// share performs the single upstream call for a flight. It reads the body
// itself, so the result does not depend on a caller consuming it, and stores
// a cacheable response before any waiter sees it.
func (l *Layer) share(tenant config.Tenant, r *http.Request, key string) (any, error) {
	resp, err := l.fwd.Forward(r.Context(), tenant, r)
	if err != nil {
		return nil, err
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	// A stream is detected from the response, which is too late to have
	// skipped the flight. Hand the live body to one caller instead of
	// buffering it: buffering would hold every piece back until the end.
	if eventStream(resp.Header) {
		return &streamHandoff{resp: resp}, nil //nolint:bodyclose // finishStream's caller closes
	}
	defer func() { _ = resp.Body.Close() }()

	stored := stamp(resp, Miss)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read upstream response: %w", err)
	}
	l.save(r.Context(), tenant, r, key, resp.StatusCode, stored, body)
	return &sharedResponse{status: resp.StatusCode, header: stored, body: body}, nil
}

// save stores a 2xx body that fits in MaxEntryBytes. Anything else is left
// out of the cache; the caller still receives it. A Redis error is logged
// and does not fail the response.
func (l *Layer) save(ctx context.Context, tenant config.Tenant, r *http.Request, key string, status int, header http.Header, body []byte) {
	if status < http.StatusOK || status >= 300 {
		return
	}
	if int64(len(body)) > l.maxEntryBytes {
		return
	}
	encoded, err := encodeEntry(status, header, body)
	if err != nil {
		l.warn(ctx, tenant, r, "cache entry encode failed", err)
		return
	}
	if int64(len(encoded)) > l.maxEntryBytes {
		return
	}
	if err := l.cache.Set(ctx, key, encoded, l.ttl); err != nil {
		l.warn(ctx, tenant, r, "cache set failed", err)
	}
}

// requestForFlight returns a copy of r whose context is not cancelled when
// ctx is, and whose body can be read independently of r.Body.
func requestForFlight(ctx context.Context, r *http.Request, body []byte) *http.Request {
	out := r.Clone(context.WithoutCancel(ctx))
	if len(body) == 0 {
		out.Body = http.NoBody
		out.ContentLength = 0
		return out
	}
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return out
}

// streamHandoff is one live event-stream response. take gives it to a
// single caller; everyone else must open their own stream.
type streamHandoff struct {
	once sync.Once
	resp *http.Response
}

func (h *streamHandoff) take() (*http.Response, bool) {
	var resp *http.Response
	h.once.Do(func() {
		resp = h.resp
		h.resp = nil
	})
	return resp, resp != nil
}

// eventStream reports whether h is an event stream. Parameters such as
// charset are ignored, and the match is case-insensitive.
func eventStream(h http.Header) bool {
	if h == nil {
		return false
	}
	media, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	return err == nil && media == "text/event-stream"
}

// streamingRequest reports whether body is JSON with a top-level stream
// value of true. Only a boolean true counts: the string "true", a nested
// field, or a non-JSON body is not a streaming request.
func streamingRequest(body []byte) bool {
	if len(bytes.TrimSpace(body)) == 0 {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var v struct {
		Stream any `json:"stream"`
	}
	if err := dec.Decode(&v); err != nil {
		return false
	}
	on, ok := v.Stream.(bool)
	return ok && on
}

// abandonedKey is the context key of the function set by OnAbandoned.
type abandonedKey struct{}

// OnAbandoned returns a context for RoundTrip that makes fn receive the
// upstream response of a shared call when every caller left before taking it.
// The call was still made and billed, but no request can report it. Only the
// fn of the caller who started the call runs, at most once and possibly after
// that caller's RoundTrip returned, so fn must not use the request. It must
// not block.
func OnAbandoned(ctx context.Context, fn func(*http.Response)) context.Context {
	return context.WithValue(ctx, abandonedKey{}, fn)
}
