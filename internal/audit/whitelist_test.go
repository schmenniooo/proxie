package audit_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelFromBodyReadsTopLevelModel(t *testing.T) {
	assert.Equal(t, "gpt-4o", audit.ModelFromBody([]byte(`{"model":"gpt-4o","messages":[]}`), false))
	assert.Equal(t, "claude-3-5-sonnet", audit.ModelFromBody([]byte(`{"model":"claude-3-5-sonnet"}`), false))
}

func TestModelFromBodyMissingOrUnreadableIsEmpty(t *testing.T) {
	for _, body := range [][]byte{
		nil,
		{},
		[]byte(`{"messages":[{"content":"hello"}]}`),
		[]byte(`{"model":12}`),
		[]byte(`{"model":{"name":"gpt-4o"}}`),
		[]byte(`not-json`),
		[]byte(`{"model":"gpt-4o"`),
		[]byte(`[]`),
	} {
		assert.Empty(t, audit.ModelFromBody(body, false), "%q", body)
	}
}

func TestModelFromBodyMatchesTheKeyExactly(t *testing.T) {
	assert.Equal(t, "real", audit.ModelFromBody([]byte(`{"model":"real","Model":"spoofed"}`), false))
	assert.Empty(t, audit.ModelFromBody([]byte(`{"MODEL":"spoofed"}`), false))
}

func TestModelFromBodyOversizeIsEmpty(t *testing.T) {
	assert.Empty(t, audit.ModelFromBody([]byte(`{"model":"gpt-4o"}`), true))
	assert.Empty(t, audit.ModelFromBody(nil, true))
}

func TestPathWithoutQueryDropsQueryString(t *testing.T) {
	assert.Equal(t, "/v1/openai/v1/chat/completions", audit.PathWithoutQuery("/v1/openai/v1/chat/completions?api_key=secret&foo=bar"))
	assert.Equal(t, "/v1/messages", audit.PathWithoutQuery("/v1/messages"))
	assert.Empty(t, audit.PathWithoutQuery("?key=secret"))
}

func TestDestHostKeepsHostAndDropsCredentials(t *testing.T) {
	u, err := url.Parse("https://user:pass@api.openai.com:443/v1?key=secret")
	require.NoError(t, err)
	assert.Equal(t, "api.openai.com:443", audit.DestHost(u))
	assert.Empty(t, audit.DestHost(nil))
}

func TestErrorClassTimeoutAndUnreachable(t *testing.T) {
	assert.Empty(t, audit.ErrorClass(nil))
	assert.Equal(t, audit.ErrorTimeout, audit.ErrorClass(context.DeadlineExceeded))
	assert.Equal(t, audit.ErrorTimeout, audit.ErrorClass(fmt.Errorf("upstream: %w", context.DeadlineExceeded)))
	assert.Equal(t, audit.ErrorUnreachable, audit.ErrorClass(errors.New("connection refused")))
}

func TestErrorClassDoesNotBlameTheUpstreamForTheCaller(t *testing.T) {
	assert.Equal(t, audit.ErrorCanceled, audit.ErrorClass(fmt.Errorf("upstream post: %w", context.Canceled)))
	assert.Equal(t, audit.ErrorInvalidRequest, audit.ErrorClass(fmt.Errorf("forward: %w", proxy.ErrInvalidPath)))
}
