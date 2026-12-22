package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/adaptor"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/providerlink"
)

// GPT-Live transport bounds. They are resource limits, not billing rules:
// billable time always comes from the provider's own usage snapshots.
const (
	// LiveStartTimeout bounds how long a client may take to send session.start.
	LiveStartTimeout = 15 * time.Second
	// liveStartReadLimit bounds session.start (instructions up to 16,384 tokens
	// plus up to 128 input messages).
	liveStartReadLimit = 1 << 20
	// liveMessageReadLimit bounds every later frame, including audio chunks.
	liveMessageReadLimit = 4 << 20
	// liveDrainTimeout bounds the wait for session.closed after session.close,
	// so final usage is captured without holding the socket indefinitely.
	liveDrainTimeout = 15 * time.Second
	liveWriteTimeout = 10 * time.Second
)

// liveCloseFrame asks the provider to end a session and report final usage.
var liveCloseFrame = []byte(`{"type":"session.close"}`)

// LiveStop is a gateway-initiated end of a session with its client-facing reason.
type LiveStop struct {
	Code    string
	Message string
}

// LiveControl is the controller-owned accounting of one GPT-Live session. A
// transport reports what it observes and obeys Stopping; funding, durable
// ownership and settlement never depend on which transport carries the session or
// on whether it is currently connected. Every method is safe for concurrent use.
type LiveControl interface {
	// Observe meters one provider text frame before it is forwarded and reports
	// whether the provider has confirmed the session's final usage.
	Observe(message []byte) bool
	// Attached and Detached mark the periods in which provider events reach the
	// gateway, so work that ran unobserved is estimated instead of lost. since is the
	// instant from which events may have been missed: earlier than the call when the
	// connection was silent before its loss was noticed.
	Attached()
	Detached(since time.Time)
	// Stop ends the session. The first call wins; a nil reason means the caller
	// ended it.
	Stop(reason *LiveStop)
	// Stopping is closed by the first Stop.
	Stopping() <-chan struct{}
	// StopReason returns the gateway's reason after Stopping closed, or nil.
	StopReason() *LiveStop
	// Expiry is the latest instant at which the provider session can still run.
	Expiry() time.Time
}

// UpgradeLiveClient upgrades the GPT-Live WebSocket handshake. Parameters: c
// is the request context. Returns: the client connection, or an error after
// the upgrader has answered the HTTP request.
func UpgradeLiveClient(c *gin.Context) (*websocket.Conn, error) {
	upgrader := websocket.Upgrader{
		CheckOrigin:      func(r *http.Request) bool { return true },
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     NegotiateRealtimeSubprotocols(c.Request),
	}
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return nil, errors.Wrap(err, "upgrade GPT-Live websocket")
	}
	return conn, nil
}

// ReadLiveFirstFrame reads the frame that configures a session. Parameters: conn is
// the upgraded client. Returns: the text frame or an error.
func ReadLiveFirstFrame(conn *websocket.Conn) ([]byte, error) {
	conn.SetReadLimit(liveStartReadLimit)
	if err := conn.SetReadDeadline(time.Now().Add(LiveStartTimeout)); err != nil {
		return nil, errors.Wrap(err, "set GPT-Live start deadline")
	}
	kind, message, err := conn.ReadMessage()
	if err != nil {
		return nil, errors.Wrap(err, "read GPT-Live session.start")
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		return nil, errors.Wrap(err, "clear GPT-Live start deadline")
	}
	if kind != websocket.TextMessage {
		return nil, liveRefusal("invalid_first_event", "the first GPT-Live client event must be a JSON text frame")
	}
	return message, nil
}

// SendLiveError writes a GPT-Live error event and closes the client.
// Parameters: conn is the client, code and message describe the refusal and
// closeCode is the WebSocket close status. Returns: nothing; write failures
// mean the client already left.
func SendLiveError(conn *websocket.Conn, code, message string, closeCode int) {
	event, err := json.Marshal(map[string]any{"type": "error", "error": map[string]any{
		"type": "invalid_request_error", "code": code, "message": message}})
	if err == nil {
		_ = conn.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
		_ = conn.WriteMessage(websocket.TextMessage, event)
	}
	reason := code
	if len(reason) > 120 {
		reason = reason[:120]
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(closeCode, reason),
		time.Now().Add(liveWriteTimeout))
}

// RunLiveSession dials the provider, forwards the admitted start frame and relays
// frames until either side ends, metering every provider frame through control.
// Parameters: ctx bounds the dial, lg logs, client is the upgraded caller, dialURL
// the validated provider URL and apiKey its credential, startFrame the admitted
// session.start, policy the client event policy, control the session accounting and
// timings bounds the silence of the provider connection.
// Returns: a failure when no provider session can exist (safe to refund), or nil
// once the relay ended.
func RunLiveSession(ctx context.Context, lg glog.Logger, client *websocket.Conn, dialURL, apiKey string, startFrame []byte,
	policy *LiveSessionPolicy, control LiveControl, timings providerlink.Timings) *rmodel.ErrorWithStatusCode {
	upstream, bizErr := DialLiveWebSocket(ctx, lg, dialURL, apiKey)
	if bizErr != nil {
		return bizErr
	}
	defer func() { _ = upstream.Close() }()
	if err := writeLiveProvider(upstream, startFrame); err != nil {
		return &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
			Message: "forward GPT-Live session.start failed", Type: rmodel.ErrorTypeOneAPI,
			Code: "upstream_connect_failed", RawError: err}}
	}
	client.SetReadLimit(liveMessageReadLimit)
	pump := &livePump{lg: lg, client: client, upstream: upstream, policy: policy, control: control,
		timings: timings, upstreamDone: make(chan struct{})}
	pump.run()
	return nil
}

// writeLiveProvider writes one text frame to the provider and never waits longer than
// liveWriteTimeout for a provider that has stopped reading. Parameters: conn is the
// provider socket and frame the event. Returns: a wrapped write error, after which the
// socket accepts no further frame.
func writeLiveProvider(conn *websocket.Conn, frame []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	return errors.Wrap(conn.WriteMessage(websocket.TextMessage, frame), "write voice provider frame")
}

// DialLiveWebSocket opens a provider WebSocket with the channel credential.
// Parameters: ctx bounds the dial, lg logs, dialURL is a validated URL and apiKey
// the provider credential. Returns: the connection or the classified failure.
func DialLiveWebSocket(ctx context.Context, lg glog.Logger, dialURL, apiKey string) (*websocket.Conn, *rmodel.ErrorWithStatusCode) {
	header := http.Header{}
	header.Set("Authorization", "Bearer "+apiKey)
	conn, failure := dialProviderWebSocket(ctx, lg, "GPT-Live", dialURL, header)
	if failure != nil {
		return nil, failure
	}
	conn.SetReadLimit(liveMessageReadLimit)
	return conn, nil
}

// liveClientFilter admits client events. FilterClientEvent takes one raw text frame and
// returns the event to forward, or a LiveControlError that drops it. Acknowledge sees
// every provider text frame before the caller does.
type liveClientFilter interface {
	FilterClientEvent(message []byte) (LiveClientEvent, error)
	Acknowledge(message []byte)
}

// livePump owns one session's relay goroutines. Writes are serialized per socket;
// after session.close is written no other client frame reaches the provider. GPT-Live
// and Realtime translation sessions share it: both end with session.close, which the
// provider answers with session.closed after it flushed its output.
type livePump struct {
	lg           glog.Logger
	client       *websocket.Conn
	upstream     *websocket.Conn
	policy       liveClientFilter
	control      LiveControl
	timings      providerlink.Timings
	link         *providerlink.Link
	clientMu     sync.Mutex
	clientGone   bool
	upstreamMu   sync.Mutex
	closeSent    bool
	upstreamDone chan struct{}
	// finished reports that the provider confirmed its final usage, and lost that its
	// connection ended before that and without a close, so that events may be missing.
	// Only the goroutine of run uses them, which also calls the control's Detached.
	finished, lost bool
}

// run relays until the provider connection ends, then closes the client. It takes
// no parameters and returns after every relay goroutine finished.
func (p *livePump) run() {
	var wg sync.WaitGroup
	p.link = providerlink.New(p.upstream, p.timings)
	p.control.Attached()
	wg.Go(p.copyClient)
	wg.Go(p.awaitStop)
	wg.Go(func() { p.link.KeepAlive(p.upstreamDone) })
	err := p.copyUpstream()
	p.lost = !p.finished && !providerLeft(err)
	p.control.Detached(p.link.MissedSince(err))
	close(p.upstreamDone)
	code, reason := websocket.CloseNormalClosure, "session ended"
	if stop := p.control.StopReason(); stop != nil {
		code, reason = websocket.ClosePolicyViolation, stop.Code
	} else if p.lost {
		p.writeClientError(providerLostCode, providerLostText)
		code, reason = websocket.CloseTryAgainLater, providerLostCode
	}
	p.clientMu.Lock()
	if !p.clientGone {
		_ = p.client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(liveWriteTimeout))
	}
	p.clientMu.Unlock()
	_ = p.client.Close()
	wg.Wait()
}

// awaitStop turns the session's stop signal into a provider close and bounds the
// wait for final usage. It takes no parameters and returns when the session is
// stopping or the provider already ended it.
func (p *livePump) awaitStop() {
	select {
	case <-p.upstreamDone:
		return
	case <-p.control.Stopping():
	}
	stop := p.control.StopReason()
	if stop != nil {
		p.writeClientError(stop.Code, stop.Message)
	}
	p.closeProvider(liveCloseFrame)
	p.lg.Info("voice session stopping", zap.Bool("gateway_initiated", stop != nil))
}

// closeProvider sends one session.close and starts the bounded drain. Parameters:
// frame is the caller's own close event or the gateway's. Returns: none; without a
// working connection the read deadline still ends the relay.
func (p *livePump) closeProvider(frame []byte) {
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	if p.closeSent {
		return
	}
	p.closeSent = true
	p.link.Drain(liveDrainTimeout)
	if err := writeLiveProvider(p.upstream, frame); err != nil {
		p.lg.Debug("voice session.close write failed", zap.String("error", err.Error()))
		return
	}
	p.link.ProveClose()
}

// copyClient forwards caller frames after the transport policy. It takes no
// parameters and returns when the caller leaves or the session stops.
func (p *livePump) copyClient() {
	for {
		kind, message, err := p.client.ReadMessage()
		if err != nil {
			p.clientMu.Lock()
			p.clientGone = true
			p.clientMu.Unlock()
			p.control.Stop(nil)
			return
		}
		if kind != websocket.TextMessage {
			p.writeClientError("invalid_event", "client events must be JSON text frames")
			continue
		}
		event, err := p.policy.FilterClientEvent(message)
		if err != nil {
			var refusal *LiveControlError
			if errors.As(err, &refusal) {
				p.writeClientError(refusal.Code, refusal.Message)
				continue
			}
			p.lg.Warn("voice session client event rejected", zap.String("error", err.Error()))
			p.writeClientError("invalid_event", "the client event could not be processed")
			continue
		}
		if event.Type == "session.close" {
			p.closeProvider(event.Frame)
			p.control.Stop(nil)
			continue
		}
		if !p.writeUpstream(event.Frame) {
			// The provider connection cannot carry the caller's events any more: end the
			// session instead of billing a one-way relay. The other direction may still
			// deliver the final usage, for which awaitStop bounds the wait.
			p.control.Stop(&LiveStop{Code: providerLostCode, Message: providerLostText})
		}
	}
}

// writeUpstream serializes one provider write. Parameters: frame is a text frame.
// Returns: false when the provider connection failed. A frame that arrives after
// session.close is dropped, because its work could no longer be funded.
func (p *livePump) writeUpstream(frame []byte) bool {
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	select {
	case <-p.control.Stopping():
		return true
	default:
	}
	if p.closeSent {
		return true
	}
	if err := writeLiveProvider(p.upstream, frame); err != nil {
		p.lg.Debug("voice session upstream write failed", zap.Error(err))
		return false
	}
	return true
}

// copyUpstream meters and forwards provider frames. It takes no parameters and
// returns the read error once the provider ended the session, fell silent or did not
// confirm its final usage in time.
func (p *livePump) copyUpstream() error {
	for {
		kind, message, err := p.link.Read()
		if err != nil {
			p.lg.Debug("voice session upstream ended", zap.String("error", err.Error()))
			return err
		}
		if kind == websocket.TextMessage {
			p.policy.Acknowledge(message)
			if p.control.Observe(message) {
				// Final usage is confirmed; bound the wait for the provider close.
				p.finished = true
				p.link.Drain(liveDrainTimeout)
			}
		}
		if !p.writeClient(kind, message) {
			p.control.Stop(nil)
		}
	}
}

// writeClient serializes one caller write. Parameters: kind and message are the
// frame. Returns: false when the caller is gone.
func (p *livePump) writeClient(kind int, message []byte) bool {
	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	if p.clientGone {
		return false
	}
	_ = p.client.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	if err := p.client.WriteMessage(kind, message); err != nil {
		p.lg.Debug("voice session client write failed", zap.String("error", err.Error()))
		p.clientGone = true
		return false
	}
	return true
}

// writeClientError sends one error event to the caller. Parameters: code and
// message describe the refusal. Returns: none.
func (p *livePump) writeClientError(code, message string) {
	event, err := json.Marshal(map[string]any{"type": "error", "error": map[string]any{
		"type": "invalid_request_error", "code": code, "message": message}})
	if err != nil {
		p.lg.Warn("encode voice session error event failed", zap.String("error", err.Error()))
		return
	}
	p.writeClient(websocket.TextMessage, event)
}

// IsLiveModel reports whether name is a GPT-Live model ID served only on the
// /v1/live/sessions transport. Parameters: name is a requested or mapped
// model. Returns: true for the gpt-live family.
func IsLiveModel(name string) bool {
	return adaptor.IsOpenAILiveSessionModel(name)
}
