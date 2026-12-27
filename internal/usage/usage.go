// Package usage records the token and byte volume of a proxied response
// without keeping the response content.
package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
)

// MaxParseBytes is the most the parser holds at once. A longer JSON usage
// object or SSE line is skipped; the body is still passed through and
// counted.
const MaxParseBytes = 64 << 10

// Usage is the token and byte volume of one response. Incomplete is set
// when the body did not end cleanly: the caller left, the upstream broke,
// or no first piece arrived.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	Bytes        int64
	Incomplete   bool
}

// NoBody is the usage of a response that never produced a body, such as
// an upstream timeout before the first stream piece.
func NoBody() Usage {
	return Usage{Incomplete: true}
}

// Body wraps a response body. Read returns the upstream bytes unchanged
// and records usage as they pass. Close finalizes the counts and drops
// every parse buffer.
type Body struct {
	inner  io.ReadCloser
	ctx    context.Context
	stream bool

	json jsonScan
	sse  sseScan

	bytes      int64
	usage      Usage
	eof        bool
	failed     bool
	closed     bool
	incomplete bool
	once       sync.Once
}

// Wrap returns a Body that observes r. contentType selects JSON or
// event-stream parsing. A nil r is treated as an empty body.
func Wrap(r io.ReadCloser, contentType string) *Body {
	return WrapContext(context.Background(), r, contentType)
}

// WrapContext is Wrap plus the request context. A cancelled context
// before a clean end marks the figures incomplete.
func WrapContext(ctx context.Context, r io.ReadCloser, contentType string) *Body {
	if r == nil {
		r = http.NoBody
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return &Body{
		inner:  r,
		ctx:    ctx,
		stream: eventStream(contentType),
	}
}

// Read passes bytes through and feeds the parser. The returned slice is
// the upstream data, never a rewritten copy.
func (b *Body) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if n > 0 {
		b.bytes += int64(n)
		b.feed(p[:n])
	}
	switch {
	case errors.Is(err, io.EOF):
		b.eof = true
		b.finishParse()
	case err != nil:
		b.failed = true
	}
	return n, err
}

// Close closes the upstream body and finalizes Usage. A short read, a
// read error or a cancelled context marks the figures incomplete.
func (b *Body) Close() error {
	var err error
	b.once.Do(func() {
		b.finishParse()
		b.incomplete = b.failed || !b.eof || b.ctx.Err() != nil
		b.usage.Bytes = b.bytes
		b.usage.Incomplete = b.incomplete
		b.drop()
		b.closed = true
		err = b.inner.Close()
	})
	return err
}

// Usage returns the counts collected so far. After Close the figures
// include Incomplete when the body did not end cleanly.
func (b *Body) Usage() Usage {
	u := b.usage
	u.Bytes = b.bytes
	if b.closed {
		u.Incomplete = b.incomplete
		return u
	}
	u.Incomplete = b.failed || b.ctx.Err() != nil
	return u
}

// Buffered reports how many parser bytes are currently held. The value
// stays at or below MaxParseBytes.
func (b *Body) Buffered() int {
	n := b.json.held()
	if m := b.sse.held(); m > n {
		n = m
	}
	return n
}

func (b *Body) feed(p []byte) {
	if b.stream {
		b.sse.feed(p, b.applyEvent)
		return
	}
	b.json.feed(p, b.applyUsage)
}

func (b *Body) finishParse() {
	if b.stream {
		b.sse.finish(b.applyEvent)
	}
}

func (b *Body) applyEvent(payload []byte) {
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	var ev struct {
		Usage   *rawUsage `json:"usage"`
		Message *struct {
			Usage *rawUsage `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal(payload, &ev); err != nil {
		return
	}
	if ev.Message != nil && ev.Message.Usage != nil {
		b.applyUsage(*ev.Message.Usage)
	}
	if ev.Usage != nil {
		b.applyUsage(*ev.Usage)
	}
}

func (b *Body) applyUsage(raw rawUsage) {
	if raw.InputTokens != nil {
		b.usage.InputTokens = *raw.InputTokens
	}
	if raw.PromptTokens != nil {
		b.usage.InputTokens = *raw.PromptTokens
	}
	if raw.OutputTokens != nil {
		b.usage.OutputTokens = *raw.OutputTokens
	}
	if raw.CompletionTokens != nil {
		b.usage.OutputTokens = *raw.CompletionTokens
	}
	switch {
	case raw.TotalTokens != nil:
		b.usage.TotalTokens = *raw.TotalTokens
	case b.usage.InputTokens > 0 || b.usage.OutputTokens > 0:
		b.usage.TotalTokens = b.usage.InputTokens + b.usage.OutputTokens
	}
}

func (b *Body) drop() {
	b.json.reset()
	b.sse.reset()
}

func eventStream(contentType string) bool {
	media, _, err := mime.ParseMediaType(contentType)
	return err == nil && media == "text/event-stream"
}

// rawUsage holds only the token fields. Other keys are ignored, so
// response content never lands on the struct.
type rawUsage struct {
	InputTokens      *int64 `json:"input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	TotalTokens      *int64 `json:"total_tokens"`
}

// jsonScan walks a JSON body and captures only a usage object.
type jsonScan struct {
	inString   bool
	escape     bool
	key        []byte
	inKey      bool
	expectKey  bool
	sawUsage   bool
	afterColon bool
	capturing  bool
	cap        []byte
	overflow   bool
	depth      int
	capString  bool
	capEscape  bool
}

func (s *jsonScan) feed(p []byte, apply func(rawUsage)) {
	for _, c := range p {
		s.byte(c, apply)
	}
}

func (s *jsonScan) byte(c byte, apply func(rawUsage)) {
	if s.capturing {
		s.capture(c, apply)
		return
	}
	if s.inString {
		s.stringByte(c)
		return
	}
	if s.afterColon && s.sawUsage && c == '{' {
		s.startCapture()
		s.capture(c, apply)
		return
	}
	switch c {
	case '"':
		s.inString = true
		s.escape = false
		if s.expectKey {
			s.inKey = true
			s.key = s.key[:0]
		}
	case ':':
		if s.sawUsage {
			s.afterColon = true
		}
		s.expectKey = false
	case '{', '[':
		s.expectKey = c == '{'
		s.sawUsage = false
		s.afterColon = false
	case ',':
		s.expectKey = true
		s.sawUsage = false
		s.afterColon = false
	case ' ', '\t', '\n', '\r':
	default:
		if s.afterColon && s.sawUsage {
			// usage was not an object (null or a number). Ignore it.
			s.sawUsage = false
			s.afterColon = false
		}
		if c == '}' || c == ']' {
			s.expectKey = false
		}
	}
}

func (s *jsonScan) stringByte(c byte) {
	if s.escape {
		s.escape = false
		if s.inKey && len(s.key) < 32 {
			s.key = append(s.key, c)
		}
		return
	}
	if c == '\\' {
		s.escape = true
		return
	}
	if c == '"' {
		s.inString = false
		if s.inKey {
			s.sawUsage = string(s.key) == "usage"
			s.inKey = false
			s.expectKey = false
		}
		return
	}
	if s.inKey && len(s.key) < 32 {
		s.key = append(s.key, c)
	}
}

func (s *jsonScan) startCapture() {
	s.capturing = true
	s.cap = s.cap[:0]
	s.overflow = false
	s.depth = 0
	s.capString = false
	s.capEscape = false
	s.sawUsage = false
	s.afterColon = false
}

func (s *jsonScan) capture(c byte, apply func(rawUsage)) {
	if !s.overflow {
		if len(s.cap) >= MaxParseBytes {
			s.overflow = true
			s.cap = s.cap[:0]
		} else {
			s.cap = append(s.cap, c)
		}
	}
	if s.capString {
		if s.capEscape {
			s.capEscape = false
			return
		}
		if c == '\\' {
			s.capEscape = true
			return
		}
		if c == '"' {
			s.capString = false
		}
		return
	}
	switch c {
	case '"':
		s.capString = true
	case '{':
		s.depth++
	case '}':
		s.depth--
		if s.depth == 0 {
			s.capturing = false
			if !s.overflow {
				var raw rawUsage
				if err := json.Unmarshal(s.cap, &raw); err == nil {
					apply(raw)
				}
			}
			s.cap = s.cap[:0]
		}
	}
}

func (s *jsonScan) held() int {
	return len(s.key) + len(s.cap)
}

func (s *jsonScan) reset() {
	s.key = nil
	s.cap = nil
	s.inKey = false
	s.capturing = false
}

// sseScan splits an event stream into lines and parses data payloads.
type sseScan struct {
	line     []byte
	overflow bool
}

func (s *sseScan) feed(p []byte, apply func([]byte)) {
	for _, c := range p {
		if s.overflow {
			if c == '\n' {
				s.overflow = false
			}
			continue
		}
		if c == '\n' {
			s.emit(apply)
			continue
		}
		if len(s.line) >= MaxParseBytes {
			s.overflow = true
			s.line = s.line[:0]
			continue
		}
		s.line = append(s.line, c)
	}
}

func (s *sseScan) finish(apply func([]byte)) {
	if !s.overflow && len(s.line) > 0 {
		s.emit(apply)
	}
	s.line = s.line[:0]
	s.overflow = false
}

func (s *sseScan) emit(apply func([]byte)) {
	line := strings.TrimSuffix(string(s.line), "\r")
	s.line = s.line[:0]
	payload, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return
	}
	apply([]byte(strings.TrimSpace(payload)))
}

func (s *sseScan) held() int {
	return len(s.line)
}

func (s *sseScan) reset() {
	s.line = nil
	s.overflow = false
}
