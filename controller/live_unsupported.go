package controller

import (
	"net/http"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// liveUnsupportedTransportCode is the machine-readable error code returned for
// every GPT-Live endpoint other than the metered WebSocket transport and WebRTC
// session creation.
const liveUnsupportedTransportCode = "unsupported_live_transport"

// liveUnsupportedTransportMessage tells the caller which GPT-Live endpoints are
// served (WebRTC session creation and the WebSocket transport) and why the rest
// are refused: SIP, sideband attach, forks, Instant Connect connections, call
// control and recording download would let a caller control or read provider
// sessions with the channel's upstream key, or create billable session time the
// gateway can neither meter nor stop.
const liveUnsupportedTransportMessage = "This GPT-Live endpoint is not supported by this gateway. " +
	"WebRTC session creation is served at POST /v1/live/sessions and the WebSocket transport at " +
	"GET /v1/live/sessions. SIP, sideband attach, forks, Instant Connect connections, call control " +
	"and recording download are not supported, because they would let a caller control or read " +
	"provider sessions with the gateway's provider key or bypass the gateway's metering."

// RelayLiveUnsupportedTransport answers every GPT-Live endpoint except WebRTC
// session creation and the WebSocket transport (SIP call control, sideband and
// fork attachment, session retrieval, Instant Connect connections and recording
// download) with an HTTP 400 invalid_request_error whose code is
// "unsupported_live_transport". It runs outside the relay middleware chain, so
// it never authenticates, reads the body or selects a channel.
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
