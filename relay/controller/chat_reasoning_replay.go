package controller

import (
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/common/reasoningreplay"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// scopeReplayedReasoning gives the assistant reasoning of a converted Chat request
// the message member that the selected provider documents. Native provider requests
// have their own form and are returned unchanged. Parameters: c carries the request
// logger, meta the selected channel and converted the provider request. Returns:
// converted itself or a copy with rewritten messages.
func scopeReplayedReasoning(c *gin.Context, meta *metalib.Meta, converted any) any {
	switch request := converted.(type) {
	case *relaymodel.GeneralOpenAIRequest:
		if request == nil || meta == nil {
			return converted
		}
		field := reasoningreplay.FieldFor(meta.ChannelType, meta.BaseURL)
		messages, changed := reasoningreplay.ScopeMessages(request.Messages, field)
		if !changed {
			return converted
		}
		copied := *request
		copied.Messages = messages
		logReplayedReasoningScope(c, meta, field)
		return &copied
	case relaymodel.GeneralOpenAIRequest:
		return *scopeReplayedReasoning(c, meta, &request).(*relaymodel.GeneralOpenAIRequest)
	default:
		return converted
	}
}

// scopePassthroughReasoning applies scopeReplayedReasoning to a Chat body that is
// forwarded as the caller sent it; every other member is kept. Parameters: c carries
// the request logger, meta the selected channel and body the caller's JSON. Returns:
// the body to forward, or nil when it cannot be rewritten and the typed request has
// to be sent instead.
func scopePassthroughReasoning(c *gin.Context, meta *metalib.Meta, body []byte) []byte {
	field := reasoningreplay.FieldFor(meta.ChannelType, meta.BaseURL)
	scoped, changed, err := reasoningreplay.ScopeBody(body, field)
	if err != nil {
		lg := gmw.GetLogger(c)
		lg.Debug("raw chat passthrough skipped: replayed reasoning could not be scoped", zap.Error(err))
		return nil
	}
	if changed {
		logReplayedReasoningScope(c, meta, field)
	}
	return scoped
}

// logReplayedReasoningScope records that replayed reasoning moved to another member.
// Parameters: c carries the request logger, meta the channel and field the member.
func logReplayedReasoningScope(c *gin.Context, meta *metalib.Meta, field reasoningreplay.Field) {
	lg := gmw.GetLogger(c)
	lg.Debug("scoped replayed assistant reasoning for chat destination",
		zap.Int("channel_type", meta.ChannelType),
		zap.String("field", string(field)),
	)
}
