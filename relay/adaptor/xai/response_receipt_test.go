package xai

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/meta"
)

// disconnectedWriter fails every body write, like a client that has left.
type disconnectedWriter struct {
	gin.ResponseWriter
}

// Write reports the disconnect. Parameters: p is dropped. Returns: the failure.
func (w disconnectedWriter) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }

// brokenBody returns its text and then a transport error.
type brokenBody struct {
	io.Reader
}

// Read reads the text and replaces its end by the error. Returns: the usual counts.
func (b brokenBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// Close does nothing. Returns: nil.
func (brokenBody) Close() error { return nil }

// runResponse sends one Responses answer through the adaptor. Parameters: body is
// the provider's body, stream its kind and left reports a client that disconnected.
// Returns: the recorder, the settled usage counts (zero without usage) and label, and
// the error code.
func runResponse(t *testing.T, body io.ReadCloser, stream, left bool) (*httptest.ResponseRecorder, [2]int, string, any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	if left {
		c.Writer = disconnectedWriter{c.Writer}
	}
	usage, failure := (&Adaptor{}).handleResponseAPIResponse(c, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Length": {"1"}}, Body: body},
		&meta.Meta{IsStream: stream, PromptTokens: 7, ActualModelName: "grok-4"})
	var code any
	if failure != nil {
		code = failure.Code
	}
	if usage == nil {
		return recorder, [2]int{}, "", code
	}
	return recorder, [2]int{usage.PromptTokens, usage.CompletionTokens}, usage.BillingEstimateReason, code
}

// TestResponseReceiptOutsideReasoning verifies the client bytes and the usage of a
// Responses answer whose reasoning tokens are only in total_tokens: the output count
// includes them, every other member is unchanged, and the length header matches. An
// answer whose counters agree is forwarded byte for byte.
func TestResponseReceiptOutsideReasoning(t *testing.T) {
	const outside = `{"id":"r","extra":{"b":2,"a":1},"status":"completed","output":[],"usage":{"input_tokens":32,"output_tokens":9,"output_tokens_details":{"reasoning_tokens":94},"total_tokens":135,"num_sources_used":3}}`
	const inside = `{"id":"r", "status":"completed","output":[],"usage":{"input_tokens":1270,"output_tokens":294,"output_tokens_details":{"reasoning_tokens":252},"total_tokens":1564}}`

	recorder, counts, label, code := runResponse(t, io.NopCloser(strings.NewReader(outside)), false, false)
	require.Nil(t, code)
	require.Empty(t, label)
	require.Equal(t, [2]int{32, 103}, counts)
	require.JSONEq(t, strings.Replace(outside, `"output_tokens":9`, `"output_tokens":103`, 1), recorder.Body.String())
	require.Equal(t, strconv.Itoa(recorder.Body.Len()), recorder.Header().Get("Content-Length"))

	recorder, counts, label, code = runResponse(t, io.NopCloser(strings.NewReader(inside)), false, false)
	require.Nil(t, code)
	require.Empty(t, label)
	require.Equal(t, [2]int{1270, 294}, counts)
	require.Equal(t, inside, recorder.Body.String())

	event := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + outside + "}\n\n"
	recorder, counts, label, code = runResponse(t, io.NopCloser(strings.NewReader(event)), true, false)
	require.Nil(t, code)
	require.Empty(t, label)
	require.Equal(t, [2]int{32, 103}, counts)
	require.True(t, strings.HasPrefix(recorder.Body.String(), "event: response.completed\ndata: {"))
	require.Contains(t, recorder.Body.String(), `"output_tokens":103`)
	require.True(t, strings.HasSuffix(recorder.Body.String(), "}\n\n"))
}

// TestResponseReceiptSurvivesFailures verifies that a client that left still pays for
// the finished answer, and that a broken stream is charged for what arrived.
func TestResponseReceiptSurvivesFailures(t *testing.T) {
	const answer = `{"id":"r","status":"completed","output":[],"usage":{"input_tokens":32,"output_tokens":9,"total_tokens":41}}`
	_, counts, label, code := runResponse(t, io.NopCloser(strings.NewReader(answer)), false, true)
	require.Equal(t, "write_response_body_failed", code)
	require.Empty(t, label)
	require.Equal(t, [2]int{32, 9}, counts)

	delta := `data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"m","delta":"The quick brown fox jumps over the lazy dog."}` + "\n\n"
	_, counts, label, code = runResponse(t, brokenBody{strings.NewReader(delta)}, true, false)
	require.Equal(t, "read_response_body_failed", code)
	require.NotEmpty(t, label)
	require.Equal(t, 7, counts[0], "the admitted prompt stands in")
	require.InDelta(t, 10, counts[1], 2)

	_, counts, _, code = runResponse(t, brokenBody{strings.NewReader("")}, true, false)
	require.Equal(t, "read_response_body_failed", code)
	require.Zero(t, counts, "nothing arrived, so another channel can still answer")

	const unmeasured = `{"id":"r","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"The quick brown fox jumps over the lazy dog."}]}]}`
	_, counts, label, code = runResponse(t, io.NopCloser(strings.NewReader(unmeasured)), false, false)
	require.Nil(t, code)
	require.NotEmpty(t, label)
	require.Equal(t, 7, counts[0])
	require.InDelta(t, 10, counts[1], 2)
}
