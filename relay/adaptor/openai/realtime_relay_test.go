package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

// fastRealtimeLink ends a silent provider connection after 300 ms.
var fastRealtimeLink = providerlink.Timings{Ping: 50 * time.Millisecond, Silence: 300 * time.Millisecond}

// failingConn is a network connection whose writes can be made to fail while its reads
// go on, as when only one direction of a connection breaks.
type failingConn struct {
	net.Conn
	broken atomic.Bool
}

// Write writes p, or fails without writing anything once the connection is broken.
func (c *failingConn) Write(p []byte) (int, error) {
	if c.broken.Load() {
		return 0, errors.New("broken pipe")
	}
	n, err := c.Conn.Write(p)
	return n, errors.WithStack(err)
}

// realtimeFailingPair is realtimeMeterPair whose dialed side can lose its writes.
// Parameters: t owns cleanup. Returns: the network connection and both sockets.
func realtimeFailingPair(t *testing.T) (*failingConn, *websocket.Conn, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil); err == nil {
			accepted <- conn
		}
	}))
	t.Cleanup(server.Close)
	var raw *failingConn
	dialer := websocket.Dialer{NetDialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		raw = &failingConn{Conn: conn}
		return raw, errors.WithStack(err)
	}}
	dialed, _, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	peer := <-accepted
	t.Cleanup(func() { _ = dialed.Close(); _ = peer.Close() })
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(20*time.Second)))
	return raw, dialed, peer
}

// requireRealtimeUsage waits for a finished pump. Parameters: t owns assertions and
// result delivers the usage. Returns: the usage.
func requireRealtimeUsage(t *testing.T, result <-chan *rmodel.Usage) *rmodel.Usage {
	t.Helper()
	select {
	case usage := <-result:
		return usage
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the realtime pump did not end")
		return nil
	}
}

// TestRealtimeFailedWriteIsNotARequest checks that a response.create which never left
// the gateway is not counted, while one that was written before is.
func TestRealtimeFailedWriteIsNotARequest(t *testing.T) {
	for written, name := range []string{"nothing_written", "one_written"} {
		t.Run(name, func(t *testing.T) {
			client, proxyClient := realtimeMeterPair(t)
			raw, proxyUpstream, upstream := realtimeFailingPair(t)
			result := make(chan *rmodel.Usage, 1)
			go func() {
				result <- controlledRealtimePump(proxyClient, proxyUpstream, nil, "gpt-realtime", "", false, RealtimeSessionControl{})
			}()
			create := []byte(`{"type":"response.create"}`)
			for range written {
				require.NoError(t, client.WriteMessage(websocket.TextMessage, create))
				_, _, err := upstream.ReadMessage()
				require.NoError(t, err)
			}
			raw.broken.Store(true)
			require.NoError(t, client.WriteMessage(websocket.TextMessage, create))
			usage := requireRealtimeUsage(t, result)
			require.Equal(t, realtime.Unsettled{Unacknowledged: written}, usage.Realtime.Unsettled())
		})
	}
}

// TestRealtimeEventIDIsPrivateToTheGateway checks the ID that the gateway gives to a
// response.create: the provider can name the event in its refusal, and the caller sees the
// error as if it had been sent unchanged, with the caller's own ID if there was one.
func TestRealtimeEventIDIsPrivateToTheGateway(t *testing.T) {
	client, proxyClient := realtimeMeterPair(t)
	proxyUpstream, upstream := realtimeMeterPair(t)
	result := make(chan *rmodel.Usage, 1)
	go func() {
		result <- controlledRealtimePump(proxyClient, proxyUpstream, nil, "gpt-realtime", "", false, RealtimeSessionControl{})
	}()
	for _, tc := range []struct{ sent, returned string }{
		{` {"type":"response.create","response":{"instructions":"hi"}}`, "null"},
		{`{"event_id":"mine","type":"response.create","response":{"instructions":"<hi>"}}`, `"mine"`},
	} {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(tc.sent)))
		_, message, err := upstream.ReadMessage()
		require.NoError(t, err)
		var received, sent map[string]any
		require.NoError(t, json.Unmarshal(message, &received))
		require.NoError(t, json.Unmarshal([]byte(tc.sent), &sent))
		id, _ := received["event_id"].(string)
		require.NotEmpty(t, id)
		require.NotEqual(t, "mine", id)
		delete(received, "event_id")
		delete(sent, "event_id")
		require.Equal(t, sent, received, "only the ID differs")
		require.NoError(t, upstream.WriteMessage(websocket.TextMessage, fmt.Appendf(nil, `{"type":"error","error":{"message":"%s","event_id":%q}}`, "no", id)))
		_, message, err = client.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, `{"type":"error","error":{"message":"no","event_id":`+tc.returned+`}}`, string(message))
	}
	require.NoError(t, client.Close())
	require.Zero(t, requireRealtimeUsage(t, result).Realtime.Unsettled())
}

// TestRealtimeDrainEndsWhenNothingIsOwed checks that a session does not wait out the drain
// for a provider that has answered everything: once it confirmed to have read all audio,
// or reported the cancelled response, the session is over.
func TestRealtimeDrainEndsWhenNothingIsOwed(t *testing.T) {
	for name, tc := range map[string]struct{ sent, answer string }{
		"speech_without_a_turn": {`{"type":"input_audio_buffer.append","audio":"AAAA"}`, ""},
		"cancelled_response": {`{"type":"response.create"}`,
			`{"type":"response.done","response":{"id":"r1","status":"cancelled","usage":{"input_tokens":5,"output_tokens":1}}}`},
	} {
		t.Run(name, func(t *testing.T) {
			client, proxyClient := realtimeMeterPair(t)
			proxyUpstream, upstream := realtimeMeterPair(t)
			result := make(chan *rmodel.Usage, 1)
			go func() {
				result <- controlledRealtimePump(proxyClient, proxyUpstream, nil, "gpt-realtime", "", false, RealtimeSessionControl{})
			}()
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(tc.sent)))
			_, _, err := upstream.ReadMessage()
			require.NoError(t, err)
			go func() {
				// Reading answers the gateway's ping; the cancel is answered with the usage.
				for {
					_, message, err := upstream.ReadMessage()
					if err != nil {
						return
					}
					if strings.Contains(string(message), "response.cancel") {
						_ = upstream.WriteMessage(websocket.TextMessage, []byte(tc.answer))
					}
				}
			}()
			left := time.Now()
			require.NoError(t, client.Close())
			require.Zero(t, requireRealtimeUsage(t, result).Realtime.Unsettled())
			require.Less(t, time.Since(left), realtimeDrainTime/2)
		})
	}
}

// TestRealtimeDrainIsBounded checks that a provider which stops reading and writing can
// hold a session whose caller left only for the short drain.
func TestRealtimeDrainIsBounded(t *testing.T) {
	client, proxyClient := realtimeMeterPair(t)
	proxyUpstream, upstream := realtimeMeterPair(t)
	result := make(chan *rmodel.Usage, 1)
	go func() {
		result <- controlledRealtimePump(proxyClient, proxyUpstream, nil, "gpt-realtime", "", false, RealtimeSessionControl{})
	}()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	_, _, err := upstream.ReadMessage()
	require.NoError(t, err)
	left := time.Now()
	require.NoError(t, client.Close())
	usage := requireRealtimeUsage(t, result)
	require.Equal(t, 1, usage.Realtime.Unacknowledged)
	require.GreaterOrEqual(t, time.Since(left), realtimeDrainTime)
	require.Less(t, time.Since(left), realtimeDrainTime+2*time.Second)
}

// TestRealtimeUnansweredRequestsAreBounded checks that the gateway ends a session whose
// provider leaves too many requests unanswered, without forwarding one more, and that it
// counts every forwarded one.
func TestRealtimeUnansweredRequestsAreBounded(t *testing.T) {
	client, proxyClient := realtimeMeterPair(t)
	proxyUpstream, upstream := realtimeMeterPair(t)
	for _, conn := range []*websocket.Conn{client, upstream} {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(30*time.Second)))
	}
	result := make(chan *rmodel.Usage, 1)
	go func() {
		result <- controlledRealtimePump(proxyClient, proxyUpstream, nil, "gpt-realtime", "", false, RealtimeSessionControl{})
	}()
	received := make(chan int, 1)
	go func() {
		count := 0
		for {
			_, message, err := upstream.ReadMessage()
			if err != nil {
				received <- count
				return
			}
			if strings.Contains(string(message), "response.create") {
				count++
			}
		}
	}()
	for range realtime.MaxPendingResponses + 1 {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	}
	_, message, err := client.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(message), realtimeCapacityCode)
	_, _, err = client.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.ClosePolicyViolation), "got %v", err)
	require.Equal(t, realtime.MaxPendingResponses, requireRealtimeUsage(t, result).Realtime.Unacknowledged)
	require.Equal(t, realtime.MaxPendingResponses, <-received)
}

// TestRealtimeBidirectionalPumpWatchesTheProvider checks the sessions without a receipt
// ledger: any event of a quiet provider keeps them alive even if it answers no ping, and
// a silent provider ends them soon with an open response.
func TestRealtimeBidirectionalPumpWatchesTheProvider(t *testing.T) {
	client, proxyClient := realtimeMeterPair(t)
	proxyUpstream, upstream := realtimeMeterPair(t)
	result := make(chan *rmodel.Usage, 1)
	go func() {
		result <- RealtimeBidirectionalPump(proxyClient, proxyUpstream, false, nil, "glm-realtime-flash", "", RealtimeSessionControl{Link: fastRealtimeLink})
	}()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	for range 6 {
		require.NoError(t, upstream.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat"}`)))
		_, message, err := client.ReadMessage()
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"heartbeat"}`, string(message))
		time.Sleep(100 * time.Millisecond)
	}
	silent := time.Now()
	_, message, err := client.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(message), providerLostCode)
	_, _, err = client.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseTryAgainLater), "got %v", err)
	require.Less(t, time.Since(silent), 2*time.Second)
	usage := requireRealtimeUsage(t, result)
	require.Nil(t, usage.Realtime)
	require.Equal(t, &realtime.Unsettled{Unacknowledged: 1}, usage.RealtimeUnsettled)
}

// TestRealtimeBidirectionalPumpStops checks that a gateway shutdown ends a session
// without a receipt ledger too, and that the caller is told.
func TestRealtimeBidirectionalPumpStops(t *testing.T) {
	client, proxyClient := realtimeMeterPair(t)
	proxyUpstream, upstream := realtimeMeterPair(t)
	stopping, result := make(chan struct{}), make(chan *rmodel.Usage, 1)
	go func() {
		result <- RealtimeBidirectionalPump(proxyClient, proxyUpstream, false, nil, "glm-realtime-flash", "", RealtimeSessionControl{Stopping: stopping})
	}()
	go func() {
		for {
			if _, _, err := upstream.ReadMessage(); err != nil {
				return
			}
		}
	}()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`)))
	close(stopping)
	_, message, err := client.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(message), realtimeShutdownCode)
	_, _, err = client.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseGoingAway), "got %v", err)
	require.Equal(t, &realtime.Unsettled{}, requireRealtimeUsage(t, result).RealtimeUnsettled)
}
