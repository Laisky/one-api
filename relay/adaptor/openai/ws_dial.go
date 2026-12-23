package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/providerlink"
)

// closeFrameTimeout bounds the write of a close frame to a peer that may have left.
const closeFrameTimeout = time.Second

// ProviderWebSocketDialer opens provider WebSockets through the proxy that the environment names.
var ProviderWebSocketDialer = websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}

// gatewayError describes a failure of the gateway itself. Parameters: status, code and
// message are what the caller is told and cause is the origin. Returns: the error.
func gatewayError(status int, code, message string, cause error) *rmodel.ErrorWithStatusCode {
	return &rmodel.ErrorWithStatusCode{StatusCode: status,
		Error: rmodel.Error{Message: message, Type: rmodel.ErrorTypeOneAPI, Code: code, RawError: cause}}
}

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
	conn, handshake, err := ProviderWebSocketDialer.DialContext(ctx, dialURL, header)
	if err == nil {
		return conn, nil
	}
	status, fromUpstream := WebSocketHandshakeFailureStatus(lg, handshake)
	failure := gatewayError(status, "upstream_connect_failed", "upstream "+label+" connect failed: "+err.Error(),
		errors.Wrapf(err, "dial upstream %s websocket", label))
	failure.FromUpstream = fromUpstream
	return nil, failure
}

// upgradeCaller upgrades a WebSocket handshake from any origin. The answer names one of the
// subprotocols that the caller offers, as a browser requires, but never the one that carries
// an API key. Parameters: c is the request. Returns: the caller's socket, or the error of the
// upgrader, which has then answered the request.
func upgradeCaller(c *gin.Context) (*websocket.Conn, error) {
	upgrader := websocket.Upgrader{
		CheckOrigin:      func(*http.Request) bool { return true },
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     NegotiateRealtimeSubprotocols(c.Request),
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	return conn, errors.WithStack(err)
}

// writeFrame writes one data frame and never waits longer than liveWriteTimeout for a peer
// that has stopped reading. Parameters: conn is the peer, kind and frame its message.
// Returns: the write error, after which the socket accepts no further frame.
func writeFrame(conn *websocket.Conn, kind int, frame []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	return errors.WithStack(conn.WriteMessage(kind, frame))
}

// writeClose sends a close frame, which is safe next to another writer. Parameters: conn is
// the peer, code and reason fill the frame and wait bounds the write. Returns: the write
// error.
func writeClose(conn *websocket.Conn, code int, reason string, wait time.Duration) error {
	return errors.WithStack(conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(wait)))
}

// boundedCloseReason shortens a text to what a close frame can carry, which is 123 bytes.
// Parameters: reason is the text.
func boundedCloseReason(reason string) string {
	if len(reason) > 120 {
		return strings.ToValidUTF8(reason[:120], "")
	}
	return reason
}

// voiceErrorEvent renders a refusal as an error event. Parameters: code and message describe
// it. Returns: the event; texts always encode, so there is no error.
func voiceErrorEvent(code, message string) []byte {
	event, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{
		"type": "invalid_request_error", "code": code, "message": message}})
	return event
}

// followProvider reads a provider connection in the background and keeps it alive.
// Parameters: link is the connection and done ends the work. Returns: its text frames, and
// the error that ended the connection.
func followProvider(link *providerlink.Link, done <-chan struct{}) (<-chan []byte, <-chan error) {
	frames, ended := make(chan []byte), make(chan error, 1)
	go link.KeepAlive(done)
	go func() {
		for {
			kind, message, err := link.Read()
			if err != nil {
				ended <- err
				return
			}
			if kind != websocket.TextMessage {
				continue
			}
			select {
			case frames <- message:
			case <-done:
				return
			}
		}
	}()
	return frames, ended
}
