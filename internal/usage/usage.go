// Package usage records the token and byte volume of a proxied response
// without keeping the response content.
package usage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"
)

// MaxParseBytes is the most the parser holds at once. A longer usage object
// is skipped; the body is still passed through and counted.
const MaxParseBytes = 64 << 10

// maxKeyBytes is enough to tell the keys the parser looks for apart.
const maxKeyBytes = 32

// Usage is the token and byte volume of one response. InputTokens includes
// tokens written to or read from the provider's prompt cache. Incomplete is
// set when the body was not read to a clean end (the caller left, the
// upstream broke, or no first piece arrived) or a stream ended before its
// final counts. Reported is set when the response carried token counts, so
// it separates "0 tokens" from "unknown". Repeated is set by the proxy
// handler when this request did not spend the tokens itself, for example a
// cache hit. Leave those out of a sum.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	TotalTokens  int64
	Bytes        int64
	Incomplete   bool
	Reported     bool
	Repeated     bool
}

// NoBody is the usage of a response that never produced a body, such as
// an upstream timeout before the first stream piece.
func NoBody() Usage {
	return Usage{Incomplete: true}
}

// Body wraps a response body. Read returns the upstream bytes unchanged
// and records usage as they pass. Close drops the parse buffer.
type Body struct {
	ctx    context.Context
	inner  io.ReadCloser
	stream bool
	scan   usageScan
	line   lineScan

	bytes  int64
	tokens tokens
	eof    bool
	once   sync.Once
}

// Wrap returns a Body that observes r. contentType selects JSON or
// event-stream parsing. A nil r is treated as an empty body. ctx is the
// caller's: an end that is read after it was cancelled is not a clean one,
// because cancelling the upstream request can look like EOF.
func Wrap(ctx context.Context, r io.ReadCloser, contentType string) *Body {
	if r == nil {
		r = http.NoBody
	}
	stream := eventStream(contentType)
	return &Body{ctx: ctx, inner: r, stream: stream, scan: usageScan{wrapped: stream}}
}

// Read passes bytes through and feeds the parser. The returned slice is
// the upstream data, never a rewritten copy.
func (b *Body) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if n > 0 {
		b.bytes += int64(n)
		b.feed(p[:n])
	}
	if errors.Is(err, io.EOF) && b.ctx.Err() == nil {
		b.eof = true
	}
	return n, err
}

// Close closes the upstream body and drops the parse buffer.
func (b *Body) Close() error {
	var err error
	b.once.Do(func() {
		b.scan.reset()
		err = b.inner.Close()
	})
	return err
}

// Usage returns the counts collected so far. They are Incomplete until the
// body was read to its end. A caller that leaves after that does not change
// them.
func (b *Body) Usage() Usage {
	u := b.tokens.usage()
	u.Bytes = b.bytes
	u.Incomplete = !b.eof || b.tokens.provisional
	return u
}

// Buffered reports how many parser bytes are currently held. The value
// stays at or below MaxParseBytes.
func (b *Body) Buffered() int {
	return len(b.scan.key) + len(b.scan.object)
}

func (b *Body) feed(p []byte) {
	for _, c := range p {
		if b.stream && !b.line.data(c) {
			// Every event line is a JSON document of its own.
			b.scan.reset()
			continue
		}
		b.scan.next(c, b.tokens.apply)
	}
}

func eventStream(contentType string) bool {
	media, _, err := mime.ParseMediaType(contentType)
	return err == nil && media == "text/event-stream"
}

// rawUsage holds only the token fields. Other keys are ignored, so
// response content never lands on the struct.
type rawUsage struct {
	InputTokens      *int64 `json:"input_tokens"`
	CacheWriteTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadTokens  *int64 `json:"cache_read_input_tokens"`
	OutputTokens     *int64 `json:"output_tokens"`
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
	TotalTokens      *int64 `json:"total_tokens"`
}

// tokens collects the counts of one response. A stream reports them more
// than once; a later figure replaces the earlier one.
type tokens struct {
	// Anthropic reports cached input next to input_tokens. OpenAI already
	// includes it in prompt_tokens, also when a gateway sends both.
	input, cacheWrite, cacheRead int64
	cacheIncluded                bool
	output, total                int64
	reported                     bool
	// provisional is set while only Anthropic's message_start was seen. Its
	// output count is a placeholder until message_delta.
	provisional bool
}

func (t *tokens) apply(raw rawUsage, messageStart bool) {
	set := func(dst, src *int64) {
		if src != nil {
			*dst = *src
			t.reported = true
		}
	}
	set(&t.input, raw.InputTokens)
	set(&t.input, raw.PromptTokens)
	set(&t.cacheWrite, raw.CacheWriteTokens)
	set(&t.cacheRead, raw.CacheReadTokens)
	set(&t.output, raw.OutputTokens)
	set(&t.output, raw.CompletionTokens)
	if raw.InputTokens != nil || raw.PromptTokens != nil {
		t.cacheIncluded = raw.PromptTokens != nil
	}
	if messageStart {
		t.provisional = true
	} else if raw.OutputTokens != nil || raw.CompletionTokens != nil {
		t.provisional = false
	}
	t.total = t.allInput() + t.output
	set(&t.total, raw.TotalTokens)
}

func (t *tokens) allInput() int64 {
	if t.cacheIncluded {
		return t.input
	}
	return t.input + t.cacheWrite + t.cacheRead
}

func (t *tokens) usage() Usage {
	return Usage{
		InputTokens:  t.allInput(),
		OutputTokens: t.output,
		TotalTokens:  t.total,
		Reported:     t.reported,
	}
}

const dataField = "data:"

// lineScan finds the payload of the data lines of an event stream.
type lineScan struct {
	matched int
	skip    bool
}

// data reports whether c belongs to the payload of a data line.
func (l *lineScan) data(c byte) bool {
	switch {
	case c == '\n' || c == '\r':
		*l = lineScan{}
		return false
	case l.skip:
		return false
	case l.matched == len(dataField):
		return true
	case c == dataField[l.matched]:
		l.matched++
	default:
		l.skip = true
	}
	return false
}

// usageScan walks a JSON document and captures only the provider's usage
// object. It goes by position, so a "usage" key inside the content, such as
// a tool call argument, is not mistaken for it.
type usageScan struct {
	// wrapped also accepts usage one level down in "message" (Anthropic
	// message_start) or "response" (OpenAI Responses API) stream events.
	wrapped bool

	depth     int
	wrapper   string // key of the open object at depth 2, if it is one of these
	inString  bool
	escape    bool
	expectKey bool
	inKey     bool
	key       []byte // last key read where usage may appear

	capturing   bool
	object      []byte
	objectDepth int
	overflow    bool
}

// reset makes the scan ready for the next document and drops its buffers.
func (s *usageScan) reset() {
	*s = usageScan{wrapped: s.wrapped}
}

func (s *usageScan) next(c byte, apply func(raw rawUsage, messageStart bool)) {
	if s.capturing {
		s.capture(c, apply)
		return
	}
	if s.inString {
		s.stringByte(c)
		return
	}
	switch c {
	case '"':
		s.inString = true
		s.inKey = s.expectKey
		s.expectKey = false
		if s.inKey {
			s.key = s.key[:0]
		}
	case '{':
		if s.usageLevel() && string(s.key) == "usage" {
			s.capturing = true
			s.capture(c, apply)
			return
		}
		s.open()
		if key := string(s.key); s.depth == 2 && s.wrapped && (key == "message" || key == "response") {
			s.wrapper = key
		}
		s.expectKey = s.usageLevel()
		s.key = s.key[:0]
	case '[':
		s.open()
		s.key = s.key[:0]
	case '}', ']':
		if s.depth == 2 {
			s.wrapper = ""
		}
		s.depth--
		s.expectKey = false
		s.key = s.key[:0]
	case ',':
		s.expectKey = s.usageLevel()
		s.key = s.key[:0]
	}
}

func (s *usageScan) open() {
	s.depth++
	s.expectKey = false
}

// usageLevel reports whether a usage object may appear at this depth.
func (s *usageScan) usageLevel() bool {
	return s.depth == 1 || s.depth == 2 && s.wrapper != ""
}

// stringByte handles a byte inside a string. Only keys are kept, and only
// where usage may appear.
func (s *usageScan) stringByte(c byte) {
	switch {
	case s.escape:
		s.escape = false
	case c == '\\':
		s.escape = true
	case c == '"':
		s.inString = false
		s.inKey = false
		return
	}
	if s.inKey && len(s.key) < maxKeyBytes {
		s.key = append(s.key, c)
	}
}

// capture collects the usage object up to its closing brace.
func (s *usageScan) capture(c byte, apply func(raw rawUsage, messageStart bool)) {
	if len(s.object) >= MaxParseBytes {
		s.overflow = true
		s.object = nil
	}
	if !s.overflow {
		s.object = append(s.object, c)
	}
	if s.inString {
		s.stringByte(c)
		return
	}
	switch c {
	case '"':
		s.inString = true
	case '{':
		s.objectDepth++
	case '}':
		s.objectDepth--
		if s.objectDepth > 0 {
			return
		}
		var raw rawUsage
		if !s.overflow && json.Unmarshal(s.object, &raw) == nil {
			apply(raw, s.wrapper == "message")
		}
		s.capturing, s.overflow = false, false
		s.object = nil
		s.key = s.key[:0]
	}
}
