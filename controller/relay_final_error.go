package controller

import (
	"encoding/json"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/render"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// clientErrorMessage returns the text of failure for the client. A failed connection to the
// provider is described without its details, because they contain the provider's URL, which
// can name the operator's account or project, the channel, or the gateway's own network
// address; the server log keeps them.
// Parameters: failure is the final error and requestID identifies the request. Returns: the
// message with the request ID.
func clientErrorMessage(failure *model.Error, requestID string) string {
	message := failure.Message
	var transport *url.Error
	var lost *net.OpError
	if errors.As(failure.RawError, &transport) {
		message = "the connection to the provider failed before it answered"
		if transport.Timeout() {
			message = "the provider did not answer in time"
		}
	} else if errors.As(failure.RawError, &lost) {
		message = "the connection to the provider failed before its answer was complete"
	}
	return helper.MessageWithRequestId(message, requestID)
}

// writeRelayFinalError serializes an API error only before downstream output has
// committed. It returns whether it wrote a response. Late errors still reach the
// caller's billing and monitoring paths, but cannot append JSON to JSON or SSE; see
// writeLateStreamError for a stream that has begun. A caller whose Responses WebSocket is
// connected but not served gets an error event.
func writeRelayFinalError(c *gin.Context, apiErr *model.ErrorWithStatusCode) bool {
	if c != nil && apiErr != nil {
		if caller := openai.HeldResponseWSClient(c); caller != nil {
			caller.Refuse(apiErr.StatusCode, apiErr.Error)
			return true
		}
	}
	if c == nil || apiErr == nil || c.Writer == nil || c.Writer.Written() {
		return false
	}
	if anthropic.WriteNativeErrorResponse(c, apiErr) {
		return true
	}
	c.JSON(apiErr.StatusCode, gin.H{"error": apiErr.Error})
	return true
}

// brokenStreamCodes are the errors of handlers whose Chat stream broke off after it began
// and which have not told the client.
var brokenStreamCodes = []any{"read_stream_failed", "gemini_stream_failed", "aws_stream_incomplete"}

// writeLateStreamError ends an event stream that the client already receives, so that an
// answer the provider broke off never looks like a whole one. Chat streams get an error
// chunk and native Claude streams an error event; the Responses handlers and the converters
// for other clients end their own streams. Parameters: c is the request context, relayMode
// the endpoint that the client called and apiErr the failure. Returns: whether it wrote an
// event. It writes none for a client that left and for errors other than a broken or
// refused provider answer.
func writeLateStreamError(c *gin.Context, relayMode int, apiErr *model.ErrorWithStatusCode) bool {
	if !c.Writer.Written() || !strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream") || c.Request == nil || c.Request.Context().Err() != nil {
		return false
	}
	var lost *net.OpError
	cut := errors.Is(apiErr.RawError, io.ErrUnexpectedEOF) || errors.As(apiErr.RawError, &lost)
	event, body := "", gin.H{"error": apiErr.Error}
	switch relayMode {
	case relaymode.ChatCompletions, relaymode.Completions:
		if !cut && !apiErr.FromUpstream && !slices.Contains(brokenStreamCodes, apiErr.Code) {
			return false
		}
	case relaymode.ClaudeMessages:
		if !cut || apiErr.Code != "claude_response_failed" {
			return false
		}
		event, body = "error", gin.H{"type": "error", "error": gin.H{"type": "api_error", "message": apiErr.Message}}
	default:
		return false
	}
	payload, err := json.Marshal(body)
	if err != nil {
		gmw.GetLogger(c).Error("encode the error event of a broken stream", zap.Error(err))
		return false
	}
	render.SSEEvent(c, event, string(payload))
	return true
}
