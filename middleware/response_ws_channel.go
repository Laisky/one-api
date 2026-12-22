package middleware

import (
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/state"
)

// responseWebSocketPath is the only path at which a Responses WebSocket opens.
const responseWebSocketPath = "/v1/responses"

// maxContinuedResponseIDLength bounds the ids that are looked up before a turn is
// admitted. Providers issue far shorter ones.
const maxContinuedResponseIDLength = 1024

// namesModelInFirstEvent reports whether a request is a Responses WebSocket handshake
// without a model. OpenAI's own endpoint takes no query parameters, so its SDKs name the
// model only in the first response.create event. Parameters: c is the request, relayMode
// its mode and requestModel the model it is known to ask for. Returns: true when the
// channel can only be chosen after that event.
func namesModelInFirstEvent(c *gin.Context, relayMode int, requestModel string) bool {
	return requestModel == "" && isResponseAPIWebSocketHandshake(c, relayMode) &&
		strings.TrimSpace(c.Query("model")) == "" && c.Request.URL.Path == responseWebSocketPath
}

// SelectResponseWebSocketChannel selects and binds the channel of a Responses WebSocket
// once its first event has named the model. The rules are those of a handshake with a
// model: the token's allow-list, the group's channels or the pinned channel, the
// endpoint and transport of the channel, and its rate limit. A channel that holds the
// response the event continues is preferred, see responseWebSocketAffinityChannel. It
// never writes an HTTP response, because the connection has already been upgraded.
//
// Parameters:
//   - c: the request that Distribute has deferred.
//   - requestModel: the model of the first event, not empty and without padding.
//   - previousResponseID: the response the first event continues, empty for none.
//
// Returns:
//   - error: as SelectUntriedSessionChannel, or that the channel which holds the
//     caller's response cannot be used now. The errkind gives the HTTP status of the
//     same refusal.
func SelectResponseWebSocketChannel(c *gin.Context, requestModel, previousResponseID string) error {
	var bound *model.Channel
	if err := selectSessionChannel(c, requestModel, relaymode.ResponseAPI, nil, func() (_ *model.Channel, err error) {
		bound, err = responseWebSocketAffinityChannel(c, requestModel, previousResponseID)
		return bound, err
	}); err != nil {
		return err
	}
	if bound != nil {
		c.Set(ctxkey.ResponseStateAffinityChannelId, bound.Id)
	}
	c.Set(ctxkey.ResponseWSDeferredChannelSelection, false)
	return nil
}

// responseWebSocketAffinityChannel is responseStateAffinityChannel for the first event of
// a Responses WebSocket. Three things differ from HTTP. A response that was created over
// WebSocket keeps the id of its provider, so an id of any shape is looked up. Another
// channel cannot replay the stored items, so a response whose channel cannot be used now
// is an error instead of a reason to try one. And a conversation prefers no channel,
// because the WebSocket refuses it on all of them.
//
// Parameters:
//   - c: the request.
//   - requestModel: the model of the event.
//   - previousResponseID: the response it continues, empty for none.
//
// Returns:
//   - *model.Channel: the channel that holds the caller's response. Nil for normal
//     selection: the relay checks the owner again and refuses the event there, so that a
//     response of somebody else looks like one that does not exist.
//   - error: an errkind.Config error when the caller owns the response and its channel
//     cannot be used now.
func responseWebSocketAffinityChannel(c *gin.Context, requestModel, previousResponseID string) (*model.Channel, error) {
	if previousResponseID == "" || len(previousResponseID) > maxContinuedResponseIDLength {
		return nil, nil
	}
	owner, ok := responseStateAffinityOwner(c)
	if !ok {
		return nil, nil
	}
	binding := lookupResponseBinding(c, owner, previousResponseID)
	channel := boundResponseStateChannel(c, owner, binding, relaymode.ResponseAPI, c.GetString(ctxkey.Group), requestModel, true)
	if channel == nil && binding != nil && binding.ChannelID != 0 && state.AllowedFor(owner.UserID, owner.TokenID, binding.ChannelID) {
		return nil, errkind.ConfigErr(errors.New(
			"The channel that holds the previous response cannot serve this model now. Try again later, or send the whole input without previous_response_id"))
	}
	return channel, nil
}
