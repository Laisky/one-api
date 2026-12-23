package openai

import (
	"context"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/providerlink"
)

const (
	// realtimeCallGoneStrikes consecutive "no such call" answers mean that a call ended;
	// a hang-up request then proves it.
	realtimeCallGoneStrikes = 3
	// realtimeCallHangupTimeout bounds one hang-up request.
	realtimeCallHangupTimeout = 10 * time.Second
)

// RealtimeCallTimings bounds the monitoring of a call.
type RealtimeCallTimings struct {
	// BackoffMin and BackoffMax bound the delay between failed attempts.
	BackoffMin, BackoffMax time.Duration
	// SettleIn is how long a new call may take to accept the gateway's connection, and
	// Patience how long an observed one may stay unobserved. The call is then ended.
	SettleIn, Patience time.Duration
	// Drain is how long the provider may take to report the final usage of a call that the
	// gateway ends, before and again after the hang-up.
	Drain time.Duration
	// Link bounds the silence of one connection.
	Link providerlink.Timings
}

// DefaultRealtimeCallTimings returns the production bounds. It takes no parameters.
func DefaultRealtimeCallTimings() RealtimeCallTimings {
	return RealtimeCallTimings{BackoffMin: 250 * time.Millisecond, BackoffMax: 5 * time.Second, SettleIn: 10 * time.Second,
		Patience: time.Minute, Drain: 2 * time.Second, Link: providerlink.DefaultTimings()}
}

// RealtimeCallControl is the gateway's accounting of one call. Every method is safe for
// concurrent use.
type RealtimeCallControl interface {
	// Attached marks the start of an observed period.
	Attached()
	// Detached marks its end. Parameters: since is the instant from which events may have
	// been missed.
	Detached(since time.Time)
	// Probe returns the event that asks for the state of the session, or nil when the
	// answer to an earlier one is still due.
	Probe() []byte
	// Observe meters one provider event. Returns: whether the event states the session,
	// which proves that the provider serves this connection, and an event to send, or nil.
	Observe(message []byte) (bool, []byte)
	// Busy reports whether the provider still owes final usage.
	Busy() bool
	// Stopping is closed when the gateway wants the call to end.
	Stopping() <-chan struct{}
	// Unobservable ends a call that the gateway can no longer observe.
	Unobservable()
	// Expiry is the latest instant at which the provider lets the call run.
	Expiry() time.Time
}

// RealtimeCallEnd tells how a monitored call ended.
type RealtimeCallEnd struct {
	// At is the latest instant at which the call can have been running. It is zero when
	// the call may still run, because monitoring was cancelled or nobody could join it.
	At time.Time
	// Orderly means that the gateway received everything that the provider had to say.
	Orderly bool
}

// RealtimeCallRun describes one call to monitor.
type RealtimeCallRun struct {
	Target  *RealtimeCallTarget
	CallID  string
	Control RealtimeCallControl
	Timings RealtimeCallTimings
	// Known marks a call that was observed before, by this or another instance, so an
	// unknown call ID means that it ended.
	Known bool
	// Unjoined marks a call that nobody can join unless the gateway observes it first. If
	// it can be neither observed nor ended, monitoring gives up.
	Unjoined bool
}

// RunRealtimeCall observes and controls a call through a server-side WebSocket until the
// call ends, and ends it when the gateway wants that or can no longer observe it. Closing
// the connection alone never ends a call. Parameters: ctx is cancelled when this instance
// must leave the call to another one, lg logs and run describes the call. Returns: the
// end, from which the caller settles.
func RunRealtimeCall(ctx context.Context, lg glog.Logger, run RealtimeCallRun) RealtimeCallEnd {
	now := time.Now()
	s := &realtimeCallSideband{RealtimeCallRun: run, lg: lg, blindSince: now, limit: run.Timings.SettleIn}
	if run.Known {
		s.limit = run.Timings.Patience
	}
	return s.run(ctx)
}

// realtimeCallSideband is the state of one monitored call.
type realtimeCallSideband struct {
	RealtimeCallRun
	lg glog.Logger
	// blindSince is the start of the current unobserved period, zero while observed, and
	// limit its longest duration.
	blindSince time.Time
	limit      time.Duration
	// endedAt is when the call seems to have ended: the provider closed the connection
	// normally and at once no longer served the call, or stopped knowing it later. strikes
	// counts such answers and orderly means that the last connection was closed normally.
	endedAt time.Time
	strikes int
	orderly bool
	// hangups counts failed attempts to end the call.
	hangups int
}

// run connects, meters and reconnects until the call has ended. Parameters: ctx stops
// monitoring. Returns: the end.
func (s *realtimeCallSideband) run(ctx context.Context) RealtimeCallEnd {
	backoff := s.Timings.BackoffMin
	for {
		if ctx.Err() != nil {
			return RealtimeCallEnd{}
		}
		if expiry := s.Control.Expiry(); time.Now().After(expiry) {
			s.lg.Warn("realtime call passed its longest duration unconfirmed")
			return s.end(expiry)
		}
		if s.finished() {
			ended := s.hangup(ctx)
			if ended {
				return s.end(time.Now())
			}
			if s.hangups++; s.Unjoined && !s.Known && s.hangups >= realtimeCallGoneStrikes {
				return RealtimeCallEnd{}
			}
		}
		dialled := time.Now()
		conn, status := s.attach(ctx)
		if conn == nil {
			s.missing(status, dialled)
		} else {
			connected := time.Now()
			end, done := s.serve(ctx, conn)
			_ = conn.Close()
			if done {
				return end
			}
			if time.Since(connected) > s.Timings.BackoffMax {
				// A connection that worked is replaced at once.
				backoff = s.Timings.BackoffMin
				continue
			}
		}
		if s.finished() && s.hangups == 0 {
			continue
		}
		if !s.pause(ctx, backoff) {
			return RealtimeCallEnd{}
		}
		backoff = min(backoff*2, s.Timings.BackoffMax)
	}
}

// end describes a call that is over. Parameters: at is the latest possible end when
// nothing earlier is known.
func (s *realtimeCallSideband) end(at time.Time) RealtimeCallEnd {
	if !s.endedAt.IsZero() && s.endedAt.Before(at) {
		at = s.endedAt
	}
	return RealtimeCallEnd{At: at, Orderly: s.orderly}
}

// finished reports whether the call must be ended now: the gateway wants it, the provider
// seems to have ended it, or it was unobserved for too long. It takes no parameters.
func (s *realtimeCallSideband) finished() bool {
	if s.strikes >= realtimeCallGoneStrikes || (s.strikes > 0 && s.orderly) {
		return true
	}
	if !s.blindSince.IsZero() && time.Since(s.blindSince) >= s.limit {
		s.Control.Unobservable()
	}
	return realtimeCallStopping(s.Control)
}

// realtimeCallStopping reports whether the gateway wants a call to end. Parameters:
// control is the call's.
func realtimeCallStopping(control RealtimeCallControl) bool {
	select {
	case <-control.Stopping():
		return true
	default:
		return false
	}
}

// missing records a refused connection. A call that was observed before and is now unknown
// has ended. OpenAI breaks the connection of an ended call without a close frame and may
// take seconds to answer that it does not know the call, while it accepts a connection to a
// running one at once: the call was therefore over when the attempt began. Parameters:
// status is the provider's answer, zero without one, and dialled the start of the attempt.
// Returns: none.
func (s *realtimeCallSideband) missing(status int, dialled time.Time) {
	gone := status == http.StatusNotFound || status == http.StatusGone || (s.orderly && status >= http.StatusBadRequest && status < http.StatusInternalServerError)
	if !gone || !s.Known {
		// Without a clear answer the call may have gone on after its connection was closed.
		s.endedAt = time.Time{}
		return
	}
	s.strikes++
	if s.endedAt.IsZero() {
		s.endedAt = dialled
	}
}

// pause waits between two attempts. Parameters: ctx ends monitoring and wait is the delay,
// which also ends when the gateway wants the call to end for the first time. Returns:
// false when ctx ended.
func (s *realtimeCallSideband) pause(ctx context.Context, wait time.Duration) bool {
	stopping := s.Control.Stopping()
	if realtimeCallStopping(s.Control) {
		stopping = nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-stopping:
	case <-timer.C:
	}
	return true
}

// hangup ends the call. Parameters: ctx bounds the request. Returns: whether the provider
// confirmed that the call no longer runs, which an unknown call proves as well.
func (s *realtimeCallSideband) hangup(ctx context.Context) bool {
	callCtx, cancel := context.WithTimeout(ctx, realtimeCallHangupTimeout)
	defer cancel()
	resp, err := s.Target.Control(callCtx, s.CallID, "hangup", nil)
	if err != nil {
		s.lg.Warn("realtime call hang-up failed", zap.String("error", err.Error()))
		return false
	}
	_ = resp.Body.Close()
	if resp.StatusCode < http.StatusMultipleChoices || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return true
	}
	s.lg.Warn("realtime call hang-up was refused", zap.Int("status", resp.StatusCode))
	return false
}

// attach connects to the call. Parameters: ctx bounds the dial. Returns: the connection, or
// nil and the provider's handshake status, zero without one.
func (s *realtimeCallSideband) attach(ctx context.Context) (*websocket.Conn, int) {
	dialURL, err := s.Target.SidebandURL(s.CallID)
	if err != nil {
		s.lg.Warn("realtime call URL is invalid", zap.String("error", err.Error()))
		return nil, 0
	}
	conn, failure := dialProviderWebSocket(ctx, s.lg, "realtime call", dialURL, s.Target.header())
	if failure != nil {
		s.lg.Debug("realtime call connection failed", zap.Int("status", failure.StatusCode), zap.String("error", failure.Message))
		if !failure.FromUpstream {
			return nil, 0
		}
		return nil, failure.StatusCode
	}
	conn.SetReadLimit(liveMessageReadLimit)
	return conn, 0
}

// serve meters one connection and ends the call when the gateway wants that. Parameters:
// ctx stops monitoring and conn is the open socket. Returns: the end of the call and true,
// or false when the connection ended while the call may go on.
func (s *realtimeCallSideband) serve(ctx context.Context, conn *websocket.Conn) (RealtimeCallEnd, bool) {
	done := make(chan struct{})
	defer close(done)
	link := providerlink.New(conn, s.Target.LinkTimings(s.Timings.Link))
	frames, failed := followProvider(link, done)
	send := func(event []byte) {
		if event == nil {
			return
		}
		if err := writeFrame(conn, websocket.TextMessage, event); err != nil {
			// The same connection then also fails to be read.
			s.lg.Debug("realtime call event was not sent", zap.String("error", err.Error()))
		}
	}
	send(s.Control.Probe())

	var (
		confirmed bool
		// draining is set while the last response is awaited before the hang-up, and
		// hanging while a hang-up request is on its way.
		draining  bool
		hanging   bool
		hungUpAt  time.Time
		hung      = make(chan bool, 1)
		stopping  = s.Control.Stopping()
		hangTimer <-chan time.Time
		lastWords <-chan time.Time
		blind     <-chan time.Time
	)
	if !s.blindSince.IsZero() {
		blind = time.After(max(s.limit-time.Since(s.blindSince), 0))
	}
	hangup := func() {
		draining, hanging, hangTimer = false, true, nil
		go func() { hung <- s.hangup(ctx) }()
	}
	for {
		select {
		case <-ctx.Done():
			s.Control.Detached(time.Now())
			return RealtimeCallEnd{}, true
		case err := <-failed:
			s.lg.Debug("realtime call connection ended", zap.String("error", err.Error()))
			since := link.MissedSince(err)
			if hanging && <-hung {
				// The hang-up closed the connection before it was answered.
				hungUpAt = time.Now()
			}
			return s.disconnected(confirmed, normalRealtimeClose(err), since, hungUpAt)
		case message := <-frames:
			stated, event := s.Control.Observe(message)
			if stated && !confirmed {
				confirmed, blind = true, nil
				s.Known, s.blindSince, s.endedAt, s.strikes, s.orderly = true, time.Time{}, time.Time{}, 0, false
				s.Control.Attached()
			}
			send(event)
			if draining && !s.Control.Busy() {
				hangup()
			}
		case <-blind:
			blind = nil
			s.Control.Unobservable()
		case <-stopping:
			stopping = nil
			if ctx.Err() != nil {
				continue
			}
			if s.Control.Busy() {
				send([]byte(`{"type":"response.cancel"}`))
				draining, hangTimer = true, time.After(s.Timings.Drain)
			} else {
				hangup()
			}
		case <-hangTimer:
			hangup()
		case ended := <-hung:
			hanging = false
			if !ended {
				hangTimer = time.After(s.Timings.BackoffMax)
				continue
			}
			hungUpAt = time.Now()
			lastWords = time.After(s.Timings.Drain)
		case <-lastWords:
			return RealtimeCallEnd{At: hungUpAt, Orderly: confirmed}, true
		}
	}
}

// disconnected records the end of a connection. Parameters: confirmed reports that the
// provider served it, normal that it was closed normally, so that everything sent before
// was received, since is the instant from which events may have been missed and hungUpAt
// when the call was hung up, zero if it was not. Returns: those of serve.
func (s *realtimeCallSideband) disconnected(confirmed, normal bool, since, hungUpAt time.Time) (RealtimeCallEnd, bool) {
	hungUp := !hungUpAt.IsZero()
	if hungUp && confirmed && normal {
		return RealtimeCallEnd{At: since, Orderly: true}, true
	}
	if confirmed {
		s.Control.Detached(since)
		s.blindSince, s.limit = since, s.Timings.Patience
		if s.orderly = normal; normal {
			s.endedAt = since
		}
	} else if s.orderly {
		// The provider accepts connections to a call that has ended, but serves none.
		s.strikes++
	}
	return RealtimeCallEnd{At: hungUpAt}, hungUp
}

// normalRealtimeClose reports whether the provider closed a connection because the call is
// over, and not because of a restart or a fault. Parameters: err ended the connection.
func normalRealtimeClose(err error) bool {
	var closed *websocket.CloseError
	return errors.As(err, &closed) && (closed.Code == websocket.CloseNormalClosure || closed.Code == websocket.CloseNoStatusReceived)
}
