package middleware

import (
	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/relay/relaymode"
)

// BindResumedRealtimeChannel binds the channel on which a provider keeps a Realtime
// conversation to the request that continues it. The caller of this function has proved
// that the conversation belongs to the request's account, key and model; the channel must
// still pass every check of ordinary routing.
//
// Parameters:
//   - c: the request context that passed TokenAuth.
//   - requestModel: the caller's model name of the conversation.
//   - channelId and channelUUID: identify the channel, as in BindOwnedLiveSessionChannel.
//
// Returns:
//   - error: errkind.Config when an administrator pinned the key to another channel,
//     errkind.InvalidRequest when the channel no longer serves the model or the Realtime
//     endpoint, and otherwise as BindOwnedLiveSessionChannel.
func BindResumedRealtimeChannel(c *gin.Context, requestModel string, channelId int, channelUUID string) error {
	if pinned := c.GetInt(ctxkey.SpecificChannelId); pinned != 0 && pinned != channelId {
		return errkind.ConfigErr(errors.New("the API key is pinned to another channel than the resumed session"))
	}
	if _, err := loadPinnedLiveChannel(c, channelId, requestModel, relaymode.Realtime); err != nil {
		return errors.Wrap(err, "validate the channel of the resumed session")
	}
	return errors.Wrap(BindOwnedLiveSessionChannel(c, requestModel, channelId, channelUUID), "bind the channel of the resumed session")
}
