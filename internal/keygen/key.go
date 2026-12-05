// Package keygen builds cache keys. The same upstream request always
// produces the same key, and anything the design keeps out of the key
// (auth headers, a reordered JSON object, insignificant whitespace) cannot
// change it.
package keygen

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/schmenniooo/proxie/internal/config"
)

// keyVersion is part of every key so a future change of what the hash
// covers can invalidate every stored entry at once.
const keyVersion = "proxie_v1"

// Key is the cache key of r for tenant.
//
// body is the raw request body; nil and empty are the same. headers names
// the headers that can change the response (an empty list includes none).
// ignore names top-level JSON fields left out of the hash, such as user or
// metadata. The key is proxie_v1_<tenant>_<sha256>. The hash covers the
// tenant's upstream URL, the method, the escaped path, the raw query, the
// listed headers and the canonical body. JSON objects have sorted keys and
// no insignificant whitespace, numbers stay exactly as sent and array order
// is kept. A body that is not one JSON value is hashed unchanged, which is
// the safe choice: it may miss, but it never collides with a different body.
func Key(tenant config.Tenant, r *http.Request, body []byte, headers, ignore []string) string {
	sum := sha256.Sum256(preimage(tenant, r, canonicalBody(body, ignore), headers))
	return fmt.Sprintf("%s_%s_%x", keyVersion, tenant.Name, sum[:])
}

// preimage is the hash input. Each field is length-prefixed so a value can
// never be read as the next field: "POST" + "/v1" and "POS" + "T/v1" differ.
// The order is upstream URL, method, escaped path, raw query, then each
// listed header that the request actually carries (name, then values, in
// the request's order), then the body.
func preimage(tenant config.Tenant, r *http.Request, body []byte, headers []string) []byte {
	var buf []byte
	upstream := ""
	if tenant.UpstreamURL != nil {
		// The URL is only hashed, never logged. A changed upstream must not
		// serve entries stored for the previous one.
		upstream = tenant.UpstreamURL.String()
	}
	buf = appendField(buf, upstream)
	buf = appendField(buf, r.Method)
	path, query := "", ""
	if r.URL != nil {
		// EscapedPath keeps the caller's encoding: a%2Fb stays a%2Fb.
		path, query = r.URL.EscapedPath(), r.URL.RawQuery
	}
	buf = appendField(buf, path)
	buf = appendField(buf, query)
	for _, name := range allowList(headers) {
		vals := r.Header.Values(name)
		if len(vals) == 0 {
			continue
		}
		buf = appendField(buf, name)
		for _, v := range vals {
			buf = appendField(buf, v)
		}
	}
	return appendField(buf, string(body))
}

func appendField(dst []byte, s string) []byte {
	dst = strconv.AppendInt(dst, int64(len(s)), 10)
	dst = append(dst, ':')
	dst = append(dst, s...)
	return dst
}

// allowList returns the header names, lowercased, deduplicated and sorted,
// so header order in the config cannot change the key.
func allowList(headers []string) []string {
	seen := make(map[string]struct{}, len(headers))
	out := make([]string, 0, len(headers))
	for _, name := range headers {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// canonicalBody returns the canonical JSON of body, or body itself when it
// is not a single JSON value. ignore fields are removed from a top-level
// object only; a missing field is left as it is.
func canonicalBody(body []byte, ignore []string) []byte {
	if len(body) == 0 {
		return body
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	// UseNumber keeps the digits exactly as sent. Decoding into float64
	// would turn 1.0 and 1e2 into 1 and 100, and two different requests
	// would share an entry.
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return body
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		// A second value, or trailing junk, means this is not one JSON
		// value. Hash the raw bytes.
		return body
	}
	if obj, ok := v.(map[string]any); ok {
		for _, field := range ignore {
			delete(obj, field)
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return body
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}
