package openai

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveTransportPair returns two actual loopback WebSocket endpoints; each
// test can stall or close one half without involving any upstream provider.
func liveTransportPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
	}))
	t.Cleanup(server.Close)
	dialed, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dialed.Close() })
	select {
	case peer := <-accepted:
		t.Cleanup(func() { _ = peer.Close() })
		return dialed, peer
	case <-time.After(time.Second):
		t.Fatal("loopback WebSocket was not accepted")
		return nil, nil
	}
}

type transportTestFunding struct{}

func (transportTestFunding) Start(time.Time)                           {}
func (transportTestFunding) Observe(realtime.OpenAILiveProgress) error { return nil }
func (transportTestFunding) Tick(time.Time) error                      { return nil }
func (transportTestFunding) SetBackend(string, int64)                  {}

func transportTestPump(t *testing.T) (p *livePump, caller, provider *websocket.Conn) {
	t.Helper()
	caller, client := liveTransportPair(t)
	upstream, provider := liveTransportPair(t)
	p = &livePump{lg: glog.Shared, client: client, upstream: upstream,
		funding: transportTestFunding{}, admit: allowBackend, ledger: realtime.NewOpenAILiveLedger(),
		stop: make(chan struct{}), upstreamDone: make(chan struct{})}
	return p, caller, provider
}

func TestLiveStartWriteCannotHangOnNonReadingProvider(t *testing.T) {
	upstream, peer := liveTransportPair(t)
	// A large but gateway-admitted start frame and a constrained send buffer
	// exercise a real blocked kernel write. The peer never calls ReadMessage.
	require.NoError(t, upstream.NetConn().(*net.TCPConn).SetWriteBuffer(1024))
	require.NoError(t, peer.NetConn().(*net.TCPConn).SetReadBuffer(1024))
	raw := []byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","instructions":"` +
		strings.Repeat("x", 900*1024) + `"}}`)
	require.Less(t, len(raw), liveStartReadLimit)
	start, err := ParseLiveSessionStart(raw)
	require.NoError(t, err)
	frame, err := start.Admit("gpt-live-1.2", allowBackend)
	require.NoError(t, err)
	finished := make(chan error, 1)
	go func() { finished <- writeLiveUpstreamFrame(upstream, frame) }()
	select {
	case err := <-finished:
		require.Error(t, err, "a nonreading provider must not accept the full frame into the constrained socket")
	case <-time.After(liveWriteTimeout + 2*time.Second):
		_ = peer.Close()
		t.Fatal("initial session.start write did not return within its write bound")
	}
}

// TestLiveStopPreventsNewClientWrites proves the stop event is published
// before the gateway sends its error and close. Holding clientMu reproduces
// a stalled caller without racing the specific outbound provider write.
func TestLiveStopPreventsNewClientWrites(t *testing.T) {
	p, caller, provider := transportTestPump(t)
	clientDone := make(chan struct{})
	go func() { defer close(clientDone); p.copyClient() }()
	p.clientMu.Lock()
	locked := true
	defer func() {
		if locked {
			p.clientMu.Unlock()
		}
	}()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		p.terminate(&liveTermination{code: "insufficient_quota", message: "no quota"})
	}()
	select {
	case <-p.stop:
	case <-time.After(time.Second):
		t.Fatal("funding stop was not published")
	}
	frames := make(chan string, 1)
	go func() {
		_, frame, err := provider.ReadMessage()
		if err == nil {
			frames <- string(frame)
		}
	}()
	require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	select {
	case frame := <-frames:
		t.Fatalf("forwarded client event after stop: %s", frame)
	case <-time.After(200 * time.Millisecond):
	}
	p.clientMu.Unlock()
	locked = false
	select {
	case frame := <-frames:
		require.JSONEq(t, `{"type":"session.close"}`, frame)
	case <-time.After(time.Second):
		t.Fatal("provider never received graceful close after funding stop")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("termination did not complete")
	}
	_ = caller.Close()
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("client reader leaked")
	}
}

// TestLiveUpstreamWriteFailureStopsPump uses a half-closed TCP write side so
// provider writes remain possible; copyClient must publish the stop even
// though the upstream reader could otherwise keep waiting indefinitely.
func TestLiveUpstreamWriteFailureStopsPump(t *testing.T) {
	p, caller, _ := transportTestPump(t)
	require.NoError(t, p.upstream.NetConn().(*net.TCPConn).CloseWrite())
	clientDone := make(chan struct{})
	go func() { defer close(clientDone); p.copyClient() }()
	require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("client reader did not return after failed provider write")
	}
	select {
	case <-p.stop:
	default:
		t.Fatal("failed provider write exited client reader without stopping session")
	}
}

// TestLiveStopRechecksAfterAdmission demonstrates why checking stop immediately
// after ReadMessage is not sufficient: the delegated backend admission can
// still be in progress when the funding stop is published.
func TestLiveStopRechecksAfterAdmission(t *testing.T) {
	p, caller, provider := transportTestPump(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	p.admit = func(model string) (int, error) {
		close(entered)
		<-release
		return 2048, nil
	}
	clientDone := make(chan struct{})
	go func() { defer close(clientDone); p.copyClient() }()
	require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.update","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("provider policy did not enter delegated admission")
	}
	var released bool
	defer func() {
		if !released {
			close(release)
		}
	}()
	p.clientMu.Lock()
	locked := true
	defer func() {
		if locked {
			p.clientMu.Unlock()
		}
	}()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		p.terminate(&liveTermination{code: "insufficient_quota", message: "no quota"})
	}()
	select {
	case <-p.stop:
	case <-time.After(time.Second):
		t.Fatal("funding stop was not published")
	}
	frames := make(chan string, 1)
	go func() {
		_, frame, err := provider.ReadMessage()
		if err == nil {
			frames <- string(frame)
		}
	}()
	close(release)
	released = true
	select {
	case frame := <-frames:
		t.Fatalf("admitted client event crossed funding stop: %s", frame)
	case <-time.After(200 * time.Millisecond):
	}
	p.clientMu.Unlock()
	locked = false
	select {
	case frame := <-frames:
		require.JSONEq(t, `{"type":"session.close"}`, frame)
	case <-time.After(time.Second):
		t.Fatal("provider did not receive gateway-owned close")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("termination did not complete")
	}
	_ = caller.Close()
	select {
	case <-clientDone:
	case <-time.After(time.Second):
		t.Fatal("client reader leaked")
	}
}

func TestLiveWriteFailureRetainsFinalUsage(t *testing.T) {
	p, caller, provider := transportTestPump(t)
	require.NoError(t, p.upstream.NetConn().(*net.TCPConn).CloseWrite())
	finished := make(chan struct{})
	go func() { defer close(finished); p.run() }()
	require.NoError(t, caller.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create"}`)))
	select {
	case <-p.stop:
	case <-time.After(time.Second):
		t.Fatal("session did not stop following upstream write failure")
	}
	// The read side can still carry final usage even when no provider-bound
	// data writes succeed. The caller receives the final frame and closes.
	require.NoError(t, provider.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.closed","usage":{"seconds":15,"active_seconds":10,"paused_seconds":5}}`)))
	_ = provider.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = provider.Close()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("session failed to finish draining after provider close")
	}
	seconds, paused, ok := p.ledger.Snapshot()
	require.True(t, ok)
	require.True(t, p.ledger.Closed())
	require.Equal(t, 15.0, seconds)
	require.Equal(t, 5.0, paused)
}
