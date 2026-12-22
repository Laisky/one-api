package openai

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

// realtimeDrainTime bounds how long a session outlives its caller, or its gateway, to
// receive what the provider still owes about the responses it was asked for.
const realtimeDrainTime = 2 * time.Second

var (
	// errRealtimeCallerGone ends the provider direction because the caller can no longer
	// be written to; the provider itself may still be fine.
	errRealtimeCallerGone = errors.New("the caller of the realtime session is gone")
	// errRealtimeDrained ends the provider direction because nothing is owed any more.
	errRealtimeDrained = errors.New("the provider has nothing left to report")
)

// realtimeRelay carries the frames of one Realtime session in both directions and
// follows the responses it may be running.
type realtimeRelay struct {
	client, upstream *websocket.Conn
	writer           *realtimeClient
	link             *providerlink.Link
	lg               glog.Logger

	// tracker follows requested responses. It is nil for a session that is billed by the
	// audio it was sent, which needs no such evidence.
	tracker *realtime.ResponseTracker
	// observe meters one provider event before the caller receives it.
	observe func([]byte) error
	// forward guards, meters and writes the caller's frames until the caller leaves.
	forward func(admit realtimeAdmission) error

	// draining is set once the session is over for the caller and only final events are
	// awaited.
	draining atomic.Bool
}

// realtimeAdmission prepares one caller frame for the provider. Parameters: the frame.
// Returns: the frame to write, a function that takes its record back when the write
// fails, and the refusal: ErrInvalidUsage drops the frame, any other ends the session.
type realtimeAdmission func(frame []byte) ([]byte, func(), error)

// newRealtimeRelay prepares a session between two open connections. Parameters: client
// and upstream are the connections, lg logs, control bounds the provider's silence and
// tracker follows the responses, nil for none. Returns: the relay, whose observe and
// forward the caller sets before run.
func newRealtimeRelay(client, upstream *websocket.Conn, lg glog.Logger, control RealtimeSessionControl, tracker *realtime.ResponseTracker) *realtimeRelay {
	r := &realtimeRelay{client: client, upstream: upstream, lg: lg, tracker: tracker,
		writer: &realtimeClient{conn: client}, link: providerlink.New(upstream, control.Link)}
	if tracker != nil {
		r.writer.rewrite = tracker.Restore
	}
	answered := upstream.PongHandler()
	upstream.SetPongHandler(func(data string) error {
		if err := answered(data); err != nil {
			return errors.WithStack(err)
		}
		return r.drained()
	})
	return r
}

// run relays the session until one side ends it or stopping closes. The session then
// ends for the caller at once, while the provider gets a short time to report the
// responses that were requested. Parameters: stopping is the gateway's shutdown signal,
// nil for none. Returns: the responses without final usage.
func (r *realtimeRelay) run(stopping <-chan struct{}) realtime.Unsettled {
	ended := make(chan struct{})
	var pinging sync.WaitGroup
	pinging.Go(func() { r.link.KeepAlive(ended) })
	defer func() { close(ended); pinging.Wait() }()

	provider, caller, left := make(chan error, 1), make(chan error, 1), make(chan struct{})
	go func() {
		err := copyMeteredRealtimeUpstream(r.link, r.writer, r.record)
		if errors.Is(err, errRealtimeCallerGone) {
			// The provider goes on, so its reports are read until the drain ends them.
			r.writer.leave()
			close(left)
			err = copyMeteredRealtimeUpstream(r.link, r.writer, r.record)
		}
		provider <- err
	}()
	go func() { caller <- r.forward(r.admit) }()

	var callerErr, providerErr error
	callerEnded, providerEnded := false, false
	select {
	case providerErr = <-provider:
		providerEnded = true
	case callerErr = <-caller:
		callerEnded = true
	case <-left:
	case <-stopping:
		r.writer.sendError(realtimeShutdownCode, "the gateway is restarting; start a new Realtime session")
		r.writer.close(websocket.CloseGoingAway, realtimeShutdownCode)
	}
	// The caller's direction ends first, so that no request can follow. Closing both
	// sockets frees a direction that is stuck in a write.
	r.writer.leave()
	_ = r.client.Close()
	stuck := time.AfterFunc(realtimeDrainTime, func() { _ = r.upstream.Close() })
	defer stuck.Stop()
	if providerEnded {
		_ = r.upstream.Close()
	}
	if !callerEnded {
		callerErr = <-caller
	}
	r.logEnd("caller", callerErr)
	if !providerEnded {
		if r.tracker != nil && r.tracker.Doubtful() {
			r.drain()
			providerErr = <-provider
			providerEnded = true
		}
		r.relayClose(callerErr)
		_ = r.upstream.Close()
		if !providerEnded {
			providerErr = <-provider
		}
	}
	r.logEnd("provider", providerErr)
	if r.tracker == nil {
		return realtime.Unsettled{}
	}
	return r.tracker.Finish(realtime.SessionEnd{Orderly: providerLeft(providerErr), Proved: !r.link.CloseRead().IsZero()})
}

// drain asks the provider to stop what it runs and to confirm that it has read
// everything; the provider direction then ends by itself. It takes no parameters. A
// failed write needs no handling, because the same connection then fails to be read.
func (r *realtimeRelay) drain() {
	r.draining.Store(true)
	for _, event := range r.tracker.Cancels() {
		if r.upstream.WriteMessage(websocket.TextMessage, event) != nil {
			return
		}
	}
	r.link.ProveClose()
}

// drained reports the end of a drain: the provider confirmed to have read everything and
// owes no answer. It takes no parameters and returns errRealtimeDrained, or nil while the
// session or its drain goes on.
func (r *realtimeRelay) drained() error {
	if r.draining.Load() && !r.link.CloseRead().IsZero() && !r.tracker.Open() {
		return errors.WithStack(errRealtimeDrained)
	}
	return nil
}

// record meters and follows one provider event. Parameters: message is the event.
// Returns: the accounting error, or errRealtimeDrained when it was the last one awaited.
func (r *realtimeRelay) record(message []byte) error {
	err := r.observe(message)
	if r.tracker == nil {
		return err
	}
	r.tracker.ObserveServer(message)
	if errors.Is(err, realtime.ErrLedgerLimit) {
		return err
	}
	if end := r.drained(); end != nil {
		return end
	}
	return err
}

// admit follows one caller frame. Parameters: frame is about to be written. Returns: see
// realtimeAdmission.
func (r *realtimeRelay) admit(frame []byte) ([]byte, func(), error) {
	if r.tracker == nil {
		return frame, func() {}, nil
	}
	return r.tracker.ObserveClient(frame)
}

// relayClose repeats the caller's close frame to the provider. Parameters: err ended the
// caller's direction; without a close frame nothing is sent. Returns: none.
func (r *realtimeRelay) relayClose(err error) {
	var closed *websocket.CloseError
	if errors.As(err, &closed) && closed.Code != websocket.CloseAbnormalClosure {
		_ = r.upstream.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(closed.Code, closed.Text), time.Now().Add(time.Second))
	}
}

// logEnd records why one direction ended. Parameters: side names it and err is its end.
// Returns: none.
func (r *realtimeRelay) logEnd(side string, err error) {
	if err != nil && r.lg != nil {
		r.lg.Debug("realtime direction ended", zap.String("side", side), zap.Error(err))
	}
}

// providerLeft reports whether err is a close frame of the provider. A connection that
// ends without one was lost. Parameters: err ended the provider direction.
func providerLeft(err error) bool {
	var closed *websocket.CloseError
	return errors.As(err, &closed) && closed.Code != websocket.CloseAbnormalClosure
}
