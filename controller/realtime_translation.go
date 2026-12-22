package controller

import (
	"net/http"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/middleware"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// realtimeRefundWait bounds the wait for a refused attempt's refund before another
// channel is tried with the same balance.
const realtimeRefundWait = 5 * time.Second

// RelayRealtimeTranslation serves GET /v1/realtime/translations, a WebSocket that turns
// source audio into translated audio and is billed by audio duration. It is
// RelayRealtime with two differences: the provider is dialed before the caller is
// upgraded, so a refused handshake is an HTTP error, and such a refusal moves on to the
// next channel under the retry policy of the HTTP relay. Parameters: c is the routed
// request. Returns: nothing after the session is settled.
func RelayRealtimeTranslation(c *gin.Context) {
	lg := gmw.GetLogger(c)
	if !websocket.IsWebSocketUpgrade(c.Request) {
		c.JSON(http.StatusBadRequest, realtimeErrorBody("invalid_request_error", "websocket_required",
			"Realtime translation is a WebSocket API; connect with a WebSocket upgrade of GET /v1/realtime/translations"))
		return
	}
	// An adaptor may rewrite the routed model; every reselection uses the caller's.
	requestModel := c.GetString(ctxkey.RequestModel)
	tried := make(map[int]bool)
	retries := max(config.RetryTimes, 0)
	for attempt := 1; ; attempt++ {
		refusal := relayRealtimeAttempt(c, attempt)
		if refusal == nil || c.Writer.Written() {
			return
		}
		tried[c.GetInt(ctxkey.ChannelId)] = true
		if attempt == 1 && refusal.failure != nil {
			retries = realtimeRetries(refusal.failure, retries)
		}
		if attempt > retries || !realtimeRetryable(c, refusal.failure) {
			c.JSON(refusal.status, refusal.body)
			return
		}
		refusal.awaitRefund()
		if err := middleware.SelectUntriedSessionChannel(c, requestModel, relaymode.RealtimeTranslation, tried); err != nil {
			// The provider's refusal explains more than the exhausted channel list.
			lg.Warn("no other channel can serve the translation session", zap.String("error", err.Error()),
				zap.Int("relay_attempt", attempt))
			c.JSON(refusal.status, refusal.body)
			return
		}
		lg.Info("retrying the translation session on another channel", zap.Int("relay_next_attempt", attempt+1))
	}
}

// realtimeRetries returns how many further channels may be tried, as the HTTP relay
// decides it. Parameters: failure is the first refusal and configured the retry setting.
// Returns: one more after a refusal that contacted no provider, twice as many after a
// rate limit.
func realtimeRetries(failure *rmodel.ErrorWithStatusCode, configured int) int {
	switch {
	case isLocalDispatchRefusal(failure.RawError):
		return configured + 1
	case failure.StatusCode == http.StatusTooManyRequests:
		return configured * 2
	default:
		return configured
	}
}

// realtimeRetryable reports whether another channel may serve the session. Parameters:
// c is the request and failure the refused attempt, nil when the caller's account was
// refused. Returns: the verdict of the HTTP relay's retry policy.
func realtimeRetryable(c *gin.Context, failure *rmodel.ErrorWithStatusCode) bool {
	return failure != nil && c.Request.Context().Err() == nil && shouldRetry(c, failure) == nil
}

// RefuseRealtimeTranslationWebRTC answers the WebRTC endpoints of Realtime translation:
// client secrets and SDP calls. They would connect a browser directly to the provider,
// which reports no usage for translation and documents no server-side connection to such
// a call, so the session could be neither metered nor stopped. Parameters: c is the
// request. Returns: nothing after a static 400.
func RefuseRealtimeTranslationWebRTC(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusBadRequest, realtimeErrorBody("invalid_request_error", "unsupported_realtime_transport",
		"Realtime translation is available over WebSocket only: connect to GET /v1/realtime/translations?model=... with your one-api key. "+
			"WebRTC calls and client secrets are not supported, because their audio bypasses the gateway and cannot be metered"))
}

// realtimeErrorBody builds an OpenAI-shaped error body. Parameters: kind is the error
// type, code its stable code and message the client-facing reason. Returns: the body.
func realtimeErrorBody(kind, code, message string) gin.H {
	return gin.H{"error": gin.H{"message": message, "type": kind, "code": code}}
}
