package proxy

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
)

// pieceChunk is the most one stream read holds before it is passed on.
// A shorter read is still written immediately; this only caps one piece.
const pieceChunk = 32 << 10

// WriteResponse copies the status, headers (without hop-by-hop headers) and
// body of resp to w, and closes resp.Body. An error means the status was
// already sent and the body is incomplete.
func WriteResponse(w http.ResponseWriter, resp *http.Response) error {
	defer func() { _ = resp.Body.Close() }()

	h := resp.Header.Clone()
	RemoveHopHeaders(h)
	maps.Copy(w.Header(), h)
	w.WriteHeader(resp.StatusCode)
	if eventStream(resp.Header) {
		return copyPieces(w, resp.Body)
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("copy upstream response: %w", err)
	}
	return nil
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

// copyPieces writes each read to w and flushes it before the next read, so
// the caller sees a piece while the upstream is still producing the rest.
// The stored copy has no timing: a later hit is written the same way, as
// fast as the bytes can be sent.
func copyPieces(w http.ResponseWriter, r io.Reader) error {
	var flusher http.Flusher
	if f, ok := w.(http.Flusher); ok {
		flusher = f
	}
	buf := make([]byte, pieceChunk)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return fmt.Errorf("copy upstream response: %w", werr)
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("copy upstream response: %w", err)
		}
	}
}
