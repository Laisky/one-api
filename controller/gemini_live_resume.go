package controller

import (
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/meta"
)

// followLiveSession serves a Gemini Live caller whose resumption handle belongs to
// another channel than the one that was selected. Google keeps a session in the project
// of the channel's credentials, so only that channel can continue it. The handle has
// already been authenticated for the caller's account, key and model. The caller must
// still be allowed to use the channel now, and it is followed once. Parameters: c is the
// request and refusal the result of its first attempt. Returns: the refusal of an
// ordinary attempt, which its caller answers over HTTP, or nil when the connection is
// upgraded already, so nothing may be written.
func followLiveSession(c *gin.Context, refusal *realtimeRefusal) *realtimeRefusal {
	handoff := gemini.TakeLiveHandoff(c)
	if handoff == nil || refusal == nil {
		return refusal
	}
	// The first attempt was refunded and its log entry set to zero; its balance must be
	// back before the same amount is reserved again.
	refusal.awaitRefund()
	first := meta.GetByContext(c)
	err := middleware.BindResumedRealtimeChannel(c, handoff.Model, handoff.ChannelID, handoff.ChannelUUID)
	lg := gmw.GetLogger(c) // After the binding, so that entries name the new channel.
	if err != nil {
		lg.Warn("the channel of a resumed Gemini Live session cannot be used", zap.Error(err),
			zap.Int("session_channel_id", handoff.ChannelID))
		// The first attempt left the outcome of the request open.
		PrometheusMonitor.RecordRelayRequest(c, first, first.StartTime, false, 0, 0, 0)
		handoff.Close(gemini.LiveCloseChannelUnavailable)
		return nil
	}
	handoff.Continue(c)
	if again := relayRealtimeAttempt(c, 2); again != nil {
		lg.Warn("a resumed Gemini Live session could not be opened", zap.Int("status", again.status))
		handoff.Close(gemini.LiveCloseChannelUnavailable)
	}
	return nil
}
