package controller

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/state"
)

// wsDrainSession is one socket whose caller leaves while turns are still open.
type wsDrainSession struct {
	// Creates are the caller's frames, sent back to back.
	Creates []string
	// Started are the provider's events before the caller leaves.
	Started []string
	// Leave ends the caller's side; it must return once the caller is gone.
	Leave func(t *testing.T, conn *websocket.Conn)
	// Late are the provider's events after the caller has left.
	Late []string
	// ProviderCloses makes the provider close the socket after Late.
	ProviderCloses bool
	// Limit bounds the drain, one minute when zero.
	Limit time.Duration
	// SlowCaller gives the caller a tiny receive buffer, so unread output soon blocks
	// the gateway's writes.
	SlowCaller bool
	// Shutdown makes the gateway start shutting down after the caller has left.
	Shutdown bool
	// Options selects the channel and caller; receiptModel with a large balance
	// when its Model is empty.
	Options hostedWSOptions
}

// limitWSDrain bounds the wait for turns whose caller has left until the test ends,
// for providers that never finish such a turn. Parameters: limit is the bound.
func limitWSDrain(t *testing.T, limit time.Duration) {
	t.Helper()
	previous := responseWSDrainLimit
	responseWSDrainLimit = limit
	t.Cleanup(func() { responseWSDrainLimit = previous })
}

// leaveWithCloseFrame closes politely and requires the gateway's answer at once,
// although the provider is still working. Parameters: t fails when it is late and
// conn is the caller's socket.
func leaveWithCloseFrame(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	begin := time.Now()
	require.NoError(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "stop"), time.Now().Add(time.Second)))
	_ = wsCloseReason(t, conn)
	require.Less(t, time.Since(begin), 2*time.Second, "the caller must not notice the drain")
	require.NoError(t, conn.Close())
}

// leaveAbruptly drops the connection without a close frame. Parameters: conn is
// the caller's socket.
func leaveAbruptly(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	require.NoError(t, conn.Close())
}

// runWSDrain plays session through the real handler. Parameters: t owns the
// fixtures. Returns: the outcome, after checking that the provider's socket stayed
// open until the late events and was closed afterwards.
func runWSDrain(t *testing.T, session wsDrainSession) hostedWSRun {
	t.Helper()
	if session.Options.Model == "" {
		session.Options.Model, session.Options.Balance = receiptModel, receiptWSBalance
	}
	left, providerClosed := make(chan struct{}), make(chan struct{})
	upstream := &wsScriptedUpstream{}
	upgrader := websocket.Upgrader{}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade provider socket: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		ready := make(chan struct{})
		go func() {
			defer close(providerClosed)
			for {
				_, payload, err := conn.ReadMessage()
				if err != nil {
					return
				}
				upstream.mu.Lock()
				upstream.frames = append(upstream.frames, string(payload))
				first := len(upstream.frames) == 1
				upstream.mu.Unlock()
				if first {
					close(ready)
				}
			}
		}()
		<-ready
		for _, event := range session.Started {
			if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
				break
			}
		}
		<-left
		for _, event := range session.Late {
			if conn.WriteMessage(websocket.TextMessage, []byte(event)) != nil {
				break // The gateway left too early; the charge shows it.
			}
		}
		if session.ProviderCloses {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second))
			return
		}
		<-providerClosed
	}))
	t.Cleanup(upstream.server.Close)

	stop := make(chan struct{})
	session.Options.DrainLimit, session.Options.DrainStop = session.Limit, stop
	if session.Limit == 0 {
		session.Options.DrainLimit = time.Minute
	}
	conn, finish := openHostedWS(t, session.Options, upstream)
	if session.SlowCaller {
		require.NoError(t, conn.UnderlyingConn().(*net.TCPConn).SetReadBuffer(4096))
	}

	for _, create := range session.Creates {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(create)))
	}
	session.Leave(t, conn)
	select {
	case <-providerClosed:
		if len(session.Late) > 0 {
			t.Error("the gateway hung up on the provider while a turn was open")
		}
	case <-time.After(100 * time.Millisecond):
	}
	close(left)
	if session.Shutdown {
		close(stop)
	}
	var run hostedWSRun
	finish(&run)
	select {
	case <-providerClosed:
	case <-time.After(5 * time.Second):
		t.Error("the provider socket must be closed when the handler returns")
	}
	return run
}

// drainReceipt is a terminal event of 1000 input and 100 output tokens at the
// default tier, which cost receiptTurnCost. Parameters: id is the response ID.
func drainReceipt(id string) string {
	return receiptTerminal(id, "completed", 1000, 100, `{"cached_tokens":0}`, `,"service_tier":"default"`)
}

// readThenLeave waits for count events before leaving. Parameters: count is the
// number of events and leave ends the caller's side. Returns: a Leave function.
func readThenLeave(count int, leave func(*testing.T, *websocket.Conn)) func(*testing.T, *websocket.Conn) {
	return func(t *testing.T, conn *websocket.Conn) {
		t.Helper()
		wsReadN(t, conn, count)
		leave(t, conn)
	}
}

// uncappedCreate is what Codex sends: a turn without max_output_tokens.
const uncappedCreate = `{"type":"response.create","model":"` + receiptModel + `","input":"hello"}`

// TestResponseWebSocketDrainChargesReceipt proves that a caller who hangs up
// during a turn pays the provider's exact receipt, however the connection ends,
// for every turn that was open.
func TestResponseWebSocketDrainChargesReceipt(t *testing.T) {
	started := receiptStarted("resp_1")
	for name, tc := range map[string]struct {
		session wsDrainSession
		charge  int64
	}{
		"close_frame": {charge: receiptTurnCost, session: wsDrainSession{Creates: []string{uncappedCreate}, Started: started,
			Leave: readThenLeave(len(started), leaveWithCloseFrame), Late: []string{drainReceipt("resp_1")}}},
		"abrupt_loss": {charge: receiptTurnCost, session: wsDrainSession{Creates: []string{uncappedCreate}, Started: started,
			Leave: readThenLeave(len(started), leaveAbruptly), Late: []string{drainReceipt("resp_1")}}},
		"before_the_response_starts": {charge: receiptTurnCost, session: wsDrainSession{Creates: []string{uncappedCreate},
			Leave: func(t *testing.T, conn *websocket.Conn) {
				time.Sleep(50 * time.Millisecond)
				leaveWithCloseFrame(t, conn)
			},
			Late: append(receiptStarted("resp_1"), drainReceipt("resp_1"))}},
		"two_open_turns": {charge: 2 * receiptTurnCost, session: wsDrainSession{Creates: []string{uncappedCreate, uncappedCreate}, Started: started,
			Leave: readThenLeave(len(started), func(t *testing.T, conn *websocket.Conn) {
				time.Sleep(50 * time.Millisecond)
				leaveWithCloseFrame(t, conn)
			}),
			Late: append(append([]string{drainReceipt("resp_1")}, receiptStarted("resp_2")...), drainReceipt("resp_2"))}},
		"refused_after_the_caller_left": {charge: receiptTurnCost, session: wsDrainSession{Creates: []string{uncappedCreate, uncappedCreate}, Started: started,
			Leave: readThenLeave(len(started), func(t *testing.T, conn *websocket.Conn) {
				time.Sleep(50 * time.Millisecond)
				leaveWithCloseFrame(t, conn)
			}),
			Late: []string{drainReceipt("resp_1"), `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"no"}}`}}},
		"hosted_tools_after_the_caller_left": {charge: receiptTurnCost + 5000, session: wsDrainSession{
			Creates: []string{hostedCreate(receiptModel, `[{"type":"web_search"}]`, "")}, Started: started,
			Leave: readThenLeave(len(started), leaveWithCloseFrame),
			Late: []string{`{"type":"response.output_item.done","output_index":0,"item":{"id":"ws_drain","type":"web_search_call","status":"completed","action":{"type":"search"}}}`,
				drainReceipt("resp_1")}}},
	} {
		t.Run(name, func(t *testing.T) {
			run := runWSDrain(t, tc.session)
			require.Nil(t, run.Err)
			require.Len(t, run.Frames, len(tc.session.Creates))
			require.Equal(t, tc.charge, run.Charge)
			require.NotNil(t, run.Log)
			require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
		})
	}
}

// TestResponseWebSocketDrainAfterStalledCaller proves that a caller who stops
// reading and then drops the connection, so that the gateway's write fails, still
// pays the exact receipt of the output it never read.
func TestResponseWebSocketDrainAfterStalledCaller(t *testing.T) {
	chunk := `{"type":"response.output_text.delta","item_id":"msg_1","delta":"` + strings.Repeat("a", 1<<19) + `"}`
	started := receiptStarted("resp_1")
	for range 24 {
		started = append(started, chunk)
	}
	run := runWSDrain(t, wsDrainSession{Creates: []string{uncappedCreate}, Started: started, Late: []string{drainReceipt("resp_1")}, SlowCaller: true,
		Leave: func(t *testing.T, conn *websocket.Conn) {
			wsReadN(t, conn, 1)
			time.Sleep(300 * time.Millisecond) // Let the unread output block the gateway's write.
			leaveAbruptly(t, conn)
		}})
	require.Nil(t, run.Err)
	require.Equal(t, receiptTurnCost, run.Charge)
	require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
}

// TestResponseWebSocketDrainAfterPolicyClose proves that refusing a later frame
// closes the caller's socket at once with its reason, and still collects the
// receipt of the turn that was already running.
func TestResponseWebSocketDrainAfterPolicyClose(t *testing.T) {
	started := receiptStarted("resp_1")
	for name, tc := range map[string]struct{ frame, reason string }{
		"denied_tool":  {hostedCreate(receiptModel, `[{"type":"future_paid_tool"}]`, ""), "tool_billing_not_supported"},
		"model_switch": {hostedCreate("gpt-4.1", `[]`, ""), "model_switch_denied"},
		"unpriced_tier": {hostedCreate(receiptModel, `[]`, `,"service_tier":"scale"`),
			"request_control_not_priced"},
	} {
		t.Run(name, func(t *testing.T) {
			run := runWSDrain(t, wsDrainSession{Creates: []string{uncappedCreate}, Started: started, Late: []string{drainReceipt("resp_1")},
				Leave: readThenLeave(len(started), func(t *testing.T, conn *websocket.Conn) {
					begin := time.Now()
					require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(tc.frame)))
					require.Equal(t, tc.reason, wsCloseReason(t, conn))
					require.Less(t, time.Since(begin), 2*time.Second)
				})})
			require.Len(t, run.Frames, 1, "the refused frame must not reach the provider")
			require.Equal(t, receiptTurnCost, run.Charge)
			require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
		})
	}
}

// unfinishedTurnFloor and unfinishedTurnCeiling enclose the charge of a short
// uncappedCreate turn that never reports usage: the default output limit at 6 quota
// a token, because the model may have reasoned unseen, and an input of one word. The
// model's own maximum would cost 128,000 * 6.
const (
	unfinishedTurnFloor   = int64(2048 * 6)
	unfinishedTurnCeiling = unfinishedTurnFloor + 1000
)

// TestResponseWebSocketDrainWithoutReceipt proves that a turn whose receipt never
// arrives costs the most output it can plausibly have used, the same amount
// whichever way the wait ends, on top of the turns that did report, and that a
// shutdown without a grace period ends the wait at once.
func TestResponseWebSocketDrainWithoutReceipt(t *testing.T) {
	started := receiptStarted("resp_1")
	failed := `{"type":"response.failed","response":{"id":"resp_1","object":"response","status":"failed","output":[],"usage":null}}`
	charges := map[string]int64{}
	for name, session := range map[string]wsDrainSession{
		"limit_expires":            {Limit: 200 * time.Millisecond},
		"provider_closes":          {ProviderCloses: true},
		"shutdown":                 {Shutdown: true},
		"terminal_without_receipt": {Late: []string{failed}},
	} {
		t.Run(name, func(t *testing.T) {
			session.Creates, session.Started = []string{uncappedCreate}, started
			session.Leave = readThenLeave(len(started), leaveWithCloseFrame)
			begin := time.Now()
			run := runWSDrain(t, session)
			require.Less(t, time.Since(begin), 8*time.Second, "the wait must end without the one-minute limit")
			require.Nil(t, run.Err)
			require.Equal(t, true, run.Log.Metadata["billing_estimated"])
			charges[name] = run.Charge
		})
	}
	require.Equal(t, 2048, config.DefaultMaxToken)
	require.GreaterOrEqual(t, charges["limit_expires"], unfinishedTurnFloor)
	require.Less(t, charges["limit_expires"], unfinishedTurnCeiling)
	for name, charge := range charges {
		require.Equal(t, charges["limit_expires"], charge, name)
	}

	t.Run("second_turn_only", func(t *testing.T) {
		run := runWSDrain(t, wsDrainSession{Creates: []string{uncappedCreate, uncappedCreate}, Started: started, Late: []string{drainReceipt("resp_1")},
			Limit: 500 * time.Millisecond, Leave: readThenLeave(len(started), leaveWithCloseFrame)})
		if len(run.Frames) == 1 {
			t.Skip("the caller left before the gateway read the second create")
		}
		// The streamed text belongs to the first turn, whose receipt covers it.
		streamed := int64(openai.CountTokenText("partial answer", receiptModel) * 6)
		require.Equal(t, receiptTurnCost+charges["limit_expires"]-streamed, run.Charge)
		require.Equal(t, true, run.Log.Metadata["billing_estimated"])
	})
}

// TestResponseWebSocketUnfinishedTurnFollowsControls proves that the estimate of an
// unfinished turn follows its request: a client limit bounds it, and without
// reasoning only the streamed text and the input are charged.
func TestResponseWebSocketUnfinishedTurnFollowsControls(t *testing.T) {
	create := func(name, fields string) string {
		return `{"type":"response.create","model":"` + name + `","input":"hello"` + fields + `}`
	}
	started := receiptStarted("resp_1")
	for name, tc := range map[string]struct {
		model, fields string
		least, below  int64
	}{
		"client_limit":  {receiptModel, `,"max_output_tokens":300`, 300 * 6, 300*6 + 200},
		"reasoning_off": {receiptModel, `,"reasoning":{"effort":"none"}`, 2 * 6, 200},
		// The hold the socket opened with stays charged, not 16,384 output tokens.
		"ordinary_model": {"gpt-4o", "", 2 * 5, 16384 * 5 / 4},
	} {
		t.Run(name, func(t *testing.T) {
			run := runWSDrain(t, wsDrainSession{Creates: []string{create(tc.model, tc.fields)}, Started: started, Limit: 200 * time.Millisecond,
				Options: hostedWSOptions{Model: tc.model, Balance: receiptWSBalance}, Leave: readThenLeave(len(started), leaveWithCloseFrame)})
			require.GreaterOrEqual(t, run.Charge, tc.least)
			require.Less(t, run.Charge, tc.below)
			requireEstimateLabels(t, *run.Log)
		})
	}
}

// TestResponseWebSocketDrainStoresResponse proves that a response finished after
// the caller left can still be continued and retrieved.
func TestResponseWebSocketDrainStoresResponse(t *testing.T) {
	store := enableStateForTest(t)
	started := receiptStarted("resp_drain_store")
	run := runWSDrain(t, wsDrainSession{Creates: []string{uncappedCreate}, Started: started, Late: []string{drainReceipt("resp_drain_store")},
		Leave: readThenLeave(len(started), leaveAbruptly)})
	require.Equal(t, receiptTurnCost, run.Charge)
	_, err := store.GetResponse(context.Background(), state.OwnerScope{UserID: fallbackUserID, TokenID: fallbackTokenID}, "resp_drain_store")
	require.NoError(t, err)
}

// TestResponseWebSocketDrainLeavesNothingBehind proves that finished drains release
// their goroutines and sockets, and that a caller who leaves between turns is not
// drained at all.
func TestResponseWebSocketDrainLeavesNothingBehind(t *testing.T) {
	started := receiptStarted("resp_1")
	baseline := 0
	for index := range 6 {
		t.Run(fmt.Sprintf("session_%d", index), func(t *testing.T) {
			run := runWSDrain(t, wsDrainSession{Creates: []string{uncappedCreate}, Started: started, Late: []string{drainReceipt("resp_1")},
				Leave: readThenLeave(len(started), leaveAbruptly)})
			require.Equal(t, receiptTurnCost, run.Charge)
		})
		if index == 0 {
			baseline = runtime.NumGoroutine()
		}
	}
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= baseline+2 }, 5*time.Second, 50*time.Millisecond,
		"goroutines must not grow with the number of drained sockets")

	t.Run("between_turns", func(t *testing.T) {
		begin := time.Now()
		run := runWSDrain(t, wsDrainSession{Creates: []string{uncappedCreate}, Started: append(started, drainReceipt("resp_1")),
			Leave: readThenLeave(len(started)+1, leaveWithCloseFrame)})
		require.Less(t, time.Since(begin), 5*time.Second)
		require.Equal(t, receiptTurnCost, run.Charge)
	})
}
