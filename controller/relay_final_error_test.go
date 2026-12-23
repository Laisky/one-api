package controller

import (
	"cmp"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	rcontroller "github.com/Laisky/one-api/relay/controller"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestRelayFinalErrorDoesNotCorruptCommittedOutput checks actual Gin writes and
// retry eligibility for JSON, SSE and flushed headers without any usage receipt.
func TestRelayFinalErrorDoesNotCorruptCommittedOutput(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
	}{
		{"json", "application/json", `{"choices":[],"usage":null}`},
		{"sse", "text/event-stream", "data: {\"delta\":\"text\"}\n\n"},
		{"flushed_headers", "text/event-stream", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			c.Set(ctxkey.Channel, 1) // Prove this is not only a Jina-specific gate.
			require.True(t, rcontroller.BillingAllowsRetry(c))
			c.Header("Content-Type", tc.contentType)
			if tc.body != "" {
				_, err := c.Writer.WriteString(tc.body)
				require.NoError(t, err)
			}
			c.Writer.Flush()
			before := recorder.Body.String()
			apiErr := &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: model.Error{Message: "late receipt error"}}
			require.False(t, writeRelayFinalError(c, apiErr))
			require.False(t, rcontroller.BillingAllowsRetry(c), "committed output cannot authorize another paid dispatch even without usage")
			require.Equal(t, before, recorder.Body.String())
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, tc.contentType, recorder.Header().Get("Content-Type"))
		})
	}
}

// TestRelayFinalErrorBeforeOutput preserves normal JSON errors and writes exactly
// one response; selecting a status without flushing is not a committed response.
func TestRelayFinalErrorBeforeOutput(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Writer.WriteHeader(http.StatusOK)
	require.True(t, rcontroller.BillingAllowsRetry(c))
	apiErr := &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: model.Error{Message: "invalid usage"}}
	require.True(t, writeRelayFinalError(c, apiErr))
	require.Equal(t, http.StatusBadGateway, recorder.Code)
	require.Contains(t, recorder.Body.String(), "invalid usage")
	before := recorder.Body.String()
	require.False(t, writeRelayFinalError(c, apiErr))
	require.False(t, writeRelayFinalError(c, nil))
	require.False(t, writeRelayFinalError(nil, apiErr))
	require.Equal(t, before, recorder.Body.String())
}

// TestClientErrorMessage verifies that only a failed connection is described without its
// details, that a timeout is named as one, and that the request ID always follows.
func TestClientErrorMessage(t *testing.T) {
	t.Parallel()
	const secret = "https://api.cloudflare.com/client/v4/accounts/account-1/ai/v1/chat/completions"
	for _, tc := range []struct {
		name string
		raw  error
		want string
	}{
		{"closed connection", &url.Error{Op: "Post", URL: secret, Err: io.EOF}, "the connection to the provider failed before it answered"},
		{"timeout", &url.Error{Op: "Post", URL: secret, Err: context.DeadlineExceeded}, "the provider did not answer in time"},
		{"reset while reading", &net.OpError{Op: "read", Net: "tcp", Source: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 4711}, Err: syscall.ECONNRESET}, "the connection to the provider failed before its answer was complete"},
		{"another failure", errors.New("tools must be an array"), "original text"},
		{"no cause", nil, "original text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			failure := model.Error{Message: "original text", RawError: tc.raw}
			if tc.raw != nil {
				failure.RawError = errors.Wrap(tc.raw, "upstream request failed for channel groq (id: 900)")
			}
			got := clientErrorMessage(&failure, "request-1")
			require.True(t, strings.HasPrefix(got, tc.want), got)
			require.Contains(t, got, "request-1")
			require.NotContains(t, got, "account-1")
		})
	}
}

// TestLateStreamErrorSpeaksClientProtocol checks which broken streams the controller ends
// itself, with which event, and that it stays silent for every other late error.
func TestLateStreamErrorSpeaksClientProtocol(t *testing.T) {
	cut := &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: model.Error{Message: "cut", Code: "read_stream_failed"}}
	native := &model.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: model.Error{Message: "cut", Code: "claude_response_failed", RawError: io.ErrUnexpectedEOF}}
	lost := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	for name, tc := range map[string]struct {
		mode             int
		contentType      string
		failure          *model.ErrorWithStatusCode
		notStarted, left bool
		wantContains     string
	}{
		"chat":                {mode: relaymode.ChatCompletions, failure: cut, wantContains: `data: {"error":{"message":"cut"`},
		"chat_provider_said":  {mode: relaymode.ChatCompletions, failure: &model.ErrorWithStatusCode{StatusCode: 502, Error: model.Error{Message: "overload", FromUpstream: true}}, wantContains: `"message":"overload"`},
		"native_claude":       {mode: relaymode.ClaudeMessages, failure: native, wantContains: "event: error\ndata: {\"error\":{\"message\":\"cut\",\"type\":\"api_error\"},\"type\":\"error\"}"},
		"chat_gemini":         {mode: relaymode.ChatCompletions, failure: &model.ErrorWithStatusCode{StatusCode: 502, Error: model.Error{Message: "cut", Code: "gemini_stream_failed"}}, wantContains: `data: {"error":{"message":"cut"`},
		"completions_aws":     {mode: relaymode.Completions, failure: &model.ErrorWithStatusCode{StatusCode: 502, Error: model.Error{Message: "cut", Code: "aws_stream_incomplete"}}, wantContains: `data: {"error":{"message":"cut"`},
		"chat_reset":          {mode: relaymode.ChatCompletions, failure: &model.ErrorWithStatusCode{StatusCode: 500, Error: model.Error{Message: "cut", RawError: errors.Wrap(lost, "read")}}, wantContains: `data: {"error":{"message":"cut"`},
		"native_claude_reset": {mode: relaymode.ClaudeMessages, failure: &model.ErrorWithStatusCode{StatusCode: 502, Error: model.Error{Message: "cut", Code: "claude_response_failed", RawError: errors.Wrap(lost, "read")}}, wantContains: "event: error\n"},
		"converted_claude":    {mode: relaymode.ClaudeMessages, failure: cut},
		"responses":           {mode: relaymode.ResponseAPI, failure: cut},
		"quota":               {mode: relaymode.ChatCompletions, failure: &model.ErrorWithStatusCode{StatusCode: 403, Error: model.Error{Code: "insufficient_user_quota"}}},
		"not_started":         {mode: relaymode.ChatCompletions, failure: cut, notStarted: true},
		"client_left":         {mode: relaymode.ChatCompletions, failure: cut, left: true},
		"json_answer":         {mode: relaymode.ChatCompletions, failure: cut, contentType: "application/json"},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/x", nil).WithContext(ctx)
			c.Header("Content-Type", cmp.Or(tc.contentType, "text/event-stream"))
			if !tc.notStarted {
				c.Writer.Flush()
			}
			if tc.left {
				cancel()
			}
			require.Equal(t, tc.wantContains != "", writeLateStreamError(c, tc.mode, tc.failure))
			if tc.wantContains == "" {
				require.Empty(t, recorder.Body.String())
				return
			}
			require.Contains(t, recorder.Body.String(), tc.wantContains)
			require.True(t, strings.HasSuffix(recorder.Body.String(), "\n\n"))
		})
	}
}
