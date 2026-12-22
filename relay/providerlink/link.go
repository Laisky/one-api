// Package providerlink watches the WebSocket connection to a provider for signs of life.
// The adaptors of all Realtime APIs share it.
package providerlink

import (
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
)

const (
	// closePing marks the ping that follows the last event of a session. Its pong proves
	// that the provider has read that event as well, because a connection keeps the order
	// of frames.
	closePing = "session.close"
	// pingTimeout bounds the write of one ping.
	pingTimeout = 10 * time.Second
)

// Timings bounds how long a provider connection may be silent. Zero values select the
// defaults.
type Timings struct {
	// Ping is the interval between pings and Silence the time without any sign of life
	// after which the connection counts as lost.
	Ping, Silence time.Duration
	// Unproven replaces a shorter Silence until the provider has answered a first ping. It
	// is for providers that nobody has shown to answer pings: a missing pong then says
	// nothing about them. Zero means that the provider is known to answer.
	Unproven time.Duration
}

// DefaultTimings returns the production bounds. It takes no parameters.
func DefaultTimings() Timings {
	return Timings{Ping: 10 * time.Second, Silence: 25 * time.Second}
}

// UnprovenSilence is the Unproven bound of a provider without a documented heartbeat, such
// as an OpenAI-compatible server. A conversation in which nobody speaks sends no events, so
// the bound has to exceed an ordinary pause.
const UnprovenSilence = 5 * time.Minute

// answeringDomains lists the providers that are known to answer pings. No provider
// documents it. The evidence, checked on 2026-12-22, is that their official Python SDKs
// open the socket with the defaults of the websockets library, which pings every 20 seconds
// and closes the session with code 1011 when no pong arrives within 20 seconds, whatever
// else it receives (https://websockets.readthedocs.io/en/stable/topics/keepalive.html):
//   - OpenAI and Azure OpenAI: _connect_ws in
//     https://github.com/openai/openai-python/blob/main/src/openai/resources/realtime/realtime.py,
//     which Microsoft's quickstart uses as well
//     (https://learn.microsoft.com/azure/ai-foundry/openai/realtime-audio-quickstart).
//   - Gemini Developer API and Vertex AI: one ws_connect call for both in
//     https://github.com/googleapis/python-genai/blob/main/google/genai/live.py. One open
//     report has the Developer API leave a ping unanswered after a turn
//     (https://github.com/googleapis/python-genai/issues/2935), which ends the session of
//     the official client too.
var answeringDomains = []string{
	"openai.com", "openai.azure.com", "cognitiveservices.azure.com", "services.ai.azure.com", "googleapis.com",
}

// For adapts the bounds to one provider. A provider without evidence is not given up for
// missing pongs alone: until its first pong, only the longer silence of all its frames
// counts. Parameters: endpoint is the URL that is dialed and unproven that longer bound,
// which an Unproven already set replaces. Returns: the bounds for New.
func (t Timings) For(endpoint string, unproven time.Duration) Timings {
	if target, err := url.Parse(endpoint); err == nil {
		host := strings.TrimSuffix(strings.ToLower(target.Hostname()), ".")
		if slices.ContainsFunc(answeringDomains, func(domain string) bool { return host == domain || strings.HasSuffix(host, "."+domain) }) {
			t.Unproven = 0
			return t
		}
	}
	if t.Unproven <= 0 {
		t.Unproven = unproven
	}
	return t
}

// withDefaults replaces zero bounds. It takes no parameters.
func (t Timings) withDefaults() Timings {
	defaults := DefaultTimings()
	if t.Ping <= 0 {
		t.Ping = defaults.Ping
	}
	if t.Silence <= 0 {
		t.Silence = defaults.Silence
	}
	return t
}

// Link watches one provider connection for signs of life. A provider that vanishes
// without closing its connection leaves the socket open for minutes, during which its
// session may go on and cost money that the gateway neither sees nor can stop. Reads
// must have one caller; every other method is safe for concurrent use.
type Link struct {
	conn    *websocket.Conn
	timings Timings

	mu   sync.Mutex
	seen time.Time
	// answers is set once the provider has answered a ping.
	answers bool
	// limit ends the wait for final usage, zero while the session runs.
	limit time.Time
	// closed is when the provider proved to have read the last event.
	closed time.Time
}

// New starts watching a fresh connection. Parameters: conn is the provider socket and
// timings its bounds. Returns: the link; its caller runs KeepAlive.
func New(conn *websocket.Conn, timings Timings) *Link {
	link := &Link{conn: conn, timings: timings.withDefaults(), seen: time.Now()}
	answerPing := conn.PingHandler()
	conn.SetPingHandler(func(data string) error {
		link.alive(false)
		return answerPing(data)
	})
	conn.SetPongHandler(func(data string) error {
		if data == closePing {
			link.mu.Lock()
			link.closed = time.Now()
			link.mu.Unlock()
		}
		link.alive(true)
		return nil
	})
	return link
}

// alive records a sign of life and extends the read deadline. Parameters: pong tells that
// it is the answer to a ping. Returns: none.
func (l *Link) alive(pong bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = time.Now()
	l.answers = l.answers || pong
	l.extend()
}

// extend sets the read deadline: one silence from now, but never past the end of a
// drain. The caller holds l.mu.
func (l *Link) extend() {
	silence := l.timings.Silence
	if !l.answers {
		silence = max(silence, l.timings.Unproven)
	}
	deadline := time.Now().Add(silence)
	if !l.limit.IsZero() && l.limit.Before(deadline) {
		deadline = l.limit
	}
	// A failure means that the connection is closed, which the next read reports.
	_ = l.conn.SetReadDeadline(deadline)
}

// Read returns the next data frame. The silence is measured from this call, so a slow
// consumer of the previous frame is not mistaken for a dead provider. It takes no
// parameters.
func (l *Link) Read() (int, []byte, error) {
	l.mu.Lock()
	l.extend()
	l.mu.Unlock()
	kind, message, err := l.conn.ReadMessage()
	if err != nil {
		return 0, nil, errors.Wrap(err, "read provider frame")
	}
	l.alive(false)
	return kind, message, nil
}

// Drain bounds the remaining reads. Parameters: wait is the time from now. Returns:
// none.
func (l *Link) Drain(wait time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.limit = time.Now().Add(wait)
	l.extend()
}

// KeepAlive pings the provider until done is closed. Parameters: done ends it. Returns:
// none; a failed ping needs no handling, because the read deadline reports the loss.
func (l *Link) KeepAlive(done <-chan struct{}) {
	ticker := time.NewTicker(l.timings.Ping)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			_ = l.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(pingTimeout))
		}
	}
}

// ProveClose asks the provider to confirm that it has read everything written so far,
// of which the last event of the session is the end. It takes no parameters.
func (l *Link) ProveClose() {
	_ = l.conn.WriteControl(websocket.PingMessage, []byte(closePing), time.Now().Add(pingTimeout))
}

// CloseRead returns when the provider proved to have read the last event, or zero. It
// takes no parameters.
func (l *Link) CloseRead() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// MissedSince returns the instant from which provider events may have been missed.
// Parameters: err ended the reads. Returns: now after a connection that was closed, which
// follows everything the provider sent, and once the provider has read the last event,
// after which it starts no work; otherwise the last sign of life.
func (l *Link) MissedSince(err error) time.Time {
	var closed *websocket.CloseError
	l.mu.Lock()
	defer l.mu.Unlock()
	if errors.As(err, &closed) || !l.closed.IsZero() {
		return time.Now()
	}
	return l.seen
}

// Lost reports whether the connection was given up for its silence. Parameters: err ended
// the reads. Returns: false for a connection that was closed or reset.
func Lost(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}
