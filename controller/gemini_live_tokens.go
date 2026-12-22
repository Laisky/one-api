package controller

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// RefuseGeminiLiveTokens answers the creation of an ephemeral token of the Gemini
// Developer API. The token would connect a browser directly to Google, which tells the
// server that issued it neither about the connections nor about their usage, so the
// session could be neither metered nor stopped. Parameters: c is the request. Returns:
// nothing after a static 400. Source, read 2026-12-22:
// https://ai.google.dev/gemini-api/docs/live-api/ephemeral-tokens
func RefuseGeminiLiveTokens(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusBadRequest, realtimeErrorBody("invalid_request_error", "unsupported_realtime_transport",
		"Gemini Live is available through the metered WebSocket only: connect to GET /v1/realtime?model=... with your one-api key, in a browser "+
			"through the subprotocol openai-insecure-api-key.<key>. Ephemeral tokens (auth_tokens) are not supported, because their sessions bypass the gateway and cannot be metered"))
}
