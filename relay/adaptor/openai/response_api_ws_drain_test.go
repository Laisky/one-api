package openai

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	rmodel "github.com/Laisky/one-api/relay/model"
)

// TestResponseWSCallerWriteFailure proves that a failed write to the caller closes
// its socket, which ends the reader of its frames, and that later output is
// discarded instead of failing again.
func TestResponseWSCallerWriteFailure(t *testing.T) {
	conn, client := wsPair(t)

	caller := &responseWSCaller{conn: conn, ownership: &responseWSSessionOwnership{}}
	caller.deliver(websocket.TextMessage, []byte("first"))
	_, payload, err := client.ReadMessage()
	require.NoError(t, err)
	require.Equal(t, "first", string(payload))

	reader := make(chan error, 1)
	go func() {
		_, _, err := conn.ReadMessage()
		reader <- err
	}()
	require.NoError(t, conn.SetWriteDeadline(time.Now().Add(-time.Second)))
	caller.deliver(websocket.TextMessage, []byte("lost"))
	require.Error(t, caller.writeErr)
	require.True(t, caller.left.Load())
	select {
	case err := <-reader:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the caller's reader must end once a write has failed")
	}
	first := caller.writeErr
	caller.deliver(websocket.TextMessage, []byte("discarded"))
	require.Equal(t, first, caller.writeErr)
}

// wsPair returns both ends of an open loopback WebSocket. Parameters: t closes them.
func wsPair(t *testing.T) (server, client *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		accepted <- conn
	}))
	t.Cleanup(listener.Close)
	client, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(listener.URL, "http"), nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	server = <-accepted
	t.Cleanup(func() { _, _ = server.Close(), client.Close() })
	return server, client
}

// TestResponseAPIWebSocketDrainSupervise checks which condition ends a session and
// that a session without open turns never waits.
func TestResponseAPIWebSocketDrainSupervise(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	const soon = time.Millisecond
	for name, tc := range map[string]struct {
		drain            ResponseAPIWebSocketDrain
		turns            int
		client, upstream <-chan struct{}
		want             string
		// refusing is whether the session has stopped taking turns.
		refusing bool
	}{
		"caller left, nothing open":            {drain: ResponseAPIWebSocketDrain{Limit: time.Minute}, client: closed, want: responseWSDrainSettled},
		"caller left, nothing open, no limit":  {drain: ResponseAPIWebSocketDrain{}, client: closed, want: responseWSDrainSettled},
		"caller left, no limit":                {drain: ResponseAPIWebSocketDrain{}, turns: 1, client: closed, want: responseWSDrainDisabled},
		"caller left, limit":                   {drain: ResponseAPIWebSocketDrain{Limit: soon}, turns: 1, client: closed, want: responseWSDrainExpired},
		"provider closed":                      {drain: ResponseAPIWebSocketDrain{Limit: time.Minute}, turns: 1, upstream: closed, want: responseWSDrainUpstream},
		"stopping, nothing open":               {drain: ResponseAPIWebSocketDrain{Stop: closed, Grace: time.Minute}, want: responseWSDrainSettled, refusing: true},
		"stopping, no grace":                   {drain: ResponseAPIWebSocketDrain{Stop: closed}, turns: 1, want: responseWSDrainStopped, refusing: true},
		"stopping, grace over":                 {drain: ResponseAPIWebSocketDrain{Stop: closed, Grace: soon}, turns: 1, want: responseWSDrainStopped, refusing: true},
		"stopping, limit of a caller who left": {drain: ResponseAPIWebSocketDrain{Stop: closed, Grace: time.Minute, Limit: soon}, turns: 1, client: closed, want: responseWSDrainExpired, refusing: true},
		"stopping, grace of a caller who left": {drain: ResponseAPIWebSocketDrain{Stop: closed, Grace: soon, Limit: time.Minute}, turns: 1, client: closed, want: responseWSDrainStopped, refusing: true},
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := wsPair(t)
			caller := &responseWSCaller{conn: server, ownership: &responseWSSessionOwnership{}}
			receipts := &responseAPIWSUsageCollector{usage: &rmodel.Usage{}}
			for range tc.turns {
				receipts.open("default")
			}
			begin := time.Now()
			require.Equal(t, tc.want, tc.drain.supervise(caller, receipts, tc.client, tc.upstream))
			require.Less(t, time.Since(begin), 5*time.Second)
			require.Equal(t, tc.client != nil && tc.want != responseWSDrainUpstream, caller.left.Load(), "the caller's socket closes when its side has ended")
			require.Equal(t, tc.refusing, !receipts.forwarding())
		})
	}
}

// TestResponseWSCollectorInTransit proves that a session is not idle while a frame is
// being forwarded: a create that began before the gateway stopped may still open its
// turn, and the caller must receive the event that ended the last one.
func TestResponseWSCollectorInTransit(t *testing.T) {
	collector := &responseAPIWSUsageCollector{usage: &rmodel.Usage{}}
	idle := func(settled <-chan struct{}) bool {
		select {
		case <-settled:
			return true
		default:
			return false
		}
	}
	require.True(t, collector.forwarding(), "a create begins")
	collector.refuseTurns()
	settled := collector.settled()
	require.False(t, idle(settled))
	collector.open("default")
	collector.forwarded()
	require.False(t, idle(settled), "its turn is open now")

	require.False(t, collector.forwarding(), "the provider's event arrives, and no turn may begin")
	collector.collect([]byte(`{"type":"response.completed","response":{"id":"a","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
	require.False(t, idle(settled), "the event has not been delivered")
	collector.forwarded()
	require.True(t, idle(settled))
}

// TestResponseWSCallerGoAway proves that a caller of a stopping gateway receives
// everything that was sent to it, then the close code that makes clients reconnect,
// although it reads late and is still sending, and that a caller who does not answer
// is not waited for. The system discards output that is still under way when a socket
// with unread input is closed.
func TestResponseWSCallerGoAway(t *testing.T) {
	for name, tc := range map[string]struct{ reader, answers bool }{
		"read_by_the_proxy":    {reader: true, answers: true},
		"not_read_yet":         {answers: true},
		"silent":               {},
		"silent_with_a_reader": {reader: true},
	} {
		t.Run(name, func(t *testing.T) {
			server, client := wsPair(t)
			caller := &responseWSCaller{conn: server, ownership: &responseWSSessionOwnership{}}
			require.NoError(t, client.UnderlyingConn().(*net.TCPConn).SetReadBuffer(64<<10))
			lastEvent := strings.Repeat("x", 1<<19)
			caller.deliver(websocket.TextMessage, []byte(lastEvent))
			var clientDone chan struct{}
			if tc.reader {
				clientDone = make(chan struct{})
				go func() {
					defer close(clientDone)
					for {
						if _, _, err := server.ReadMessage(); err != nil {
							return
						}
					}
				}()
			}
			var frames []string
			var readErr error
			read := make(chan struct{})
			go func() {
				defer close(read)
				if !tc.answers {
					return
				}
				for range 2 {
					_ = client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`))
					time.Sleep(100 * time.Millisecond)
				}
				for readErr == nil {
					var payload []byte
					if _, payload, readErr = client.ReadMessage(); readErr == nil {
						frames = append(frames, string(payload))
					}
				}
			}()
			begin := time.Now()
			caller.goAway(clientDone)
			require.Less(t, time.Since(begin), 3*responseWSCloseWait)
			require.True(t, caller.left.Load())
			<-read
			if tc.answers {
				var closeErr *websocket.CloseError
				require.ErrorAs(t, readErr, &closeErr)
				require.Len(t, frames, 1)
				require.Equal(t, len(lastEvent), len(frames[0]))
				require.Equal(t, websocket.CloseGoingAway, closeErr.Code)
				require.Equal(t, responseWSStoppingCode, closeErr.Text)
			}
			caller.goAway(clientDone) // A second call changes nothing.
		})
	}
}

// TestResponseWSCollectorSettled proves when a socket has nothing left to wait for:
// after a receipt, a refusal or a finish without usage of every open turn, but not
// while one still runs.
func TestResponseWSCollectorSettled(t *testing.T) {
	const (
		started   = `{"type":"response.created","response":{"id":"%","status":"in_progress"}}`
		completed = `{"type":"response.completed","response":{"id":"%","status":"completed","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
		unmetered = `{"type":"response.failed","response":{"id":"%","status":"failed","usage":null}}`
		refused   = `{"type":"error","status":400,"error":{"message":"no"}}`
	)
	event := func(format, id string) string { return strings.ReplaceAll(format, "%", id) }
	for name, tc := range map[string]struct {
		turns   int
		events  []string
		settled bool
	}{
		"no turn":                  {0, nil, true},
		"dispatched":               {1, nil, false},
		"running":                  {1, []string{event(started, "a")}, false},
		"receipt":                  {1, []string{event(started, "a"), event(completed, "a")}, true},
		"receipt of one of two":    {2, []string{event(completed, "a")}, false},
		"receipts of both":         {2, []string{event(completed, "a"), event(started, "b"), event(completed, "b")}, true},
		"finished without usage":   {1, []string{event(started, "a"), event(unmetered, "a")}, true},
		"refused":                  {1, []string{refused}, true},
		"interrupted by an error":  {1, []string{event(started, "a"), refused}, false},
		"second one runs after it": {2, []string{event(unmetered, "a"), event(started, "b")}, false},
	} {
		for _, early := range []bool{false, true} {
			collector := &responseAPIWSUsageCollector{usage: &rmodel.Usage{}}
			for range tc.turns {
				collector.open("default")
			}
			var settled <-chan struct{}
			if early {
				settled = collector.settled()
			}
			for _, raw := range tc.events {
				collector.collect([]byte(raw))
			}
			if !early {
				settled = collector.settled()
			}
			select {
			case <-settled:
				require.True(t, tc.settled, "%s early=%v", name, early)
			default:
				require.False(t, tc.settled, "%s early=%v", name, early)
			}
		}
	}
}
