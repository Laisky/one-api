package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/relaymode"
)

// responseWebSocketPath is the only path at which a Responses WebSocket opens.
const responseWebSocketPath = "/v1/responses"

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
// endpoint and transport of the channel, and its rate limit. It never writes an HTTP
// response, because the connection has already been upgraded.
//
// Parameters:
//   - c: the request that Distribute has deferred.
//   - requestModel: the model of the first event, not empty and without padding.
//
// Returns:
//   - error: as SelectUntriedSessionChannel, whose errkind gives the HTTP status of the
//     same refusal.
func SelectResponseWebSocketChannel(c *gin.Context, requestModel string) error {
	if err := SelectUntriedSessionChannel(c, requestModel, relaymode.ResponseAPI, nil); err != nil {
		return err
	}
	c.Set(ctxkey.ResponseWSDeferredChannelSelection, false)
	return nil
}
