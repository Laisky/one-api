package openai

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveTransportPair returns the two ends of a loopback WebSocket, so that a test can stall
// or close one direction. Parameters: t owns both ends. Returns: the dialed and the
// accepted end.
func liveTransportPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- conn
	}))
	t.Cleanup(server.Close)
	dialed, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	_ = response.Body.Close()
	t.Cleanup(func() { _ = dialed.Close() })
	select {
	case peer := <-accepted:
		t.Cleanup(func() { _ = peer.Close() })
		return dialed, peer
	case <-time.After(10 * time.Second):
		t.Fatal("the loopback WebSocket was not accepted")
		return nil, nil
	}
}

// pumpControl is a LiveControl that only meters and stops.
type pumpControl struct {
	mu       sync.Mutex
	ledger   *realtime.OpenAILiveLedger
	reason   *LiveStop
	once     sync.Once
	stopping chan struct{}
}

// Observe meters a provider frame.
func (c *pumpControl) Observe(message []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	progress, err := c.ledger.Observe(message)
	return err == nil && progress.Closed
}

// Stop ends the session once.
func (c *pumpControl) Stop(reason *LiveStop) {
	c.once.Do(func() { c.reason = reason; close(c.stopping) })
}

// Stopping is closed by the first Stop.
func (c *pumpControl) Stopping() <-chan struct{} { return c.stopping }

// StopReason returns the reason of the first Stop.
func (c *pumpControl) StopReason() *LiveStop {
	select {
	case <-c.stopping:
		return c.reason
	default:
		return nil
	}
}

// Attached, Detached and Expiry have no effect on the relay.
func (c *pumpControl) Attached() {}

// Detached is documented on Attached.
func (c *pumpControl) Detached(time.Time) {}

// Expiry is documented on Attached.
func (c *pumpControl) Expiry() time.Time { return time.Time{} }

// transportTestPump returns a relay between two loopback sockets. Parameters: t owns them.
// Returns: the relay, its control and the ends of the caller and of the provider.
func transportTestPump(t *testing.T) (pump *livePump, control *pumpControl, caller, provider *websocket.Conn) {
	t.Helper()
	caller, client := liveTransportPair(t)
	upstream, provider := liveTransportPair(t)
	control = &pumpControl{ledger: realtime.NewOpenAILiveLedger(), stopping: make(chan struct{})}
	pump = &livePump{lg: glog.Shared, client: client, upstream: upstream, policy: testLivePolicy(nil), control: control,
		upstreamDone: make(chan struct{}), link: providerlink.New(upstream, providerlink.Timings{})}
	return pump, control, caller, provider
}

// within fails the test when done is not closed in time.
func within(t *testing.T, wait time.Duration, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal(what)
	}
}

// nextFrame reads one frame in the background. Parameters: conn is the reading end.
// Returns: the channel that receives it.
func nextFrame(conn *websocket.Conn) <-chan string {
	frames := make(chan string, 1)
	go func() {
		if _, frame, err := conn.ReadMessage(); err == nil {
			frames <- string(frame)
		}
	}()
	return frames
}

// requireOnlyClose checks that a stopped relay forwards nothing but its own close event,
// although the caller cannot be told the reason yet. Parameters: pump and control are the
// relay whose clientMu the test holds, release sends the caller's event and frames is what
// the provider receives. Returns: none; clientMu is free afterwards.
func requireOnlyClose(t *testing.T, pump *livePump, control *pumpControl, frames <-chan string, release func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); pump.awaitStop() }()
	control.Stop(&LiveStop{Code: "insufficient_quota", Message: "no quota"})
	release()
	select {
	case frame := <-frames:
		pump.clientMu.Unlock()
		t.Fatalf("a caller event followed the stop: %s", frame)
	case <-time.After(200 * time.Millisecond):
	}
	pump.clientMu.Unlock()
	select {
	case frame := <-frames:
		require.JSONEq(t, `{"type":"session.close"}`, frame)
	case <-time.After(10 * time.Second):
		t.Fatal("the provider got no session.close")
	}
	within(t, 10*time.Second, done, "the stop did not complete")
}

// TestLiveStartWriteCannotHangOnNonReadingProvider checks that a provider which does not
// read cannot block the first frame for longer than one write bound.
func TestLiveStartWriteCannotHangOnNonReadingProvider(t *testing.T) {
	t.Parallel()
	upstream, peer := liveTransportPair(t)
	require.NoError(t, upstream.NetConn().(*net.TCPConn).SetWriteBuffer(1024))
	require.NoError(t, peer.NetConn().(*net.TCPConn).SetReadBuffer(1024))
	raw := []byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","instructions":"` + strings.Repeat("x", 900*1024) + `"}}`)
	require.Less(t, len(raw), liveStartReadLimit)
	start, err := ParseLiveSessionStart(raw)
	require.NoError(t, err)
	frame, err := start.Admit("gpt-live-1.2", testLivePolicy(nil))
	require.NoError(t, err)
	finished := make(chan error, 1)
	go func() { finished <- writeLiveProvider(upstream, frame) }()
	select {
	case err := <-finished:
		require.Error(t, err)
	case <-time.After(liveWriteTimeout + 10*time.Second):
		t.Fatal("the write did not return within its bound")
	}
}

// TestLiveStopPreventsNewClientWrites checks that no caller event reaches the provider
// after the stop, also while the caller cannot be told about it.
func TestLiveStopPreventsNewClientWrites(t *testing.T) {
	t.Parallel()
	pump, control, caller, provider := transportTestPump(t)
	reader := make(chan struct{})
	go func() { defer close(reader); pump.copyClient() }()
	pump.clientMu.Lock()
	requireOnlyClose(t, pump, control, nextFrame(provider), func() {
		require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	})
	_ = caller.Close()
	within(t, 10*time.Second, reader, "the caller's reader leaked")
}

// TestLiveStopRechecksAfterAdmission checks an event whose admission was still running
// when the session stopped.
func TestLiveStopRechecksAfterAdmission(t *testing.T) {
	t.Parallel()
	pump, control, caller, provider := transportTestPump(t)
	entered, admitted := make(chan struct{}), make(chan struct{})
	pump.policy = NewLiveSessionPolicy(func(request LiveBackendRequest) (LiveBackendGrant, error) {
		close(entered)
		<-admitted
		return LiveBackendGrant{Model: request.Model, MaxOutputTokens: 2048}, nil
	}, nil)
	reader := make(chan struct{})
	go func() { defer close(reader); pump.copyClient() }()
	require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)))
	within(t, 10*time.Second, entered, "the admission did not start")
	pump.clientMu.Lock()
	requireOnlyClose(t, pump, control, nextFrame(provider), func() { close(admitted) })
	_ = caller.Close()
	within(t, 10*time.Second, reader, "the caller's reader leaked")
}

// TestLiveUpstreamWriteFailureStopsPump checks a provider connection that can only be read
// any more: the caller's events are lost, so the session ends.
func TestLiveUpstreamWriteFailureStopsPump(t *testing.T) {
	t.Parallel()
	pump, control, caller, _ := transportTestPump(t)
	require.NoError(t, pump.upstream.NetConn().(*net.TCPConn).CloseWrite())
	go pump.copyClient()
	require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	within(t, 10*time.Second, control.Stopping(), "a failed write must stop the session")
	require.Equal(t, providerLostCode, control.StopReason().Code)
}

// TestLiveWriteFailureRetainsFinalUsage checks that the final usage still counts when it
// arrives after the gateway could no longer write.
func TestLiveWriteFailureRetainsFinalUsage(t *testing.T) {
	t.Parallel()
	pump, control, caller, provider := transportTestPump(t)
	require.NoError(t, pump.upstream.NetConn().(*net.TCPConn).CloseWrite())
	finished := make(chan struct{})
	go func() { defer close(finished); pump.run() }()
	require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	within(t, 10*time.Second, control.Stopping(), "a failed write must stop the session")
	require.NoError(t, provider.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.closed","usage":{"seconds":15,"active_seconds":10,"paused_seconds":5}}`)))
	_ = provider.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = provider.Close()
	within(t, 10*time.Second, finished, "the relay must end with the provider's close")
	seconds, paused, ok := control.ledger.Snapshot()
	require.True(t, ok)
	require.True(t, control.ledger.Closed())
	require.Equal(t, 15.0, seconds)
	require.Equal(t, 5.0, paused)
}
