package openai

import (
	"context"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/gorilla/websocket"

	rmodel "github.com/Laisky/one-api/relay/model"
)

// dialProviderWebSocket opens a provider WebSocket with the channel credential.
//
// Parameters:
//   - ctx: bounds the dial.
//   - lg: the request-scoped logger.
//   - label: names the API in the error, such as "realtime".
//   - dialURL: a URL that passed ValidateProviderWebSocketURL.
//   - header: the credential and the other handshake headers.
//
// Returns:
//   - *websocket.Conn: the provider connection.
//   - *rmodel.ErrorWithStatusCode: the classified failure. A provider that refused the
//     handshake with 400..599 is attributed to the channel with its own status; a dial
//     or transport failure is the gateway's own 502. The message never includes the
//     provider's handshake body.
func dialProviderWebSocket(ctx context.Context, lg glog.Logger, label, dialURL string, header http.Header) (*websocket.Conn, *rmodel.ErrorWithStatusCode) {
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, handshake, err := dialer.DialContext(ctx, dialURL, header)
	if err == nil {
		return conn, nil
	}
	status, fromUpstream := WebSocketHandshakeFailureStatus(lg, handshake)
	return nil, &rmodel.ErrorWithStatusCode{StatusCode: status, Error: rmodel.Error{
		Message: "upstream " + label + " connect failed: " + err.Error(), Type: rmodel.ErrorTypeOneAPI,
		Code: "upstream_connect_failed", RawError: errors.Wrapf(err, "dial upstream %s websocket", label),
		FromUpstream: fromUpstream}}
}
