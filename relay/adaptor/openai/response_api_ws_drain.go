package openai

import (
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// ResponseAPIWebSocketDrain bounds how long a socket keeps reading the provider for
// its open turns once the caller has left or the gateway stops. The provider
// finishes and charges for work it has started, so its receipt is worth waiting
// for: without one the whole allowance of the turn is charged.
type ResponseAPIWebSocketDrain struct {
	// Limit is the longest wait after the caller has left. Zero closes the
	// provider's socket at once.
	Limit time.Duration
	// Stop is closed when the gateway starts to shut down. From then on the socket
	// takes no new turn and closes as soon as the open ones have ended. Nil never
	// stops.
	Stop <-chan struct{}
	// Grace is the longest wait for open turns after Stop, with or without a
	// caller. Zero ends them at once.
	Grace time.Duration
}

// Reasons for the end of a session, as they appear in the logs.
const (
	responseWSDrainSettled  = "all_turns_ended"
	responseWSDrainUpstream = "provider_closed"
	responseWSDrainExpired  = "limit_expired"
	responseWSDrainStopped  = "gateway_stopping"
	responseWSDrainDisabled = "disabled"
)

const (
	// responseWSStoppingCode is the close reason of a socket that ends because the
	// gateway stops, and the error code of a response.create it no longer takes.
	responseWSStoppingCode = "gateway_restarting"
	// responseWSCloseWait is how long the caller has to answer a close frame.
	responseWSCloseWait = time.Second
)

// stopping reports whether the gateway has started to shut down.
func (d ResponseAPIWebSocketDrain) stopping() bool {
	select {
	case <-d.Stop:
		return true
	default:
		return false
	}
}

// supervise blocks until a session has to end. The provider's side ends it at once.
// The caller's side only ends delivery, and a stopping gateway only the admission of
// new turns: in both cases the session goes on until its open turns have ended or
// the time for them is over. Parameters: caller is released once clientDone reports
// that its side has ended, receipts knows the open turns, and upstreamDone reports
// the end of the provider's side. Returns: the reason for the end.
func (d ResponseAPIWebSocketDrain) supervise(caller *responseWSCaller, receipts *responseAPIWSUsageCollector, clientDone, upstreamDone <-chan struct{}) string {
	var settled <-chan struct{}
	var limit, grace <-chan time.Time
	stop := d.Stop
	// wait starts a timer for the open turns. It reports false when there is nothing
	// to wait for.
	wait := func(duration time.Duration) (<-chan time.Time, bool) {
		if settled == nil {
			settled = receipts.settled()
		}
		select {
		case <-settled:
			return nil, false
		default:
			return time.After(duration), true
		}
	}
	for {
		var open bool
		select {
		case <-settled:
			return responseWSDrainSettled
		case <-upstreamDone:
			return responseWSDrainUpstream
		case <-clientDone:
			caller.leave()
			clientDone = nil
			if limit, open = wait(d.Limit); !open {
				return responseWSDrainSettled
			}
			if d.Limit <= 0 {
				return responseWSDrainDisabled
			}
		case <-stop:
			stop = nil
			receipts.refuseTurns()
			if grace, open = wait(d.Grace); !open {
				return responseWSDrainSettled
			}
		case <-limit:
			return responseWSDrainExpired
		case <-grace:
			return responseWSDrainStopped
		}
	}
}

// buildGatewayStoppingErrorEvent renders the answer to a response.create that
// arrives while the gateway stops. Clients such as Codex repeat a turn after a
// status of 503. Returns: the error event.
func buildGatewayStoppingErrorEvent() []byte {
	return []byte(`{"type":"error","status":503,"error":{"type":"server_error","code":"` + responseWSStoppingCode +
		`","message":"This gateway is restarting and takes no new responses on this connection. Open a new connection and send the request again."}}`)
}

// responseWSCaller is the caller's side of a proxied socket. The provider's reader
// writes to it until the caller has left and carries on without it afterwards.
type responseWSCaller struct {
	conn      *websocket.Conn
	ownership *responseWSSessionOwnership
	left      atomic.Bool
	// writeErr is the failure that ended delivery. Only the provider's reader
	// writes it, so it may be read once that goroutine has ended.
	writeErr error
}

// deliver forwards one provider frame unless the caller has left. A failed write
// means that it has: the socket is closed, which also ends the reader of the
// caller's frames. Parameters: messageType and frame are as received.
func (c *responseWSCaller) deliver(messageType int, frame []byte) {
	if c.left.Load() {
		return
	}
	if err := c.ownership.writeClientMessage(c.conn, messageType, frame); err != nil && !c.left.Load() {
		c.writeErr = err
		c.leave()
	}
}

// leave closes the caller's socket and discards every later frame. It may be called
// from either direction, and more than once. The error of closing a socket that has
// already failed carries no information.
func (c *responseWSCaller) leave() {
	c.left.Store(true)
	_ = c.conn.Close()
}

// goAway tells a caller who is still there that the gateway stops, so that it
// connects to another one, and closes its socket. It waits briefly for the answer:
// closing a socket with unread input would discard output the caller has not read
// yet. Parameters: clientDone is closed when the reader of the caller's frames has
// ended, and nil when none was started.
func (c *responseWSCaller) goAway(clientDone <-chan struct{}) {
	if c.left.Swap(true) {
		return
	}
	defer c.leave()
	deadline := time.Now().Add(responseWSCloseWait)
	if err := c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, responseWSStoppingCode), deadline); err != nil {
		return // The caller has gone or does not read, so nothing reaches it.
	}
	if clientDone != nil {
		select {
		case <-clientDone:
		case <-time.After(responseWSCloseWait):
		}
		return
	}
	for c.conn.SetReadDeadline(deadline) == nil {
		if _, _, err := c.conn.NextReader(); err != nil {
			return
		}
	}
}
