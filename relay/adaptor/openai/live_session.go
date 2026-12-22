package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/adaptor"
	rmeta "github.com/Laisky/one-api/relay/meta"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/realtime"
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
	// LiveMaxLifetime bounds one session so funding exposure stays finite.
	LiveMaxLifetime = 2 * time.Hour
	// liveDrainTimeout bounds the wait for session.closed after session.close,
	// so final usage is captured without holding the socket indefinitely.
	liveDrainTimeout = 15 * time.Second
	// LiveFundingInterval is how often the session budget is extended ahead of
	// elapsed time.
	LiveFundingInterval = 10 * time.Second
	liveWriteTimeout    = 10 * time.Second
)

// LiveFunding is the controller-owned budget of one GPT-Live session. Both
// methods may be called concurrently; an error stops the session.
type LiveFunding interface {
	// Start marks the moment upstream session time can begin accruing.
	Start(at time.Time)
	// Observe funds the backend work reported by one upstream frame.
	Observe(progress realtime.OpenAILiveProgress) error
	// Tick keeps the reservation ahead of elapsed session time.
	Tick(now time.Time) error
	// SetBackend records the admitted delegated Responses model and the
	// effective output limit used to bound unreceipted backend responses.
	SetBackend(model string, maxOutputTokens int64)
}

// liveTermination is a gateway-initiated stop with its client-facing reason.
type liveTermination struct {
	code    string
	message string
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

// ReadLiveSessionStart reads and validates the first client frame.
// Parameters: conn is the upgraded client. Returns: the parsed start or an
// error; a *LiveControlError explains a policy refusal.
func ReadLiveSessionStart(conn *websocket.Conn) (*LiveSessionStart, error) {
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
	return ParseLiveSessionStart(message)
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

// liveUpstreamURL builds the provider handshake URL. Parameters: m carries the
// channel base URL and any per-endpoint override. Returns: a validated
// credential-free wss URL without query parameters.
func liveUpstreamURL(m *rmeta.Meta) (string, error) {
	base := m.BaseURL
	if base == "" {
		base = "https://api.openai.com"
	}
	overridden := false
	if override := m.UpstreamEndpointURLOverride(); override != "" {
		base, overridden = override, true
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", errors.Wrap(ErrInvalidProviderWebSocketURL, "channel GPT-Live URL does not parse")
	}
	switch u.Scheme {
	case "", "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", errors.Wrap(ErrInvalidProviderWebSocketURL, "unsupported GPT-Live URL scheme")
	}
	if !overridden || u.Path == "" || u.Path == "/" {
		u.Path = "/v1/live/sessions"
	}
	u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
	return ValidateProviderWebSocketURL(u.String())
}

// RunLiveSession dials the provider, forwards startFrame and relays frames
// until either side ends, metering every upstream frame. Parameters: ctx
// carries the request logger, client is the upgraded caller, m the routed
// channel, startFrame the admitted session.start, funding the session budget
// and admit the delegation backend policy. Returns: a start failure before any
// provider session traffic (safe to refund), or the finished ledger.
func RunLiveSession(ctx context.Context, lg glog.Logger, client *websocket.Conn, m *rmeta.Meta, startFrame []byte,
	funding LiveFunding, admit LiveBackendAdmission) (*rmodel.ErrorWithStatusCode, *realtime.OpenAILiveLedger) {
	target, err := liveUpstreamURL(m)
	if err != nil {
		return &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
			Message: "resolve GPT-Live upstream url failed", Type: rmodel.ErrorTypeOneAPI,
			Code: "upstream_url_resolve_failed", RawError: err}}, nil
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+m.APIKey)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	upstream, handshake, err := dialer.DialContext(ctx, target, header)
	if err != nil {
		status, fromUpstream := WebSocketHandshakeFailureStatus(lg, handshake)
		return &rmodel.ErrorWithStatusCode{StatusCode: status, Error: rmodel.Error{
			Message: "upstream GPT-Live connect failed: " + err.Error(), Type: rmodel.ErrorTypeOneAPI,
			Code: "upstream_connect_failed", RawError: errors.Wrap(err, "dial upstream GPT-Live websocket"),
			FromUpstream: fromUpstream}}, nil
	}
	defer func() { _ = upstream.Close() }()
	upstream.SetReadLimit(liveMessageReadLimit)
	client.SetReadLimit(liveMessageReadLimit)
	if err := writeLiveUpstreamFrame(upstream, startFrame); err != nil {
		return &rmodel.ErrorWithStatusCode{StatusCode: http.StatusBadGateway, Error: rmodel.Error{
			Message: "forward GPT-Live session.start failed", Type: rmodel.ErrorTypeOneAPI,
			Code: "upstream_connect_failed", RawError: errors.Wrap(err, "write GPT-Live session.start")}}, nil
	}
	pump := &livePump{lg: lg, client: client, upstream: upstream, funding: funding, admit: admit,
		ledger: realtime.NewOpenAILiveLedger(), policy: newLiveClientPolicy(startFrame), stop: make(chan struct{}), upstreamDone: make(chan struct{})}
	pump.ledger.SetBackend(pump.policy.model, pump.policy.maxOutput)
	funding.Start(time.Now())
	pump.run()
	return nil, pump.ledger
}

// writeLiveUpstreamFrame bounds every provider data write, including the
// initial session.start before the session pump and timers exist.
func writeLiveUpstreamFrame(upstream *websocket.Conn, frame []byte) error {
	if err := upstream.SetWriteDeadline(time.Now().Add(liveWriteTimeout)); err != nil {
		return errors.Wrap(err, "set GPT-Live upstream write deadline")
	}
	if err := upstream.WriteMessage(websocket.TextMessage, frame); err != nil {
		return errors.Wrap(err, "write GPT-Live upstream frame")
	}
	return nil
}

// livePump owns one session's relay goroutines. The ledger is written only by
// the upstream reader; clients and upstream writes are serialized per socket.
type livePump struct {
	lg           glog.Logger
	client       *websocket.Conn
	upstream     *websocket.Conn
	funding      LiveFunding
	admit        LiveBackendAdmission
	ledger       *realtime.OpenAILiveLedger
	policy       *liveClientPolicy
	clientMu     sync.Mutex
	upstreamMu   sync.Mutex
	stopOnce     sync.Once
	stop         chan struct{}
	upstreamDone chan struct{}
	mu           sync.Mutex
	clientGone   bool
	termination  *liveTermination
}

// run relays until the upstream session ends, then closes the client.
// Parameters: none. Returns: nothing; the ledger is finished on return.
func (p *livePump) run() {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.copyClient() }()
	go func() { defer wg.Done(); p.fund() }()
	p.copyUpstream()
	close(p.upstreamDone)
	p.ledger.Finish()
	p.mu.Lock()
	term, gone := p.termination, p.clientGone
	p.mu.Unlock()
	if !gone {
		code, reason := websocket.CloseNormalClosure, "session ended"
		if term != nil {
			code, reason = websocket.ClosePolicyViolation, term.code
		}
		p.clientMu.Lock()
		_ = p.client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(liveWriteTimeout))
		p.clientMu.Unlock()
	}
	_ = p.client.Close()
	wg.Wait()
}

// terminate stops a session gracefully once: it tells the caller why, asks
// the provider to close and bounds the wait for the final usage snapshot.
// Parameters: term is the gateway reason, or nil when the caller left.
// Returns: nothing.
func (p *livePump) terminate(term *liveTermination) {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		if term != nil && p.termination == nil {
			p.termination = term
		}
		gone := p.clientGone
		p.mu.Unlock()
		close(p.stop)
		if term != nil && !gone {
			p.writeClientError(term.code, term.message)
		}
		p.closeUpstream()
		// The underlying net.Conn permits changing deadlines while the
		// WebSocket reader is blocked, including from the funding goroutine.
		_ = p.upstream.NetConn().SetReadDeadline(time.Now().Add(liveDrainTimeout))
		p.lg.Info("GPT-Live session stopping", zap.Bool("gateway_initiated", term != nil))
	})
}

// copyClient forwards caller frames after the transport policy. Parameters:
// none. Returns: when the caller leaves or the session ends.
func (p *livePump) copyClient() {
	for {
		kind, message, err := p.client.ReadMessage()
		if err != nil {
			p.mu.Lock()
			p.clientGone = true
			p.mu.Unlock()
			p.terminate(nil)
			return
		}
		select {
		case <-p.upstreamDone:
			return
		case <-p.stop:
			return
		default:
		}
		if kind != websocket.TextMessage {
			p.writeClientError("invalid_event", "GPT-Live client events must be JSON text frames")
			continue
		}
		frame, _, err := p.policy.filter(message, p.admit)
		if err != nil {
			var refusal *LiveControlError
			if errors.As(err, &refusal) {
				p.writeClientError(refusal.Code, refusal.Message)
				continue
			}
			p.lg.Warn("GPT-Live client event rejected", zap.String("error", err.Error()))
			p.writeClientError("invalid_event", "the client event could not be processed")
			continue
		}
		if !p.writeUpstream(frame) {
			// A concurrent termination or provider close is already draining.
			// An independent write failure must also stop funding and bound
			// the upstream reader, even if session.close cannot be written.
			select {
			case <-p.stop:
			case <-p.upstreamDone:
			default:
				p.terminate(&liveTermination{code: "upstream_write_failed", message: "the GPT-Live provider connection failed"})
			}
			return
		}
	}
}

// copyUpstream meters and forwards provider frames until the upstream closes.
// Parameters: none. Returns: when the provider ends the session or the drain
// deadline passes.
func (p *livePump) copyUpstream() {
	for {
		kind, message, err := p.upstream.ReadMessage()
		if err != nil {
			select {
			case <-p.stop:
			default:
				p.lg.Debug("GPT-Live upstream ended", zap.Error(err))
			}
			return
		}
		if kind == websocket.TextMessage {
			progress, observeErr := p.ledger.Observe(message)
			p.policy.observeBackend(progress.Backend)
			if observeErr != nil {
				p.lg.Warn("GPT-Live usage accounting issue", zap.String("error", observeErr.Error()))
				if errors.Is(observeErr, realtime.ErrLedgerLimit) {
					p.terminate(&liveTermination{code: "live_billing_capacity", message: "the session reached the gateway's accounting limit"})
				}
			}
			if fundErr := p.funding.Observe(progress); fundErr != nil {
				p.terminate(&liveTermination{code: "insufficient_quota", message: "insufficient quota to continue the GPT-Live session"})
			}
			if progress.Closed {
				// Final usage is confirmed; bound the wait for the provider close.
				_ = p.upstream.SetReadDeadline(time.Now().Add(liveDrainTimeout))
			}
		}
		p.mu.Lock()
		gone := p.clientGone
		p.mu.Unlock()
		if !gone {
			p.clientMu.Lock()
			_ = p.client.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
			writeErr := p.client.WriteMessage(kind, message)
			p.clientMu.Unlock()
			if writeErr != nil {
				p.mu.Lock()
				p.clientGone = true
				p.mu.Unlock()
				p.terminate(nil)
			}
		}
	}
}

// fund extends the reservation ahead of elapsed time and enforces the session
// lifetime. Parameters: none. Returns: when the upstream reader stops.
func (p *livePump) fund() {
	ticker := time.NewTicker(LiveFundingInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(LiveMaxLifetime)
	defer deadline.Stop()
	for {
		select {
		case <-p.upstreamDone:
			return
		case <-deadline.C:
			p.terminate(&liveTermination{code: "session_lifetime_exceeded", message: "the GPT-Live session reached the gateway's maximum duration"})
		case now := <-ticker.C:
			select {
			case <-p.stop:
				continue
			default:
			}
			if err := p.funding.Tick(now); err != nil {
				p.terminate(&liveTermination{code: "insufficient_quota", message: "insufficient quota to continue the GPT-Live session"})
			}
		}
	}
}

// writeUpstream serializes one caller event. The stop check is made under
// the same lock as the write so a previously admitted event cannot slip past
// termination while waiting for the provider writer. An already in-flight
// write can finish, but no later event starts after stop is published.
func (p *livePump) writeUpstream(frame []byte) bool {
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	select {
	case <-p.stop:
		return false
	case <-p.upstreamDone:
		return false
	default:
	}
	return p.writeUpstreamLocked(frame)
}

// closeUpstream is the gateway-owned final event; it bypasses the caller
// stop gate while retaining the same serialized, bounded write.
func (p *livePump) closeUpstream() {
	p.upstreamMu.Lock()
	defer p.upstreamMu.Unlock()
	select {
	case <-p.upstreamDone:
		return
	default:
	}
	p.writeUpstreamLocked([]byte(`{"type":"session.close"}`))
}

// writeUpstreamLocked writes one provider event while the caller holds upstreamMu.
func (p *livePump) writeUpstreamLocked(frame []byte) bool {
	if err := writeLiveUpstreamFrame(p.upstream, frame); err != nil {
		p.lg.Debug("GPT-Live upstream write failed", zap.Error(err))
		return false
	}
	return true
}

// writeClientError sends one non-fatal error event to the caller.
// Parameters: code and message describe the refusal. Returns: nothing.
func (p *livePump) writeClientError(code, message string) {
	event, err := json.Marshal(map[string]any{"type": "error", "error": map[string]any{
		"type": "invalid_request_error", "code": code, "message": message}})
	if err != nil {
		return
	}
	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	_ = p.client.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	if err := p.client.WriteMessage(websocket.TextMessage, event); err != nil {
		p.lg.Debug("GPT-Live client error event write failed", zap.String("code", code), zap.Error(err))
	}
}

// IsLiveModel reports whether name is a GPT-Live model ID served only on the
// /v1/live/sessions transport. Parameters: name is a requested or mapped
// model. Returns: true for the gpt-live family.
func IsLiveModel(name string) bool {
	return adaptor.IsOpenAILiveSessionModel(name)
}
