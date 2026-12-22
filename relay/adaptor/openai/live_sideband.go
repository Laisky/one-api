package openai

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gorilla/websocket"

	rmeta "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/realtime"
)

// Sideband monitoring bounds. The sideband is the gateway's only view of a
// WebRTC session, so it reconnects until the session ends or the gateway
// stops; a provider refusal to attach means the session no longer exists.
const (
	liveSidebandBackoffMin  = time.Second
	liveSidebandBackoffMax  = 15 * time.Second
	liveSidebandGoneStrikes = 3
)

// liveSessionIDPattern bounds the opaque provider session ID before it is
// placed in a URL path.
var liveSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ValidLiveSessionID reports whether id is a safe opaque provider session ID.
// Parameters: id is the provider value. Returns: true when it may be stored
// and placed in a URL path.
func ValidLiveSessionID(id string) bool { return liveSessionIDPattern.MatchString(id) }

// LiveSidebandOutcome reports how sideband monitoring ended.
type LiveSidebandOutcome int

const (
	// LiveSidebandClosed means session.closed confirmed the final usage.
	LiveSidebandClosed LiveSidebandOutcome = iota
	// LiveSidebandGone means the provider refused to attach: the session
	// ended without the gateway observing its final usage.
	LiveSidebandGone
	// LiveSidebandDetached means the gateway is stopping; the session keeps
	// running and another instance must adopt it.
	LiveSidebandDetached
)

// LiveSidebandTarget identifies the provider session and its credentials.
type LiveSidebandTarget struct {
	BaseURL   string
	Override  string
	APIKey    string
	SessionID string
}

// LiveSidebandTargetFromMeta builds a target from routed channel metadata.
// Parameters: m is the channel meta and sessionID the provider session.
// Returns: the target.
func LiveSidebandTargetFromMeta(m *rmeta.Meta, sessionID string) LiveSidebandTarget {
	return LiveSidebandTarget{BaseURL: m.BaseURL, Override: m.UpstreamEndpointURLOverride(), APIKey: m.APIKey, SessionID: sessionID}
}

// liveEndpointURL resolves the Live collection URL with scheme. Parameters:
// base and override are the channel URLs and websocket selects ws/wss.
// Returns: the URL whose path is the /v1/live/sessions collection.
func liveEndpointURL(base, override string, websocketScheme bool) (*url.URL, error) {
	if base == "" {
		base = "https://api.openai.com"
	}
	overridden := false
	if override != "" {
		base, overridden = override, true
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, errors.Wrap(ErrInvalidProviderWebSocketURL, "channel GPT-Live URL does not parse")
	}
	secure := u.Scheme == "" || u.Scheme == "https" || u.Scheme == "wss"
	if !secure && u.Scheme != "http" && u.Scheme != "ws" {
		return nil, errors.Wrap(ErrInvalidProviderWebSocketURL, "unsupported GPT-Live URL scheme")
	}
	switch {
	case websocketScheme && secure:
		u.Scheme = "wss"
	case websocketScheme:
		u.Scheme = "ws"
	case secure:
		u.Scheme = "https"
	default:
		u.Scheme = "http"
	}
	if !overridden || u.Path == "" || u.Path == "/" {
		u.Path = "/v1/live/sessions"
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery, u.Fragment, u.RawFragment = "", "", ""
	return u, nil
}

// LiveSessionsRESTURL returns the HTTPS session-creation URL. Parameters: m
// is the channel meta. Returns: the URL or a policy error.
func LiveSessionsRESTURL(m *rmeta.Meta) (string, error) {
	u, err := liveEndpointURL(m.BaseURL, m.UpstreamEndpointURLOverride(), false)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// liveSidebandURL returns the attach URL of target. Parameters: target names
// the session. Returns: a validated wss URL with graceful_close=true.
func liveSidebandURL(target LiveSidebandTarget) (string, error) {
	if !ValidLiveSessionID(target.SessionID) {
		return "", errors.New("invalid GPT-Live session id")
	}
	u, err := liveEndpointURL(target.BaseURL, target.Override, true)
	if err != nil {
		return "", err
	}
	u.Path = u.Path + "/" + target.SessionID + "/attach"
	u.RawQuery = "graceful_close=true"
	return ValidateProviderWebSocketURL(u.String())
}

// RunLiveSideband meters and controls one provider session through its
// sideband until the session closes, disappears or the gateway stops.
// Parameters: ctx is cancelled on gateway shutdown, lg logs, target names the
// session, started is when the provider session was created (the lifetime
// cap counts from it, also for adopted sessions), ledger collects usage,
// funding is the session budget and persist records billable progress
// durably. Returns: the outcome; the ledger is not finished, so the caller
// decides settlement.
func RunLiveSideband(ctx context.Context, lg glog.Logger, target LiveSidebandTarget, started time.Time,
	ledger *realtime.OpenAILiveLedger, funding LiveFunding, persist func()) LiveSidebandOutcome {
	monitor := &liveSideband{lg: lg, target: target, ledger: ledger, funding: funding, persist: persist}
	return monitor.run(ctx, started.Add(LiveMaxLifetime))
}

// liveSideband is the state of one sideband monitor.
type liveSideband struct {
	lg          glog.Logger
	target      LiveSidebandTarget
	ledger      *realtime.OpenAILiveLedger
	funding     LiveFunding
	persist     func()
	terminating bool
	closeSentAt time.Time
	goneStrikes int
}

// run attaches, relays events into the ledger and reattaches after
// disconnects. Parameters: ctx stops monitoring and deadline is the session
// lifetime cap. Returns: the outcome.
func (s *liveSideband) run(ctx context.Context, deadline time.Time) LiveSidebandOutcome {
	backoff := liveSidebandBackoffMin
	for {
		if ctx.Err() != nil {
			return LiveSidebandDetached
		}
		if time.Now().After(deadline) {
			s.terminating = true
		}
		conn, status, err := s.attach(ctx)
		if err != nil {
			if status == http.StatusNotFound || status == http.StatusGone || status == http.StatusBadRequest {
				s.goneStrikes++
				if s.goneStrikes >= liveSidebandGoneStrikes {
					s.lg.Warn("GPT-Live sideband refused; treating the session as ended", zap.Int("status", status))
					return LiveSidebandGone
				}
			}
			s.lg.Debug("GPT-Live sideband attach failed", zap.Int("status", status), zap.String("error", err.Error()))
			if !sleepContext(ctx, backoff) {
				return LiveSidebandDetached
			}
			backoff = min(backoff*2, liveSidebandBackoffMax)
			continue
		}
		s.goneStrikes, backoff = 0, liveSidebandBackoffMin
		outcome, finished := s.serve(ctx, conn, deadline)
		_ = conn.Close()
		if finished {
			return outcome
		}
		if !sleepContext(ctx, backoff) {
			return LiveSidebandDetached
		}
	}
}

// attach dials the sideband. Parameters: ctx bounds the dial. Returns: the
// connection, the provider handshake status (0 without one) and an error.
func (s *liveSideband) attach(ctx context.Context) (*websocket.Conn, int, error) {
	target, err := liveSidebandURL(s.target)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+s.target.APIKey)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, response, err := dialer.DialContext(ctx, target, header)
	status := 0
	if response != nil {
		status = response.StatusCode
		if response.Body != nil {
			_ = response.Body.Close()
		}
	}
	if err != nil {
		return nil, status, errors.Wrap(err, "attach GPT-Live sideband")
	}
	conn.SetReadLimit(liveMessageReadLimit)
	return conn, status, nil
}

// serve reads one sideband connection. Parameters: ctx stops monitoring and
// deadline is the session lifetime cap. Returns: the outcome and whether
// monitoring finished; false asks the caller to reattach.
func (s *liveSideband) serve(ctx context.Context, conn *websocket.Conn, deadline time.Time) (LiveSidebandOutcome, bool) {
	var writeMu sync.Mutex
	sendClose := func() {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(liveWriteTimeout))
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.close"}`)); err != nil {
			s.lg.Debug("GPT-Live sideband session.close write failed", zap.String("error", err.Error()))
			return
		}
		s.closeSentAt = time.Now()
	}
	if s.terminating {
		sendClose()
	}
	frames := make(chan []byte)
	readErr := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			kind, message, err := conn.ReadMessage()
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
	ticker := time.NewTicker(LiveFundingInterval)
	defer ticker.Stop()
	lifetime := time.NewTimer(time.Until(deadline))
	defer lifetime.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = conn.Close()
			return LiveSidebandDetached, true
		case err := <-readErr:
			s.lg.Debug("GPT-Live sideband disconnected", zap.String("error", err.Error()))
			return LiveSidebandDetached, false
		case message := <-frames:
			progress, observeErr := s.ledger.Observe(message)
			if observeErr != nil {
				s.lg.Warn("GPT-Live sideband accounting issue", zap.String("error", observeErr.Error()))
				if errors.Is(observeErr, realtime.ErrLedgerLimit) && !s.terminating {
					s.terminating = true
					sendClose()
				}
			}
			if fundErr := s.funding.Observe(progress); fundErr != nil && !s.terminating {
				s.terminating = true
				sendClose()
			}
			if len(progress.NewRecords) > 0 || progress.Delegated || progress.Closed {
				s.persist()
			}
			if progress.Closed {
				return LiveSidebandClosed, true
			}
		case now := <-ticker.C:
			if s.terminating {
				if time.Since(s.closeSentAt) > liveDrainTimeout {
					sendClose()
				}
				continue
			}
			if err := s.funding.Tick(now); err != nil {
				s.terminating = true
				sendClose()
			}
			s.persist()
		case <-lifetime.C:
			if !s.terminating {
				s.lg.Info("GPT-Live session reached the gateway lifetime cap")
				s.terminating = true
				sendClose()
			}
		}
	}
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
