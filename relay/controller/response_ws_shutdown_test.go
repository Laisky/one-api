package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
)

// wsShutdownGrace is a grace period that a finished test never uses up.
const wsShutdownGrace = time.Minute

// wsShutdown is one socket that is open when the gateway starts to shut down.
type wsShutdown struct {
	t *testing.T
	// conn is the caller's socket and stop starts the shutdown.
	conn *websocket.Conn
	stop chan struct{}
	// send hands events to the provider, which writes them in order.
	send chan string
	// dials counts the provider's sockets and closed is closed with the first one.
	dials  atomic.Int64
	closed chan struct{}
	// upstream records the frames that reached the provider.
	upstream *wsScriptedUpstream
	finish   func(*hostedWSRun)
}

// openWSShutdown connects a caller to a provider that sends what the test hands it.
// Parameters: t owns the fixtures, grace is the time open turns have after the
// shutdown started, and stopped starts the shutdown before the caller connects.
// Returns: the open socket.
func openWSShutdown(t *testing.T, grace time.Duration, stopped bool) *wsShutdown {
	t.Helper()
	s := &wsShutdown{t: t, stop: make(chan struct{}), send: make(chan string, 64), closed: make(chan struct{}), upstream: &wsScriptedUpstream{}}
	s.upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade provider socket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		s.dials.Add(1)
		go func() {
			defer close(s.closed)
			for {
				_, payload, err := conn.ReadMessage()
				if err != nil {
					return
				}
				s.upstream.mu.Lock()
				s.upstream.frames = append(s.upstream.frames, string(payload))
				s.upstream.mu.Unlock()
			}
		}()
		for {
			select {
			case event := <-s.send:
				if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
					<-s.closed
					return
				}
			case <-s.closed:
				return
			}
		}
	}))
	t.Cleanup(s.upstream.server.Close)
	if stopped {
		close(s.stop)
	}
	s.conn, s.finish = openHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance,
		DrainLimit: time.Minute, DrainStop: s.stop, DrainGrace: grace}, s.upstream)
	return s
}

// create sends one uncapped turn and waits until it has reached the provider.
func (s *wsShutdown) create() {
	s.t.Helper()
	before := len(s.upstream.received())
	require.NoError(s.t, s.conn.WriteMessage(websocket.TextMessage, []byte(uncappedCreate)))
	require.Eventually(s.t, func() bool { return len(s.upstream.received()) == before+1 }, 5*time.Second, 5*time.Millisecond)
}

// events makes the provider send events and requires the caller to receive each of
// them unchanged. Parameters: events are the frames.
func (s *wsShutdown) events(events ...string) {
	s.t.Helper()
	for _, event := range events {
		s.send <- event
		require.JSONEq(s.t, event, s.read())
	}
}

// read returns the next frame of the caller's socket, which must arrive soon.
func (s *wsShutdown) read() string {
	s.t.Helper()
	require.NoError(s.t, s.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, payload, err := s.conn.ReadMessage()
	require.NoError(s.t, err)
	return string(payload)
}

// closesWithin requires that the gateway closes the caller's socket next, with the
// code that tells a client to reconnect. Parameters: limit is the longest wait.
func (s *wsShutdown) closesWithin(limit time.Duration) {
	s.t.Helper()
	require.NoError(s.t, s.conn.SetReadDeadline(time.Now().Add(limit)))
	_, payload, err := s.conn.ReadMessage()
	var closeErr *websocket.CloseError
	require.ErrorAs(s.t, err, &closeErr, "the gateway must close the socket within %s, got %q", limit, payload)
	require.Equal(s.t, websocket.CloseGoingAway, closeErr.Code)
	require.Equal(s.t, "gateway_restarting", closeErr.Text)
}

// settle waits for the handler. Returns: the outcome, once the provider's socket has
// been closed as well.
func (s *wsShutdown) settle() hostedWSRun {
	s.t.Helper()
	var run hostedWSRun
	s.finish(&run)
	require.Nil(s.t, run.Err)
	if s.dials.Load() > 0 {
		select {
		case <-s.closed:
		case <-time.After(5 * time.Second):
			s.t.Error("the provider's socket must be closed when the handler returns")
		}
	}
	return run
}

// requireRefusedCreate requires that event tells the caller to repeat its turn on a
// new connection. Parameters: event is the gateway's answer to a response.create.
func requireRefusedCreate(t *testing.T, event string) {
	t.Helper()
	var refusal struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(event), &refusal), event)
	require.Equal(t, "error", refusal.Type, event)
	require.Equal(t, http.StatusServiceUnavailable, refusal.Status, event)
	require.Equal(t, "server_error", refusal.Error.Type)
	require.Equal(t, "gateway_restarting", refusal.Error.Code)
	require.NotEmpty(t, refusal.Error.Message)
}

// TestResponseWebSocketShutdownIdle proves that a socket without an open turn is
// closed as soon as the shutdown starts, so that its client reconnects elsewhere,
// and that it costs the turns it has finished and nothing else.
func TestResponseWebSocketShutdownIdle(t *testing.T) {
	t.Run("never_used", func(t *testing.T) {
		s := openWSShutdown(t, wsShutdownGrace, false)
		require.Eventually(t, func() bool { return s.dials.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
		time.Sleep(50 * time.Millisecond)
		close(s.stop)
		s.closesWithin(2 * time.Second)
		run := s.settle()
		require.Zero(t, run.Charge, "no work was done for this socket")
		require.Empty(t, run.Frames)
	})
	t.Run("between_turns", func(t *testing.T) {
		s := openWSShutdown(t, wsShutdownGrace, false)
		s.create()
		s.events(append(receiptStarted("resp_1"), drainReceipt("resp_1"))...)
		close(s.stop)
		s.closesWithin(2 * time.Second)
		run := s.settle()
		require.Equal(t, receiptTurnCost, run.Charge)
		require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
	})
	t.Run("caller_leaves_without_a_turn", func(t *testing.T) {
		s := openWSShutdown(t, wsShutdownGrace, false)
		require.Eventually(t, func() bool { return s.dials.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
		leaveWithCloseFrame(t, s.conn)
		require.Zero(t, s.settle().Charge, "an unused socket costs nothing without a shutdown either")
	})
	t.Run("connects_during_the_shutdown", func(t *testing.T) {
		s := openWSShutdown(t, wsShutdownGrace, true)
		s.closesWithin(2 * time.Second)
		run := s.settle()
		require.Zero(t, run.Charge)
		require.Zero(t, s.dials.Load(), "no provider socket is needed for a caller who is sent away")
	})
}

// TestResponseWebSocketShutdownRunningTurn proves that a turn which runs when the
// shutdown starts is delivered to its last event and pays its exact receipt, that
// no other turn starts meanwhile, and that the socket closes right afterwards.
func TestResponseWebSocketShutdownRunningTurn(t *testing.T) {
	s := openWSShutdown(t, wsShutdownGrace, false)
	s.create()
	s.events(receiptStarted("resp_1")...)
	close(s.stop)
	time.Sleep(50 * time.Millisecond)

	for range 2 {
		require.NoError(t, s.conn.WriteMessage(websocket.TextMessage, []byte(uncappedCreate)))
		requireRefusedCreate(t, s.read())
	}
	s.events(`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":" and its end"}`)
	s.events(drainReceipt("resp_1"))
	s.closesWithin(2 * time.Second)

	run := s.settle()
	require.Len(t, run.Frames, 1, "a create that arrives during the shutdown must not reach the provider")
	require.Equal(t, receiptTurnCost, run.Charge)
	require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
}

// TestResponseWebSocketShutdownSeveralTurns proves that every turn dispatched before
// the shutdown is waited for, not only the one that is running.
func TestResponseWebSocketShutdownSeveralTurns(t *testing.T) {
	s := openWSShutdown(t, wsShutdownGrace, false)
	s.create()
	s.create()
	s.events(receiptStarted("resp_1")...)
	close(s.stop)
	s.events(drainReceipt("resp_1"))
	time.Sleep(50 * time.Millisecond)
	s.events(append(receiptStarted("resp_2"), drainReceipt("resp_2"))...)
	s.closesWithin(2 * time.Second)
	run := s.settle()
	require.Equal(t, 2*receiptTurnCost, run.Charge)
	require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
}

// TestResponseWebSocketShutdownUnfinishedTurn proves that a turn which does not end
// within the grace period is settled before the process ends: it costs the output that
// arrived and the reasoning that can be missing from it, and is labelled an estimate,
// for a caller who listens, one who has stopped reading and one who has left.
func TestResponseWebSocketShutdownUnfinishedTurn(t *testing.T) {
	const grace = 400 * time.Millisecond
	settle := func(t *testing.T, s *wsShutdown, begin time.Time) {
		run := s.settle()
		require.Less(t, time.Since(begin), grace+4*time.Second, "the socket must not use up the shutdown budget")
		require.GreaterOrEqual(t, run.Charge, unfinishedTurnFloor)
		require.Less(t, run.Charge, unfinishedTurnCeiling)
		require.Equal(t, true, run.Log.Metadata["billing_estimated"])
	}
	t.Run("caller_listens", func(t *testing.T) {
		s := openWSShutdown(t, grace, false)
		s.create()
		s.events(receiptStarted("resp_1")...)
		begin := time.Now()
		close(s.stop)
		s.closesWithin(3 * time.Second)
		require.GreaterOrEqual(t, time.Since(begin), grace, "the turn must have the whole grace period")
		settle(t, s, begin)
	})
	t.Run("caller_stopped_reading", func(t *testing.T) {
		s := openWSShutdown(t, grace, false)
		s.create()
		s.events(receiptStarted("resp_1")...)
		chunk := `{"type":"response.output_text.delta","item_id":"msg_1","delta":"` + strings.Repeat("a", 1<<20) + `"}`
		for range 24 {
			s.send <- chunk
		}
		time.Sleep(300 * time.Millisecond) // Let the unread output block the gateway's write.
		begin := time.Now()
		close(s.stop)
		run := s.settle()
		require.Less(t, time.Since(begin), grace+4*time.Second)
		require.GreaterOrEqual(t, run.Charge, int64(128_000*6))
		require.Equal(t, true, run.Log.Metadata["billing_estimated"])
	})
	t.Run("caller_left", func(t *testing.T) {
		s := openWSShutdown(t, grace, false)
		s.create()
		s.events(receiptStarted("resp_1")...)
		leaveWithCloseFrame(t, s.conn)
		begin := time.Now()
		close(s.stop)
		settle(t, s, begin)
	})
}

// TestResponseWebSocketShutdownAfterCallerLeft proves that the receipt of a turn
// whose caller has left is still collected when it arrives within the grace period.
func TestResponseWebSocketShutdownAfterCallerLeft(t *testing.T) {
	s := openWSShutdown(t, wsShutdownGrace, false)
	s.create()
	s.events(receiptStarted("resp_1")...)
	leaveWithCloseFrame(t, s.conn)
	close(s.stop)
	time.Sleep(100 * time.Millisecond)
	s.send <- drainReceipt("resp_1")
	run := s.settle()
	require.Equal(t, receiptTurnCost, run.Charge)
	require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
}

// TestResponseWebSocketShutdownRacesCreate proves that a create sent at the moment
// the shutdown starts is either refused without a charge or runs to its receipt,
// never dispatched and forgotten.
func TestResponseWebSocketShutdownRacesCreate(t *testing.T) {
	for index := range 12 {
		s := openWSShutdown(t, wsShutdownGrace, false)
		s.create()
		s.events(append(receiptStarted("resp_1"), drainReceipt("resp_1"))...)
		go func() {
			time.Sleep(time.Duration(index) * 100 * time.Microsecond)
			close(s.stop)
		}()
		// The socket may already be closed when the frame is written.
		_ = s.conn.WriteMessage(websocket.TextMessage, []byte(uncappedCreate))
		answered := make(chan struct{})
		go func() {
			defer close(answered)
			for range 400 {
				if len(s.upstream.received()) == 2 {
					s.send <- receiptStarted("resp_2")[0]
					s.send <- drainReceipt("resp_2")
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		terminal := 0
		for {
			require.NoError(t, s.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
			_, payload, err := s.conn.ReadMessage()
			if err != nil {
				require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "%v", err)
				break
			}
			if strings.Contains(string(payload), `"response.completed"`) {
				terminal++
			}
		}
		run := s.settle()
		<-answered
		require.Len(t, run.Frames, 1+terminal, "every dispatched turn is delivered to its end")
		require.Equal(t, int64(len(run.Frames))*receiptTurnCost, run.Charge)
	}
}

// TestResponseWSShutdownGrace proves that open turns leave a part of the configured
// shutdown budget to the settlement and the steps after it, however short it is.
func TestResponseWSShutdownGrace(t *testing.T) {
	previous := config.ShutdownTimeoutSec
	t.Cleanup(func() { config.ShutdownTimeoutSec = previous })
	for budget, want := range map[int]time.Duration{
		3600: 3570 * time.Second,
		360:  330 * time.Second,
		100:  90 * time.Second,
		30:   25 * time.Second,
		10:   5 * time.Second,
		4:    2 * time.Second,
		1:    500 * time.Millisecond,
	} {
		config.ShutdownTimeoutSec = budget
		require.Equal(t, want, responseWSShutdownGrace(), "budget of %d seconds", budget)
	}
}
