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
	"sync/atomic"

	"github.com/schmenniooo/proxie/internal/config"
)

// sharedResponse is the upstream result of one flight. Each waiter gets its
// own replay, so reading one response cannot drain another.
type sharedResponse struct {
	status int
	header http.Header
	body   []byte
	// owned is set by the first waiter that receives the response.
	owned atomic.Bool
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
	ch := l.flights.DoChan(key, func() (any, error) {
		return l.share(tenant, req, key)
	})
	select {
	case <-ctx.Done():
		return Outcome{Status: Miss}, context.Cause(ctx)
	case res := <-ch:
		if err := ctx.Err(); err != nil {
			return Outcome{Status: Miss}, err
		}
		if res.Err != nil {
			return Outcome{Status: Miss}, res.Err
		}
		if handoff, ok := res.Val.(*streamHandoff); ok {
			return l.finishStream(ctx, tenant, r, key, handoff)
		}
		shared, ok := res.Val.(*sharedResponse)
		if !ok {
			return Outcome{Status: Miss}, errors.New("coalesced upstream result is missing")
		}
		// The first waiter still here owns the upstream call, so its cost is
		// counted once. That need not be the caller who started it.
		taken := shared.owned.Swap(true)
		// The caller writes this response and closes its body.
		return Outcome{Response: shared.replay(), Status: Miss, Shared: taken}, nil //nolint:bodyclose // caller closes
	}
}

// finishStream gives the live event stream to one caller. The others each
// make their own upstream call: a stream is not a result that can be copied
// out to every waiter.
func (l *Layer) finishStream(ctx context.Context, tenant config.Tenant, r *http.Request, key string, handoff *streamHandoff) (Outcome, error) {
	if err := ctx.Err(); err != nil {
		return Outcome{Status: Miss}, err
	}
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
