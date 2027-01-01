// Package audit builds metadata-only events for proxied requests.
//
// An event carries a fixed whitelist: tenant, agent, time, method, path
// without the query, destination host, provider, model, status, bytes,
// duration, cache status, oversize and error class. Prompts, responses,
// headers, query strings and keys are never copied in. Callers fill
// Fields one value at a time; NewEvent does not take a request, a
// response or a header map, so a new field on those types cannot slip
// into the event.
package audit

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

const (
	// DomainPrefix is the spec v0 domain separator for hashes and
	// signatures. Later signing code prefixes payloads with it.
	DomainPrefix = "audit:"

	// SourceProxy marks an event produced by this proxy.
	SourceProxy = "proxy"

	// TypeHTTPRequest is the event type of one proxied HTTP request.
	TypeHTTPRequest = "http_request"

	// TypeUpstreamCall is the event type of a provider call whose response no
	// request received, because every caller left before it finished. It
	// records the tokens the call spent.
	TypeUpstreamCall = "upstream_call"

	// Limits in bytes of the strings a caller controls.
	maxMethodLen = 32
	maxPathLen   = 2048
	maxModelLen  = 256
)

// TokenUsage is the token volume of a response. Only the counts are
// stored. Incomplete is set when the response ended before usage could
// be read. Reported is false when the response carried no counts, so they are
// unknown and not 0. Repeated is set when the request did not spend the tokens
// itself, for example a cache hit: leave those out when adding up spend.
type TokenUsage struct {
	Input      int  `json:"input"`
	Output     int  `json:"output"`
	Total      int  `json:"total"`
	Incomplete bool `json:"incomplete"`
	Reported   bool `json:"reported"`
	Repeated   bool `json:"repeated"`
}

// Meta is the whitelist of request metadata. Every field is set
// explicitly by NewEvent.
type Meta struct {
	Method     string     `json:"method"`
	Path       string     `json:"path"`
	DestHost   string     `json:"dest_host"`
	Provider   string     `json:"provider"`
	Model      string     `json:"model"`
	Status     int        `json:"status"`
	Bytes      int64      `json:"bytes"`
	DurationMS int64      `json:"duration_ms"`
	Cache      string     `json:"cache"`
	Oversize   bool       `json:"oversize"`
	ErrorClass string     `json:"error_class"`
	Tokens     TokenUsage `json:"tokens"`
}

// Event is one producer-side audit event. Sequence numbers, hashes and
// signatures are added later by the emitter.
type Event struct {
	EventID  string `json:"event_id"`
	TenantID string `json:"tenant_id"`
	AgentID  string `json:"agent_id"`
	Source   string `json:"source"`
	Type     string `json:"type"`
	TSHost   string `json:"ts_host"`
	Meta     Meta   `json:"meta"`
}

// Fields is the whitelist input of NewEvent. Path may still carry a
// query; NewEvent stores the path alone.
type Fields struct {
	Type       string
	TenantID   string
	AgentID    string
	Time       time.Time
	Method     string
	Path       string
	DestHost   string
	Provider   string
	Model      string
	Status     int
	Bytes      int64
	Duration   time.Duration
	Cache      string
	Oversize   bool
	ErrorClass string
	Tokens     TokenUsage
}

// NewEvent builds an event from f. Each field is copied on its own.
// A zero Time becomes the current UTC time. The event id is a lowercase
// UUID. Source is always proxy, and an empty Type is http_request. Method, path and model come from the caller and
// are cut to a fixed length, because events wait in memory.
func NewEvent(f Fields) Event {
	ts := f.Time
	if ts.IsZero() {
		ts = time.Now()
	}
	return Event{
		EventID:  newEventID(),
		TenantID: f.TenantID,
		AgentID:  f.AgentID,
		Source:   SourceProxy,
		Type:     cmp.Or(f.Type, TypeHTTPRequest),
		TSHost:   formatTS(ts),
		Meta: Meta{
			Method:     bounded(f.Method, maxMethodLen),
			Path:       bounded(PathWithoutQuery(f.Path), maxPathLen),
			DestHost:   f.DestHost,
			Provider:   f.Provider,
			Model:      bounded(f.Model, maxModelLen),
			Status:     f.Status,
			Bytes:      f.Bytes,
			DurationMS: f.Duration.Milliseconds(),
			Cache:      f.Cache,
			Oversize:   f.Oversize,
			ErrorClass: f.ErrorClass,
			Tokens: TokenUsage{
				Input:      f.Tokens.Input,
				Output:     f.Tokens.Output,
				Total:      f.Tokens.Total,
				Incomplete: f.Tokens.Incomplete,
				Reported:   f.Tokens.Reported,
				Repeated:   f.Tokens.Repeated,
			},
		},
	}
}

// Marshal returns the event as JSON with only the whitelist keys.
func (e Event) Marshal() ([]byte, error) {
	out := Event{
		EventID:  e.EventID,
		TenantID: e.TenantID,
		AgentID:  e.AgentID,
		Source:   e.Source,
		Type:     e.Type,
		TSHost:   e.TSHost,
		Meta: Meta{
			Method:     e.Meta.Method,
			Path:       PathWithoutQuery(e.Meta.Path),
			DestHost:   e.Meta.DestHost,
			Provider:   e.Meta.Provider,
			Model:      e.Meta.Model,
			Status:     e.Meta.Status,
			Bytes:      e.Meta.Bytes,
			DurationMS: e.Meta.DurationMS,
			Cache:      e.Meta.Cache,
			Oversize:   e.Meta.Oversize,
			ErrorClass: e.Meta.ErrorClass,
			Tokens: TokenUsage{
				Input:      e.Meta.Tokens.Input,
				Output:     e.Meta.Tokens.Output,
				Total:      e.Meta.Tokens.Total,
				Incomplete: e.Meta.Tokens.Incomplete,
				Reported:   e.Meta.Tokens.Reported,
				Repeated:   e.Meta.Tokens.Repeated,
			},
		},
	}
	return json.Marshal(out)
}

// bounded returns at most limit bytes of s without cutting a character in half.
// The result is a copy, so it does not keep a long s in memory.
func bounded(s string, limit int) string {
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "")
	}
	return strings.Clone(s)
}

func formatTS(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000Z")
}

func newEventID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hexed := hex.EncodeToString(b[:])
	return hexed[0:8] + "-" + hexed[8:12] + "-" + hexed[12:16] + "-" + hexed[16:20] + "-" + hexed[20:32]
}
