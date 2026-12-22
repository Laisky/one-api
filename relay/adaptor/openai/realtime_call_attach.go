package openai

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	rmodel "github.com/Laisky/one-api/relay/model"
)

// IsRealtimeModel reports whether a model name belongs to the Realtime API. Parameters: name
// is a model of a channel.
func IsRealtimeModel(name string) bool {
	return slices.Contains(strings.Split(name, "-"), "realtime")
}

// RealtimeCallBinding is the model that a call was admitted with.
type RealtimeCallBinding struct {
	// Model is the upstream name and Origin the caller's name of it.
	Model, Origin string
	// Transcription marks a call that only transcribes.
	Transcription bool
}

// DialRealtimeCall connects to a running call for its owner. Parameters: ctx bounds the
// dial, lg logs, target is the provider account and callID names the call. Returns: the
// connection or the classified failure.
func DialRealtimeCall(ctx context.Context, lg glog.Logger, target *RealtimeCallTarget, callID string) (*websocket.Conn, *rmodel.ErrorWithStatusCode) {
	dialURL, err := target.SidebandURL(callID)
	if err != nil {
		return nil, &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
			Message: "the Realtime URL of the channel is invalid", Type: rmodel.ErrorTypeOneAPI, Code: "upstream_url_resolve_failed", RawError: err}}
	}
	return dialProviderWebSocket(ctx, lg, "realtime call", dialURL, target.header())
}

// RelayRealtimeCallSocket upgrades the owner's request and relays its connection to a call.
// Nothing is metered here, because the gateway's own connection sees the same events.
// Parameters: c is the WebSocket handshake, upstream the open provider connection, which is
// closed at the end, bound the model that the call may use and control the shutdown signal
// and the bounds of the provider's silence. Returns: when either side has ended.
func RelayRealtimeCallSocket(c *gin.Context, upstream *websocket.Conn, bound RealtimeCallBinding, control RealtimeSessionControl) {
	lg := gmw.GetLogger(c)
	defer func() { _ = upstream.Close() }()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }, HandshakeTimeout: 10 * time.Second,
		Subprotocols: NegotiateRealtimeSubprotocols(c.Request)}
	client, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		lg.Warn("realtime call websocket upgrade failed", zap.String("error", err.Error()))
		return
	}
	defer func() { _ = client.Close() }()
	relay := newRealtimeRelay(client, upstream, lg, control, nil)
	relay.observe = func([]byte) error { return nil }
	relay.forward = func(admit realtimeAdmission) error {
		return copyRealtimeClientToUpstream(client, upstream, relay.writer, true, bound.Model, bound.Origin, bound.Transcription, admit)
	}
	relay.run(control.Stopping)
}
