package controller

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

const openingChunk = `data: {"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"}}]}` + "\n\n"

// openStream runs awaitStreamOpening on a provider answer. Parameters: ctx is the client's
// request context, contentType and body describe the answer. Returns: the request context,
// the client's recorder, the answer and the result.
func openStream(ctx context.Context, contentType string, body io.Reader) (*gin.Context, *httptest.ResponseRecorder, *http.Response, *relaymodel.ErrorWithStatusCode) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(body)}
	return c, recorder, resp, awaitStreamOpening(c, &metalib.Meta{IsStream: true, ChannelType: channeltype.OpenAICompatible}, resp)
}

// TestStreamOpeningKeepsAnswerUnchanged checks that every answer with an event, and every
// format that is not server-sent events, reaches the adaptor byte for byte.
func TestStreamOpeningKeepsAnswerUnchanged(t *testing.T) {
	const sse = "text/event-stream; charset=utf-8"
	for name, tc := range map[string]struct{ contentType, body string }{
		"keepalives_first":      {sse, ": ping\n\nevent: x\n" + openingChunk + "data: [DONE]\n\n"},
		"broken_line_first":     {sse, "data: {\"id\n\n" + openingChunk},
		"no_final_newline":      {sse, strings.TrimSpace(openingChunk)},
		"plain_text_events":     {sse, "data:hello\n\n"},
		"oversized_first_event": {sse, "data: {\"image\":\"" + strings.Repeat("A", maxStreamOpening+10) + "\"}\n\n"},
		"error_then_answer":     {sse, "data: {\"error\":{\"message\":\"warming up\"}}\n\n" + openingChunk},
		"json_lines":            {"application/x-ndjson", `{"done":false}` + "\n"},
		"unknown_empty":         {"application/octet-stream", ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, resp, failure := openStream(t.Context(), tc.contentType, iotest.HalfReader(strings.NewReader(tc.body)))
			require.Nil(t, failure)
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.body, string(got))
		})
	}
}

// TestStreamOpeningDoesNotDelayFirstEvent checks that the first event is available while
// the provider is still writing.
func TestStreamOpeningDoesNotDelayFirstEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		go func() { _, _ = io.WriteString(writer, openingChunk) }()
		started := time.Now()
		_, _, resp, failure := openStream(t.Context(), "text/event-stream", reader)
		require.Nil(t, failure)
		first := make([]byte, len(openingChunk))
		_, err := io.ReadFull(resp.Body, first)
		require.NoError(t, err)
		require.Equal(t, openingChunk, string(first))
		require.Zero(t, time.Since(started))
		require.NoError(t, writer.Close())
	})
}

// TestStreamOpeningOfSilentProvider checks a provider that stays silent, so that the
// client's stream starts, and then ends without an event: the client sees keep-alives and
// no end marker, and the relay learns that there was no answer.
func TestStreamOpeningOfSilentProvider(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		go func() {
			time.Sleep(3 * streamOpeningWait)
			_, _ = io.WriteString(writer, ": ping\n\ndata: [DONE]\n\n")
			_ = writer.Close()
		}()
		started := time.Now()
		c, recorder, resp, failure := openStream(t.Context(), "text/event-stream", reader)
		require.Nil(t, failure)
		require.Equal(t, streamOpeningWait, time.Since(started))
		failure, _, _ = openai.StreamHandler(c, resp, relaymode.ChatCompletions)
		require.NotNil(t, failure)
		require.Equal(t, "read_stream_failed", failure.Code)
		require.ErrorIs(t, failure.RawError, errStreamWithoutAnswer)
		require.Contains(t, recorder.Body.String(), ":\n")
		require.NotContains(t, recorder.Body.String(), "[DONE]")
	})
}

// TestStreamOpeningOfCancelledRequest checks that a client which leaves while the provider
// is silent is no provider failure.
func TestStreamOpeningOfCancelledRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, func() {
			cancel()
			_ = writer.CloseWithError(context.Canceled)
		})
		_, _, resp, failure := openStream(ctx, "text/event-stream", reader)
		require.Nil(t, failure)
		_, err := resp.Body.Read(make([]byte, 1))
		require.ErrorIs(t, err, context.Canceled)
	})
}
