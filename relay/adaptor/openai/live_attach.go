package openai

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/providerlink"
)

// LiveAttachURL returns the provider URL of a caller's own sideband. Closing the
// observer must not end the session unless the caller asked for that. Parameters:
// target is the channel, sessionID the provider session and gracefulClose the
// caller's query value. Returns: a validated URL, or an error for a malformed value.
func LiveAttachURL(target LiveTarget, sessionID, gracefulClose string) (string, error) {
	switch gracefulClose {
	case "":
		gracefulClose = "false"
	case "true", "false":
	default:
		return "", liveRefusal("invalid_request_error", "graceful_close must be true or false")
	}
	return target.SessionWebSocketURL(sessionID, "attach", url.Values{"graceful_close": {gracefulClose}})
}

// RunLiveAttach relays a caller's sideband of a session that the gateway meters
// itself. Provider frames pass unchanged; caller events pass the same policy as on
// the primary transport, so an attached server cannot start work the gateway has not
// admitted. Parameters: ctx ends the relay, lg logs, client and upstream are the open
// sockets, which it closes, policy judges caller events and timings bounds the silence
// of the provider connection. Returns: when either side has ended.
func RunLiveAttach(ctx context.Context, lg glog.Logger, client, upstream *websocket.Conn, policy *LiveSessionPolicy, timings providerlink.Timings) {
	client.SetReadLimit(liveMessageReadLimit)
	relay := &liveAttachRelay{lg: lg, client: client, upstream: upstream, policy: policy, link: providerlink.New(upstream, timings)}
	stop := context.AfterFunc(ctx, func() {
		relay.end(websocket.CloseGoingAway, "the gateway is restarting; attach again")
	})
	defer stop()
	done := make(chan struct{})
	var wg, watch sync.WaitGroup
	watch.Go(func() { relay.link.KeepAlive(done) })
	wg.Go(relay.copyClient)
	wg.Go(relay.copyUpstream)
	wg.Wait()
	close(done)
	watch.Wait()
}

// liveAttachRelay is the state of one caller sideband.
type liveAttachRelay struct {
	lg               glog.Logger
	client, upstream *websocket.Conn
	policy           *LiveSessionPolicy
	link             *providerlink.Link
	clientMu         sync.Mutex
	once             sync.Once
}

// end closes both sockets once. Parameters: code and reason are sent to both peers.
// Returns: none.
func (r *liveAttachRelay) end(code int, reason string) {
	r.once.Do(func() {
		if code == websocket.CloseNoStatusReceived || code == websocket.CloseAbnormalClosure || code == websocket.CloseTLSHandshake {
			// These codes describe a missing close frame and must not be sent.
			code = websocket.CloseNormalClosure
		}
		if len(reason) > 120 {
			reason = strings.ToValidUTF8(reason[:120], "")
		}
		message := websocket.FormatCloseMessage(code, reason)
		deadline := time.Now().Add(liveWriteTimeout)
		_ = r.client.WriteControl(websocket.CloseMessage, message, deadline)
		_ = r.upstream.WriteControl(websocket.CloseMessage, message, deadline)
		_ = r.client.Close()
		_ = r.upstream.Close()
	})
}

// endWith closes both sockets with the close status a peer sent. Parameters: err is
// that peer's read error. Returns: none.
func (r *liveAttachRelay) endWith(err error) {
	var closed *websocket.CloseError
	if errors.As(err, &closed) {
		r.end(closed.Code, closed.Text)
		return
	}
	r.end(websocket.CloseNormalClosure, "sideband ended")
}

// copyUpstream forwards provider frames. It takes no parameters and returns when a
// side has ended.
func (r *liveAttachRelay) copyUpstream() {
	for {
		kind, message, err := r.link.Read()
		if err != nil {
			r.lg.Debug("GPT-Live sideband ended by the provider", zap.String("error", err.Error()))
			r.endWith(err)
			return
		}
		if kind == websocket.TextMessage {
			r.policy.Acknowledge(message)
		}
		if err := r.writeClient(kind, message); err != nil {
			r.end(websocket.CloseNormalClosure, "sideband ended")
			return
		}
	}
}

// copyClient forwards admitted caller events. It takes no parameters and returns
// when a side has ended.
func (r *liveAttachRelay) copyClient() {
	for {
		kind, message, err := r.client.ReadMessage()
		if err != nil {
			r.endWith(err)
			return
		}
		refusal := &LiveControlError{Code: "invalid_event", Message: "GPT-Live client events must be JSON text frames"}
		if kind == websocket.TextMessage {
			event, err := r.policy.FilterClientEvent(message)
			if err == nil {
				_ = r.upstream.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
				if err := r.upstream.WriteMessage(websocket.TextMessage, event.Frame); err != nil {
					r.end(websocket.CloseTryAgainLater, "the provider connection was lost")
					return
				}
				continue
			}
			if !errors.As(err, &refusal) {
				r.lg.Warn("GPT-Live sideband event rejected", zap.String("error", err.Error()))
				refusal = &LiveControlError{Code: "invalid_event", Message: "the client event could not be processed"}
			}
		}
		event, err := json.Marshal(map[string]any{"type": "error", "error": map[string]any{
			"type": "invalid_request_error", "code": refusal.Code, "message": refusal.Message}})
		if err != nil {
			r.lg.Warn("encode GPT-Live error event failed", zap.String("error", err.Error()))
			continue
		}
		if r.writeClient(websocket.TextMessage, event) != nil {
			r.end(websocket.CloseNormalClosure, "sideband ended")
			return
		}
	}
}

// writeClient serializes one caller write. Parameters: kind and message are the
// frame. Returns: the write error.
func (r *liveAttachRelay) writeClient(kind int, message []byte) error {
	r.clientMu.Lock()
	defer r.clientMu.Unlock()
	_ = r.client.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	return errors.Wrap(r.client.WriteMessage(kind, message), "write GPT-Live sideband frame")
}
