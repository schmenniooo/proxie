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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json; charset=utf-8")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(stream)}, "text/event-stream")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(stream)}, "text/event-stream; charset=utf-8")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(stream)}, "text/event-stream")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json")

	_ = readAll(t, body)

	assert.False(t, body.Usage().Incomplete)
}

func TestClientAbortMarksIncomplete(t *testing.T) {
	payload := `{"content":"secret-response","usage":{"input_tokens":3,"output_tokens":1}}`
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json")

	_, err := body.Read(make([]byte, 8))
	require.NoError(t, err)
	assert.True(t, body.Usage().Incomplete)
	require.NoError(t, body.Close())

	u := body.Usage()
	assert.True(t, u.Incomplete)
	assert.Equal(t, int64(8), u.Bytes)
}

func TestUpstreamAbortMarksIncomplete(t *testing.T) {
	stream := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":0}}}\n\n"
	body := usage.Wrap(t.Context(), errAfter{r: strings.NewReader(stream), err: errors.New("upstream broke")}, "text/event-stream")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(stream)}, "text/event-stream")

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
	body := usage.Wrap(t.Context(), nopCloser{&oneByteReader{r: strings.NewReader(stream)}}, "text/event-stream")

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
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json")
	_ = readAll(t, body)

	u := body.Usage()
	assert.Equal(t, usage.Usage{
		InputTokens:  1,
		OutputTokens: 1,
		TotalTokens:  2,
		Bytes:        int64(len(payload)),
		Reported:     true,
	}, u)
	assert.Zero(t, body.Buffered())
}

// observe reads body to its end and returns the recorded usage.
func observe(t *testing.T, contentType, payload string) usage.Usage {
	t.Helper()
	body := usage.Wrap(t.Context(), nopCloser{&oneByteReader{r: strings.NewReader(payload)}}, contentType)
	assert.Equal(t, payload, readAll(t, body))
	return body.Usage()
}

func TestAnthropicCacheTokensCountAsInput(t *testing.T) {
	counts := `{"input_tokens":10,"cache_creation_input_tokens":2000,"cache_read_input_tokens":5000,"output_tokens":7}`
	for name, u := range map[string]usage.Usage{
		"json": observe(t, "application/json", `{"content":[],"usage":`+counts+`}`),
		// message_delta repeats some counts. They replace the earlier ones.
		"sse": observe(t, "text/event-stream", `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_creation_input_tokens":2000,"cache_read_input_tokens":5000,"output_tokens":1}}}`+
			"\n\n"+`data: {"type":"message_delta","usage":{"cache_read_input_tokens":5000,"output_tokens":7}}`+"\n\n"),
	} {
		assert.Equal(t, int64(7010), u.InputTokens, name)
		assert.Equal(t, int64(7), u.OutputTokens, name)
		assert.Equal(t, int64(7017), u.TotalTokens, name)
	}
}

func TestOpenAICachedTokensAreNotCountedTwice(t *testing.T) {
	u := observe(t, "application/json", `{"usage":{"prompt_tokens":100,"completion_tokens":5,"total_tokens":105,"prompt_tokens_details":{"cached_tokens":80}}}`)

	assert.Equal(t, int64(100), u.InputTokens)
	assert.Equal(t, int64(105), u.TotalTokens)
}

func TestNestedUsageInContentIsIgnored(t *testing.T) {
	fake := `{"usage":{"input_tokens":999,"output_tokens":999}}`
	for _, payload := range []string{
		`{"content":[{"type":"tool_use","input":` + fake + `}]}`,
		`{"message":` + fake + `}`,
		`[` + fake + `]`,
		`{"content":"{\"usage\":{\"input_tokens\":999}}"}`,
	} {
		u := observe(t, "application/json", payload)
		assert.Zero(t, u.TotalTokens, payload)
		assert.False(t, u.Reported, payload)
	}

	u := observe(t, "application/json", `{"usage":{"input_tokens":1,"output_tokens":2},"tool":{"input":`+fake+`}}`)
	assert.Equal(t, int64(3), u.TotalTokens)

	u = observe(t, "text/event-stream", `data: {"response":{"output":[`+fake+`],"metadata":`+fake+`}}`+"\n\n")
	assert.False(t, u.Reported)
}

func TestSSEReadsOpenAIResponsesUsage(t *testing.T) {
	// The last event repeats the whole answer, so its line can be far longer
	// than the parser may hold.
	for _, text := range []string{"short", strings.Repeat("x", usage.MaxParseBytes*2)} {
		u := observe(t, "text/event-stream", "event: response.completed\r\n"+
			`data: {"type":"response.completed","response":{"output":[{"text":"`+text+`"}],"usage":{"input_tokens":5,"input_tokens_details":{"cached_tokens":4},"output_tokens":6,"total_tokens":11}}}`+"\r\n\r\n")

		assert.Equal(t, int64(5), u.InputTokens)
		assert.Equal(t, int64(6), u.OutputTokens)
		assert.Equal(t, int64(11), u.TotalTokens)
		assert.True(t, u.Reported)
	}
}

func TestSSEOnlyReadsDataLines(t *testing.T) {
	u := observe(t, "text/event-stream", `: {"usage":{"input_tokens":9}}`+"\n"+`event: data: {"usage":{"input_tokens":9}}`+"\n"+`data: {"usage":`+"\n"+`{"input_tokens":9}}`+"\n\n")

	assert.False(t, u.Reported)
}

func TestReportedSeparatesZeroFromMissing(t *testing.T) {
	assert.True(t, observe(t, "application/json", `{"usage":{"input_tokens":0,"output_tokens":0}}`).Reported)
	assert.False(t, observe(t, "application/json", `{"usage":{}}`).Reported)
	assert.False(t, observe(t, "application/json", `{"usage":null}`).Reported)
	assert.False(t, observe(t, "application/json", `{"id":"1"}`).Reported)
	assert.False(t, usage.NoBody().Reported)
}

func TestOversizedUsageObjectIsSkipped(t *testing.T) {
	payload := `{"usage":{"input_tokens":9,"extra":"` + strings.Repeat("x", usage.MaxParseBytes) + `"}}`
	body := usage.Wrap(t.Context(), nopCloser{strings.NewReader(payload)}, "application/json")

	assert.Equal(t, payload, readAll(t, body))
	assert.False(t, body.Usage().Reported)
	assert.Zero(t, body.Buffered())
}

func TestEOFAfterCallerLeftIsIncomplete(t *testing.T) {
	// Cancelling the upstream request can look like a clean end.
	ctx, cancel := context.WithCancel(t.Context())
	body := usage.Wrap(ctx, nopCloser{strings.NewReader(`{"id":"1"`)}, "application/json")
	cancel()

	_ = readAll(t, body)

	assert.True(t, body.Usage().Incomplete)
}

func TestCallerLeavingAfterTheEndStaysComplete(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	body := usage.Wrap(ctx, nopCloser{strings.NewReader(`{"id":"1"}`)}, "application/json")

	_ = readAll(t, body)
	cancel()

	assert.False(t, body.Usage().Incomplete)
}

func TestPromptTokensAlreadyIncludeCacheTokens(t *testing.T) {
	u := observe(t, "application/json", `{"usage":{"prompt_tokens":7010,"cache_creation_input_tokens":2000,"cache_read_input_tokens":5000,"completion_tokens":7}}`)

	assert.Equal(t, int64(7010), u.InputTokens)
	assert.Equal(t, int64(7017), u.TotalTokens)
}

func TestStreamWithoutFinalUsageIsIncomplete(t *testing.T) {
	start := `data: {"type":"message_start","message":{"usage":{"input_tokens":12,"output_tokens":1}}}` + "\n\n"

	u := observe(t, "text/event-stream", start+"event: error\n"+`data: {"type":"error","error":{"type":"overloaded_error"}}`+"\n\n")
	assert.True(t, u.Reported)
	assert.True(t, u.Incomplete)

	u = observe(t, "text/event-stream", start+`data: {"type":"message_delta","usage":{"output_tokens":8}}`+"\n\n")
	assert.False(t, u.Incomplete)
}
