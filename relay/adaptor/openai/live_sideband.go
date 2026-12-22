package openai

import (
	"context"
	"net/http"
	"net/url"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/providerlink"
)

// liveSidebandGoneStrikes consecutive "no such session" answers prove that a
// session ended.
const liveSidebandGoneStrikes = 3

// LiveSidebandTimings bounds sideband monitoring. The sideband is the gateway's
// only view of a WebRTC or SIP session, so it reconnects until the session ends
// or the gateway stops.
type LiveSidebandTimings struct {
	// BackoffMin and BackoffMax bound the delay between failed attach attempts.
	BackoffMin, BackoffMax time.Duration
	// SettleIn is how long a session that was never attached may be unknown to
	// the provider before "no such session" proves that it ended.
	SettleIn time.Duration
	// CloseRetry spaces repeated session.close requests and AbandonAfter bounds
	// how long one that the provider has read may stay unconfirmed before settling on
	// estimates.
	CloseRetry, AbandonAfter time.Duration
	// Link bounds the silence of one attached connection.
	Link providerlink.Timings
}

// DefaultLiveSidebandTimings returns the production bounds. It takes no parameters.
func DefaultLiveSidebandTimings() LiveSidebandTimings {
	return LiveSidebandTimings{BackoffMin: time.Second, BackoffMax: 15 * time.Second, SettleIn: time.Minute,
		CloseRetry: liveDrainTimeout, AbandonAfter: time.Minute}
}

// LiveSidebandOutcome reports how sideband monitoring ended.
type LiveSidebandOutcome int

const (
	// LiveSidebandClosed means session.closed confirmed the final usage.
	LiveSidebandClosed LiveSidebandOutcome = iota
	// LiveSidebandUnconfirmed means the session ended, expired or ignored
	// session.close without the gateway observing its final usage.
	LiveSidebandUnconfirmed
	// LiveSidebandDetached means the gateway is stopping; the session keeps
	// running and another instance must adopt it.
	LiveSidebandDetached
)

// RunLiveSideband meters and controls one provider session through its sideband
// until the session ends or ctx is cancelled. Closing the sideband never ends the
// session itself. Parameters: ctx is cancelled when the gateway stops or loses
// ownership, lg logs, target and sessionID name the provider session, control is
// its accounting and timings bounds the monitoring. Returns: the outcome, from
// which the caller settles.
func RunLiveSideband(ctx context.Context, lg glog.Logger, target LiveTarget, sessionID string, control LiveControl,
	timings LiveSidebandTimings) LiveSidebandOutcome {
	monitor := &liveSideband{lg: lg, target: target, sessionID: sessionID, control: control, timings: timings, began: time.Now()}
	return monitor.run(ctx)
}

// liveSideband is the state of one sideband monitor.
type liveSideband struct {
	lg        glog.Logger
	target    LiveTarget
	sessionID string
	control   LiveControl
	timings   LiveSidebandTimings
	began     time.Time
	attached  bool
	strikes   int
	// closeRead is when the provider first proved to have read session.close.
	closeRead time.Time
}

// run attaches, relays events into the accounting and reattaches after
// disconnects. Parameters: ctx stops monitoring. Returns: the outcome.
func (s *liveSideband) run(ctx context.Context) LiveSidebandOutcome {
	backoff := time.Duration(0)
	for {
		if ctx.Err() != nil {
			return LiveSidebandDetached
		}
		if s.abandoned(time.Now()) {
			return LiveSidebandUnconfirmed
		}
		conn, status := s.attach(ctx)
		if conn == nil {
			if (status == http.StatusNotFound || status == http.StatusGone) && (s.attached || time.Since(s.began) >= s.timings.SettleIn) {
				if s.strikes++; s.strikes >= liveSidebandGoneStrikes {
					s.lg.Info("GPT-Live session no longer exists at the provider", zap.Int("status", status))
					return LiveSidebandUnconfirmed
				}
			}
			backoff = min(max(backoff*2, s.timings.BackoffMin), s.timings.BackoffMax)
			if !sleepContext(ctx, backoff) {
				return LiveSidebandDetached
			}
			continue
		}
		s.attached, s.strikes = true, 0
		connected := time.Now()
		s.control.Attached()
		outcome, missedSince, finished := s.serve(ctx, conn)
		s.control.Detached(missedSince)
		_ = conn.Close()
		if finished {
			return outcome
		}
		// The provider replays only the preceding seconds, so the first reattach
		// is immediate; a connection that keeps failing backs off.
		if time.Since(connected) > s.timings.BackoffMax {
			backoff = 0
			continue
		}
		if backoff > 0 && !sleepContext(ctx, backoff) {
			return LiveSidebandDetached
		}
		backoff = min(max(backoff*2, s.timings.BackoffMin), s.timings.BackoffMax)
	}
}

// abandoned reports whether waiting longer cannot produce final usage.
// Parameters: now is the current time. Returns: true after the session's expiry,
// or when a session.close that the provider has read stayed unconfirmed for too long.
// A close that was only written may have gone into a dead connection: that session is
// followed until its expiry instead, because it may still be running and billing.
func (s *liveSideband) abandoned(now time.Time) bool {
	if !s.closeRead.IsZero() && now.Sub(s.closeRead) >= s.timings.AbandonAfter {
		s.lg.Warn("GPT-Live session.close stayed unconfirmed; settling on estimates")
		return true
	}
	if now.After(s.control.Expiry()) {
		s.lg.Warn("GPT-Live session passed its expiry unconfirmed; settling on estimates")
		return true
	}
	return false
}

// attach dials the sideband. Parameters: ctx bounds the dial. Returns: the
// connection, or nil and the provider handshake status (0 without one).
func (s *liveSideband) attach(ctx context.Context) (*websocket.Conn, int) {
	dialURL, err := s.target.SessionWebSocketURL(s.sessionID, "attach", url.Values{"graceful_close": {"false"}})
	if err != nil {
		s.lg.Warn("GPT-Live sideband URL is invalid", zap.String("error", err.Error()))
		return nil, 0
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+s.target.APIKey)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, response, err := dialer.DialContext(ctx, dialURL, header)
	if err != nil {
		status := 0
		if response != nil {
			status = response.StatusCode
			if response.Body != nil {
				_ = response.Body.Close()
			}
		}
		s.lg.Debug("GPT-Live sideband attach failed", zap.Int("status", status), zap.String("error", err.Error()))
		return nil, status
	}
	conn.SetReadLimit(liveMessageReadLimit)
	return conn, 0
}

// serve reads one sideband connection. Parameters: ctx stops monitoring and conn
// is the attached socket. Returns: the outcome; the instant from which events may have
// been missed; and whether monitoring finished, where false asks the caller to
// reattach.
func (s *liveSideband) serve(ctx context.Context, conn *websocket.Conn) (LiveSidebandOutcome, time.Time, bool) {
	frames, readErr, done := make(chan []byte), make(chan error, 1), make(chan struct{})
	defer close(done)
	link := providerlink.New(conn, s.timings.Link)
	go link.KeepAlive(done)
	go func() {
		for {
			kind, message, err := link.Read()
			if err != nil {
				readErr <- err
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
	defer func() { s.noteClose(link) }()
	stopping := s.control.Stopping()
	var retryClose <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return LiveSidebandDetached, time.Now(), true
		case err := <-readErr:
			s.lg.Debug("GPT-Live sideband disconnected", zap.String("error", err.Error()))
			return LiveSidebandDetached, link.MissedSince(err), false
		case message := <-frames:
			if s.control.Observe(message) {
				return LiveSidebandClosed, time.Now(), true
			}
		case <-stopping:
			// Asked once per connection and again while the provider stays silent.
			stopping = nil
			if ctx.Err() != nil {
				continue
			}
			s.sendClose(conn, link)
			timer := time.NewTicker(s.timings.CloseRetry)
			defer timer.Stop()
			retryClose = timer.C
		case <-retryClose:
			s.noteClose(link)
			if s.abandoned(time.Now()) {
				return LiveSidebandUnconfirmed, time.Now(), true
			}
			s.sendClose(conn, link)
		}
	}
}

// noteClose remembers the first proof that the provider has read session.close.
// Parameters: link is the connection that may hold it. Returns: none.
func (s *liveSideband) noteClose(link *providerlink.Link) {
	if s.closeRead.IsZero() {
		s.closeRead = link.CloseRead()
	}
}

// sendClose asks the provider to end the session and to prove that it read the request.
// Parameters: conn is the attached socket and link watches it. Returns: none; a failed
// write surfaces as a disconnect and is retried.
func (s *liveSideband) sendClose(conn *websocket.Conn, link *providerlink.Link) {
	_ = conn.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
	if err := conn.WriteMessage(websocket.TextMessage, liveCloseFrame); err != nil {
		s.lg.Debug("GPT-Live sideband session.close write failed", zap.String("error", err.Error()))
		return
	}
	link.ProveClose()
}

// sleepContext waits d unless ctx ends first. Parameters: ctx and d.
// Returns: false when ctx ended.
func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
