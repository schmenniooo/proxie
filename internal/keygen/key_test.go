package keygen_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/keygen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tenant(t *testing.T, name, rawURL string) config.Tenant {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	return config.Tenant{Name: name, UpstreamURL: u}
}

func key(t *testing.T, ten config.Tenant, method, target, body string, header http.Header, allow, ignore []string) string {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "http://proxie"+target, nil)
	// ParseRequestURI keeps percent-encoding in RawPath, which EscapedPath
	// then returns. url.Parse of a full URL does not.
	u, err := url.ParseRequestURI(target)
	require.NoError(t, err)
	req.URL = u
	if header != nil {
		req.Header = header.Clone()
	}
	return keygen.Key(ten, req, []byte(body), allow, ignore)
}

func TestKeyShape(t *testing.T) {
	got := key(t, tenant(t, "acme", "https://api.anthropic.com"), http.MethodPost, "/v1/messages", "", nil, nil, nil)

	assert.Regexp(t, `^proxie_v1_acme_[0-9a-f]{64}$`, got)
	assert.Equal(t, got, key(t, tenant(t, "acme", "https://api.anthropic.com"), http.MethodPost, "/v1/messages", "", nil, nil, nil))
}

func TestKeyCoversRequestAndUpstream(t *testing.T) {
	ten := tenant(t, "acme", "https://api.anthropic.com")
	base := key(t, ten, http.MethodPost, "/v1/messages?x=1", `{"a":1}`, nil, nil, nil)

	assert.NotEqual(t, base, key(t, ten, http.MethodGet, "/v1/messages?x=1", `{"a":1}`, nil, nil, nil))
	assert.NotEqual(t, base, key(t, ten, http.MethodPost, "/v1/models?x=1", `{"a":1}`, nil, nil, nil))
	assert.NotEqual(t, base, key(t, ten, http.MethodPost, "/v1/messages?x=2", `{"a":1}`, nil, nil, nil))
	// Query order is part of the request as sent, so it stays in the key.
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages?b=1&a=2", `{"a":1}`, nil, nil, nil),
		key(t, ten, http.MethodPost, "/v1/messages?a=2&b=1", `{"a":1}`, nil, nil, nil),
	)
	assert.NotEqual(t, base, key(t, ten, http.MethodPost, "/v1/messages?x=1", `{"a":2}`, nil, nil, nil))
	assert.NotEqual(t, base, key(t, tenant(t, "other", "https://api.anthropic.com"), http.MethodPost, "/v1/messages?x=1", `{"a":1}`, nil, nil, nil))
	assert.NotEqual(t, base, key(t, tenant(t, "acme", "https://api.openai.com"), http.MethodPost, "/v1/messages?x=1", `{"a":1}`, nil, nil, nil))
	withSecret := key(t, tenant(t, "acme", "https://user:s3cret@api.anthropic.com"), http.MethodPost, "/v1/messages?x=1", `{"a":1}`, nil, nil, nil)
	assert.NotEqual(t, base, withSecret)
	assert.NotContains(t, withSecret, "s3cret")
}

func TestKeyKeepsPathEncoding(t *testing.T) {
	ten := tenant(t, "acme", "https://api.anthropic.com")

	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/files/a%2Fb", "", nil, nil, nil),
		key(t, ten, http.MethodPost, "/files/a/b", "", nil, nil, nil),
	)
}

func TestKeyCanonicalJSON(t *testing.T) {
	ten := tenant(t, "acme", "https://api.anthropic.com")
	allow := []string{"content-type"}
	same := key(t, ten, http.MethodPost, "/v1/messages", `{"b":1,"a":{"d":1,"c":2},"n":1.0}`, nil, allow, nil)

	assert.Equal(t, same, key(t, ten, http.MethodPost, "/v1/messages", "{\n  \"a\": {\"c\": 2, \"d\": 1}, \"b\": 1, \"n\": 1.0}\n", nil, allow, nil))
	assert.Equal(t, same, key(t, ten, http.MethodPost, "/v1/messages", `{"n":1.0,"a":{"c":2,"d":1},"b":1}`, nil, allow, nil))
	assert.NotEqual(t, same, key(t, ten, http.MethodPost, "/v1/messages", `{"b":1,"a":{"d":1,"c":2},"n":1}`, nil, allow, nil),
		"1 and 1.0 are different requests")
	assert.NotEqual(t, same, key(t, ten, http.MethodPost, "/v1/messages", `{"b":1,"a":{"d":1,"c":2},"n":1e0}`, nil, allow, nil))
	// Integers past 2^53 must not collapse the way float64 would.
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages", `{"n":9007199254740993}`, nil, nil, nil),
		key(t, ten, http.MethodPost, "/v1/messages", `{"n":9007199254740992}`, nil, nil, nil),
	)
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages", `[1,2,{"b":1,"a":2}]`, nil, nil, nil),
		key(t, ten, http.MethodPost, "/v1/messages", `[2,1,{"a":2,"b":1}]`, nil, nil, nil),
	)
	assert.Equal(t,
		key(t, ten, http.MethodPost, "/v1/messages", `{"t":"a<b&c"}`, nil, nil, nil),
		key(t, ten, http.MethodPost, "/v1/messages", `{"t":"a\u003cb&c"}`, nil, nil, nil),
	)
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages", `{"stream":false}`, nil, nil, nil),
		key(t, ten, http.MethodPost, "/v1/messages", `{"stream":true}`, nil, nil, nil),
	)
}

func TestKeyRawBodyWhenNotJSON(t *testing.T) {
	ten := tenant(t, "acme", "https://api.anthropic.com")
	raw := key(t, ten, http.MethodPost, "/v1/messages", "not-json", nil, nil, nil)

	assert.NotEqual(t, raw, key(t, ten, http.MethodPost, "/v1/messages", "not-json ", nil, nil, nil))
	assert.NotEqual(t, raw, key(t, ten, http.MethodPost, "/v1/messages", `{"a":1} trailing`, nil, nil, nil))
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages", `{"a":1}`, nil, nil, nil),
		key(t, ten, http.MethodPost, "/v1/messages", `{"a":1} trailing`, nil, nil, nil),
	)
}

func TestKeyIgnoreFields(t *testing.T) {
	ten := tenant(t, "acme", "https://api.anthropic.com")
	ignore := []string{"user", "metadata"}
	base := key(t, ten, http.MethodPost, "/v1/messages", `{"model":"m","user":"a","metadata":{"k":1}}`, nil, nil, ignore)

	assert.Equal(t, base, key(t, ten, http.MethodPost, "/v1/messages", `{"user":"b","model":"m"}`, nil, nil, ignore))
	assert.NotEqual(t, base, key(t, ten, http.MethodPost, "/v1/messages", `{"model":"other","user":"a"}`, nil, nil, ignore))
	// The ignore list is case sensitive and only applies to a top-level object.
	assert.NotEqual(t, base, key(t, ten, http.MethodPost, "/v1/messages", `{"model":"m","User":"a"}`, nil, nil, ignore))
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages", `{"outer":{"user":"a"}}`, nil, nil, ignore),
		key(t, ten, http.MethodPost, "/v1/messages", `{"outer":{"user":"b"}}`, nil, nil, ignore),
	)
	// A non-JSON body cannot drop fields, so the raw bytes stay in the hash.
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages", `user=a`, nil, nil, ignore),
		key(t, ten, http.MethodPost, "/v1/messages", `user=b`, nil, nil, ignore),
	)
}

func TestKeyHeaderAllowList(t *testing.T) {
	ten := tenant(t, "acme", "https://api.anthropic.com")
	allow := []string{"content-type", "anthropic-version", "anthropic-beta"}
	base := key(t, ten, http.MethodPost, "/v1/messages", `{}`, http.Header{
		"Content-Type":      {"application/json"},
		"Anthropic-Version": {"2023-06-01"},
		"Authorization":     {"Bearer one"},
		"User-Agent":        {"sdk"},
		"X-Request-Id":      {"r1"},
	}, allow, nil)

	// Header.Set canonicalizes names, which is what a real request does, so
	// "content-type" and "Content-Type" are the same header.
	lower := http.Header{}
	lower.Set("content-type", "application/json")
	lower.Set("anthropic-version", "2023-06-01")
	lower.Set("Authorization", "Bearer two")
	lower.Set("User-Agent", "other")
	lower.Set("X-Request-Id", "r2")
	assert.Equal(t, base, key(t, ten, http.MethodPost, "/v1/messages", `{}`, lower, allow, nil))
	assert.NotEqual(t, base, key(t, ten, http.MethodPost, "/v1/messages", `{}`, http.Header{
		"Content-Type":      {"application/json"},
		"Anthropic-Version": {"2024-01-01"},
	}, allow, nil))
	assert.NotEqual(t, base, key(t, ten, http.MethodPost, "/v1/messages", `{}`, http.Header{
		"Content-Type": {"text/plain"},
	}, allow, nil))
	// A repeated header is not the same as one value that contains a comma.
	assert.NotEqual(t,
		key(t, ten, http.MethodPost, "/v1/messages", `{}`, http.Header{"Anthropic-Beta": {"a", "b"}}, allow, nil),
		key(t, ten, http.MethodPost, "/v1/messages", `{}`, http.Header{"Anthropic-Beta": {"a,b"}}, allow, nil),
	)
	// An empty allow-list includes no headers, even ones in the default list.
	withType := key(t, ten, http.MethodPost, "/v1/messages", `{}`, http.Header{"Content-Type": {"application/json"}}, nil, nil)
	without := key(t, ten, http.MethodPost, "/v1/messages", `{}`, nil, nil, nil)
	assert.Equal(t, withType, without)
	assert.Equal(t, withType, key(t, ten, http.MethodPost, "/v1/messages", `{}`, http.Header{"Content-Type": {"text/plain"}}, []string{}, nil))
}
