package audit_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewEventSetsProxySourceAndWhitelistFields(t *testing.T) {
	ts := time.Date(2026, 12, 27, 15, 4, 5, 123456789, time.FixedZone("CET", 3600))
	ev := audit.NewEvent(audit.Fields{
		TenantID:   "org-1",
		AgentID:    "app-1",
		Time:       ts,
		Method:     http.MethodPost,
		Path:       "/v1/openai/v1/chat/completions?api_key=query-secret",
		DestHost:   "api.openai.com",
		Provider:   "openai",
		Model:      "gpt-4o",
		Status:     http.StatusOK,
		Bytes:      42,
		Duration:   1500 * time.Millisecond,
		Cache:      "MISS",
		Oversize:   false,
		ErrorClass: "",
		Tokens:     audit.TokenUsage{Input: 3, Output: 5, Total: 8, Incomplete: true, Reported: true, Repeated: true},
	})

	assert.Equal(t, audit.SourceProxy, ev.Source)
	assert.Equal(t, audit.TypeHTTPRequest, ev.Type)
	assert.Equal(t, "org-1", ev.TenantID)
	assert.Equal(t, "app-1", ev.AgentID)
	assert.Equal(t, http.MethodPost, ev.Meta.Method)
	assert.Equal(t, "/v1/openai/v1/chat/completions", ev.Meta.Path)
	assert.Equal(t, "api.openai.com", ev.Meta.DestHost)
	assert.Equal(t, "openai", ev.Meta.Provider)
	assert.Equal(t, "gpt-4o", ev.Meta.Model)
	assert.Equal(t, http.StatusOK, ev.Meta.Status)
	assert.EqualValues(t, 42, ev.Meta.Bytes)
	assert.EqualValues(t, 1500, ev.Meta.DurationMS)
	assert.Equal(t, "MISS", ev.Meta.Cache)
	assert.False(t, ev.Meta.Oversize)
	assert.Empty(t, ev.Meta.ErrorClass)
	assert.Equal(t, audit.TokenUsage{Input: 3, Output: 5, Total: 8, Incomplete: true, Reported: true, Repeated: true}, ev.Meta.Tokens)
	assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`, ev.EventID)
	assert.Equal(t, "2026-12-27T14:04:05.123456Z", ev.TSHost)
}

func TestSerializedEventOmitsPromptsHeadersKeysAndQuery(t *testing.T) {
	prompt := "secret-prompt-do-not-audit"
	response := "secret-response-do-not-audit"
	authz := "Bearer provider-secret-token"
	apiKey := "sk-ant-secret-key"
	proxieKey := "proxie-secret-key"
	query := "api_key=query-secret-value"

	body := `{"model":"claude-3-5-sonnet","messages":[{"role":"user","content":"` + prompt + `"}]}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/anthropic/v1/messages?"+query, strings.NewReader(body))
	req.Header.Set("Authorization", authz)
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set(auth.Header, proxieKey)

	buffered, err := proxy.ReadBody(req, 1<<20)
	require.NoError(t, err)

	dest, err := url.Parse("https://api.anthropic.com")
	require.NoError(t, err)

	ev := audit.NewEvent(audit.Fields{
		TenantID: "acme",
		AgentID:  "acme",
		Time:     time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC),
		Method:   req.Method,
		Path:     req.URL.RequestURI(),
		DestHost: audit.DestHost(dest),
		Provider: audit.Provider(req.URL.Path, audit.DestHost(dest)),
		Model:    audit.ModelFromBody(buffered.Bytes, buffered.Oversize),
		Status:   http.StatusOK,
		Bytes:    int64(len(response)),
		Duration: 12 * time.Millisecond,
		Cache:    "MISS",
	})

	raw, err := ev.Marshal()
	require.NoError(t, err)
	serialized := string(raw)

	for _, leak := range []string{prompt, response, authz, apiKey, proxieKey, query, "query-secret-value", "Authorization", "x-api-key", auth.Header} {
		assert.NotContains(t, serialized, leak)
	}
	assert.Contains(t, serialized, `"model":"claude-3-5-sonnet"`)
	assert.Contains(t, serialized, `"path":"/v1/anthropic/v1/messages"`)
	assert.Contains(t, serialized, `"provider":"anthropic"`)
	assert.Contains(t, serialized, `"source":"proxy"`)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.ElementsMatch(t, []string{"event_id", "tenant_id", "agent_id", "source", "type", "ts_host", "meta"}, keys(decoded))
	meta, ok := decoded["meta"].(map[string]any)
	require.True(t, ok)
	assert.ElementsMatch(t, []string{
		"method", "path", "dest_host", "provider", "model", "status", "bytes",
		"duration_ms", "cache", "oversize", "error_class", "tokens",
	}, keys(meta))
}

func TestNewEventKeepsTheGivenType(t *testing.T) {
	assert.Equal(t, audit.TypeUpstreamCall, audit.NewEvent(audit.Fields{Type: audit.TypeUpstreamCall}).Type)
}

func TestSerializedTokensSayWhetherTheyCount(t *testing.T) {
	raw, err := audit.NewEvent(audit.Fields{Tokens: audit.TokenUsage{Total: 8, Reported: true, Repeated: true}}).Marshal()
	require.NoError(t, err)

	assert.Contains(t, string(raw), `"tokens":{"input":0,"output":0,"total":8,"incomplete":false,"reported":true,"repeated":true}`)
}

func TestNewEventLimitsCallerControlledStrings(t *testing.T) {
	long := strings.Repeat("a", 255) + strings.Repeat("ä", 1<<20)
	ev := audit.NewEvent(audit.Fields{Method: long, Path: "/" + long, Model: long})

	assert.Equal(t, strings.Repeat("a", 255), ev.Meta.Model, "a character is never cut in half")
	assert.LessOrEqual(t, len(ev.Meta.Path), 2048)
	assert.LessOrEqual(t, len(ev.Meta.Method), 32)
}

func TestNewEventIDsAreUnique(t *testing.T) {
	a := audit.NewEvent(audit.Fields{TenantID: "t", AgentID: "a"})
	b := audit.NewEvent(audit.Fields{TenantID: "t", AgentID: "a"})
	assert.NotEqual(t, a.EventID, b.EventID)
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
