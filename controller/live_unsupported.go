package controller

import (
	"net/http"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// liveUnsupportedTransportCode is the machine-readable error code returned for
// every GPT-Live endpoint other than the metered WebSocket transport.
const liveUnsupportedTransportCode = "unsupported_live_transport"

// liveUnsupportedTransportMessage explains why only the WebSocket transport is
// served: with WebRTC or SIP the media flows directly between the caller and
// OpenAI, and the session-control, sideband, fork, connection and recording
// endpoints act on sessions with the channel's upstream key, so the gateway can
// neither meter nor stop the billable session time they create.
const liveUnsupportedTransportMessage = "This GPT-Live endpoint is not supported by this gateway. " +
	"Only the WebSocket transport (GET /v1/live/sessions) is supported, because WebRTC and SIP media " +
	"and the session control, sideband, fork, connection and recording endpoints bypass the gateway's " +
	"metering and could not be billed or stopped by it."

// RelayLiveUnsupportedTransport answers every GPT-Live endpoint except the
// WebSocket transport (WebRTC session creation, SIP call control, sideband and
// fork attachment, Instant Connect connections and recording download) with an
// HTTP 400 invalid_request_error whose code is "unsupported_live_transport". It
// runs outside the relay middleware chain, so it never authenticates, reads the
// body or selects a channel.
//
// Parameters:
//   - c: the request context; the JSON error response is written to it.
func RelayLiveUnsupportedTransport(c *gin.Context) {
	lg := gmw.GetLogger(c)
	lg.Warn("rejected unsupported GPT-Live endpoint",
		zap.String("method", c.Request.Method),
		zap.String("route", c.FullPath()),
		zap.Int("status_code", http.StatusBadRequest),
	)

	c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
		"error": gin.H{
			"message": liveUnsupportedTransportMessage,
			"type":    string(model.ErrorTypeInvalidRequest),
			"code":    liveUnsupportedTransportCode,
		},
	})
}
