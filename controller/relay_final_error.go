package controller

import (
	"net/url"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// clientErrorMessage returns the text of failure for the client. A failed connection to the
// provider is described without its details, because they contain the provider's URL, which
// can name the operator's account or project, and the channel; the server log keeps them.
// Parameters: failure is the final error and requestID identifies the request. Returns: the
// message with the request ID.
func clientErrorMessage(failure *model.Error, requestID string) string {
	message := failure.Message
	var transport *url.Error
	if errors.As(failure.RawError, &transport) {
		message = "the connection to the provider failed before it answered"
		if transport.Timeout() {
			message = "the provider did not answer in time"
		}
	}
	return helper.MessageWithRequestId(message, requestID)
}

// writeRelayFinalError serializes an API error only before downstream output has
// committed. It returns whether it wrote a response. Late errors still reach the
// caller's billing and monitoring paths, but cannot append JSON to JSON or SSE. A
// caller whose Responses WebSocket is connected but not served gets an error event.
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
