package usage_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/schmenniooo/proxie/internal/usage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nopCloser struct{ io.Reader }

func (nopCloser) Close() error { return nil }

type errAfter struct {
	r   io.Reader
	err error
}

func (e errAfter) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		return n, e.err
	}
	return n, err
}

func (errAfter) Close() error { return nil }

func readAll(t *testing.T, body io.ReadCloser) string {
	t.Helper()
	b, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	return string(b)
}

func TestNonStreamReadsUsageFromJSON(t *testing.T) {
	payload := `{"id":"msg_1","content":[{"type":"text","text":"secret-response"}],"usage":{"input_tokens":11,"output_tokens":7}}`
	body := usage.Wrap(nopCloser{strings.NewReader(payload)}, "application/json")

	got := readAll(t, body)

	assert.Equal(t, payload, got)
	u := body.Usage()
	assert.Equal(t, int64(11), u.InputTokens)
	assert.Equal(t, int64(7), u.OutputTokens)
	assert.Equal(t, int64(18), u.TotalTokens)
	assert.Equal(t, int64(len(payload)), u.Bytes)
	assert.False(t, u.Incomplete)
}

func TestNonStreamReadsOpenAIUsage(t *testing.T) {
	payload := `{"id":"chatcmpl-1","choices":[{"message":{"content":"secret-response"}}],"usage":{"prompt_tokens":9,"completion_tokens":4,"total_tokens":13}}`
	body := usage.Wrap(nopCloser{strings.NewReader(payload)}, "application/json; charset=utf-8")

	_ = readAll(t, body)

	u := body.Usage()
	assert.Equal(t, int64(9), u.InputTokens)
	assert.Equal(t, int64(4), u.OutputTokens)
	assert.Equal(t, int64(13), u.TotalTokens)
	assert.False(t, u.Incomplete)
}

func TestSSEReadsAnthropicUsage(t *testing.T) {
	stream := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1","content":[],"usage":{"input_tokens":12,"output_tokens":1}}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"secret-stream"}}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":8}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	body := usage.Wrap(nopCloser{strings.NewReader(stream)}, "text/event-stream")

	got := readAll(t, body)

	assert.Equal(t, stream, got)
	u := body.Usage()
	assert.Equal(t, int64(12), u.InputTokens)
	assert.Equal(t, int64(8), u.OutputTokens)
	assert.Equal(t, int64(20), u.TotalTokens)
	assert.Equal(t, int64(len(stream)), u.Bytes)
	assert.False(t, u.Incomplete)
}

func TestSSEReadsOpenAIUsageFromLastChunk(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"secret-stream"}}],"usage":null}`,
		"",
		`data: {"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":6,"total_tokens":11}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	body := usage.Wrap(nopCloser{strings.NewReader(stream)}, "text/event-stream; charset=utf-8")

	_ = readAll(t, body)

	u := body.Usage()
	assert.Equal(t, int64(5), u.InputTokens)
	assert.Equal(t, int64(6), u.OutputTokens)
	assert.Equal(t, int64(11), u.TotalTokens)
	assert.False(t, u.Incomplete)
}

func TestSSEWithoutUsageCountsBytesOnly(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","choices":[{"delta":{"content":"secret-stream"}}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	body := usage.Wrap(nopCloser{strings.NewReader(stream)}, "text/event-stream")

	_ = readAll(t, body)

	u := body.Usage()
	assert.Zero(t, u.InputTokens)
	assert.Zero(t, u.OutputTokens)
	assert.Zero(t, u.TotalTokens)
	assert.Equal(t, int64(len(stream)), u.Bytes)
	assert.False(t, u.Incomplete)
}

func TestCleanEndIsComplete(t *testing.T) {
	payload := `{"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`
	body := usage.WrapContext(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json")

	_ = readAll(t, body)

	assert.False(t, body.Usage().Incomplete)
}

func TestClientAbortMarksIncomplete(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	payload := `{"content":"secret-response","usage":{"input_tokens":3,"output_tokens":1}}`
	body := usage.WrapContext(ctx, nopCloser{strings.NewReader(payload[:20])}, "application/json")

	buf := make([]byte, 8)
	_, err := body.Read(buf)
	require.NoError(t, err)
	cancel()
	require.NoError(t, body.Close())

	u := body.Usage()
	assert.True(t, u.Incomplete)
	assert.Equal(t, int64(8), u.Bytes)
}

func TestUpstreamAbortMarksIncomplete(t *testing.T) {
	stream := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":0}}}\n\n"
	body := usage.Wrap(errAfter{r: strings.NewReader(stream), err: errors.New("upstream broke")}, "text/event-stream")

	_, err := io.Copy(io.Discard, body)
	require.Error(t, err)
	require.NoError(t, body.Close())

	u := body.Usage()
	assert.True(t, u.Incomplete)
	assert.Equal(t, int64(4), u.InputTokens)
	assert.Equal(t, int64(len(stream)), u.Bytes)
}

func TestVeryLargeResponseKeepsBufferBounded(t *testing.T) {
	secret := "secret-large-response"
	payload := `{"id":"1","content":"` + secret + strings.Repeat("x", usage.MaxParseBytes+4096) + `","usage":{"input_tokens":21,"output_tokens":2,"total_tokens":23}}`
	body := usage.Wrap(nopCloser{strings.NewReader(payload)}, "application/json")

	got, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.LessOrEqual(t, body.Buffered(), usage.MaxParseBytes)
	require.NoError(t, body.Close())

	assert.Equal(t, payload, string(got))
	u := body.Usage()
	assert.Equal(t, int64(21), u.InputTokens)
	assert.Equal(t, int64(2), u.OutputTokens)
	assert.Equal(t, int64(23), u.TotalTokens)
	assert.Equal(t, int64(len(payload)), u.Bytes)
	assert.False(t, u.Incomplete)
	assert.Zero(t, body.Buffered())
}

func TestVeryLargeSSELineKeepsBufferBounded(t *testing.T) {
	secret := "secret-sse-line"
	long := `data: {"type":"content_block_delta","delta":{"text":"` + secret + strings.Repeat("y", usage.MaxParseBytes+2048) + `"}}`
	stream := strings.Join([]string{
		`data: {"type":"message_start","message":{"usage":{"input_tokens":6,"output_tokens":0}}}`,
		"",
		long,
		"",
		`data: {"type":"message_delta","usage":{"output_tokens":3}}`,
		"",
	}, "\n")
	body := usage.Wrap(nopCloser{strings.NewReader(stream)}, "text/event-stream")

	got, err := io.ReadAll(body)
	require.NoError(t, err)
	assert.LessOrEqual(t, body.Buffered(), usage.MaxParseBytes)
	require.NoError(t, body.Close())

	assert.Equal(t, stream, string(got))
	u := body.Usage()
	assert.Equal(t, int64(6), u.InputTokens)
	assert.Equal(t, int64(3), u.OutputTokens)
	assert.Equal(t, int64(len(stream)), u.Bytes)
	assert.False(t, u.Incomplete)
	assert.Zero(t, body.Buffered())
}

func TestSSEUsageAcrossSplitReads(t *testing.T) {
	stream := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":2,\"output_tokens\":0}}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n"
	body := usage.Wrap(nopCloser{&oneByteReader{r: strings.NewReader(stream)}}, "text/event-stream")

	got := readAll(t, body)

	assert.Equal(t, stream, got)
	u := body.Usage()
	assert.Equal(t, int64(2), u.InputTokens)
	assert.Equal(t, int64(5), u.OutputTokens)
	assert.Equal(t, int64(7), u.TotalTokens)
	assert.False(t, u.Incomplete)
}

type oneByteReader struct{ r io.Reader }

func (o *oneByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return o.r.Read(p[:1])
}

func TestMissingFirstPieceIsIncomplete(t *testing.T) {
	u := usage.NoBody()
	assert.True(t, u.Incomplete)
	assert.Zero(t, u.Bytes)
	assert.Zero(t, u.TotalTokens)
}

func TestUsageDoesNotKeepResponseContent(t *testing.T) {
	payload := `{"content":"secret-response","usage":{"input_tokens":1,"output_tokens":1}}`
	body := usage.Wrap(nopCloser{strings.NewReader(payload)}, "application/json")
	_ = readAll(t, body)

	u := body.Usage()
	assert.Equal(t, usage.Usage{
		InputTokens:  1,
		OutputTokens: 1,
		TotalTokens:  2,
		Bytes:        int64(len(payload)),
	}, u)
	assert.Zero(t, body.Buffered())
}
