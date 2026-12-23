package providerlink

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// dialLink connects a link to a scripted provider. Parameters: t owns cleanup,
// timings bound the link and provider plays the other side. Returns: the link, which pings
// until the test ends.
func dialLink(t *testing.T, timings Timings, provider func(conn *websocket.Conn)) *Link {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		provider(conn)
	}))
	t.Cleanup(server.Close)
	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
	_ = response.Body.Close()
	link, done := New(conn, timings), make(chan struct{})
	go link.KeepAlive(done)
	t.Cleanup(func() { close(done); _ = conn.Close() })
	return link
}

// readAll answers pings until the peer leaves.
func readAll(conn *websocket.Conn) {
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

// TestLinkDrainEndsDespitePongs checks that a provider which answers pings, but never
// confirms the final usage, cannot extend the bounded wait for it.
func TestLinkDrainEndsDespitePongs(t *testing.T) {
	link := dialLink(t, Timings{Ping: 10 * time.Millisecond, Silence: time.Minute}, readAll)
	began := time.Now()
	link.Drain(150 * time.Millisecond)
	_, _, err := link.Read()
	require.Error(t, err)
	require.GreaterOrEqual(t, time.Since(began), 140*time.Millisecond)
	require.Less(t, time.Since(began), 5*time.Second)
}

// TestLinkMissedSince checks from when events may have been missed for each way in
// which a connection ends.
func TestLinkMissedSince(t *testing.T) {
	quiet := Timings{Ping: time.Minute, Silence: 300 * time.Millisecond}
	end := func(t *testing.T, link *Link) (time.Time, time.Time) {
		t.Helper()
		for {
			if _, _, err := link.Read(); err != nil {
				return link.MissedSince(err), time.Now()
			}
		}
	}
	t.Run("orderly end", func(t *testing.T) {
		link := dialLink(t, quiet, func(conn *websocket.Conn) {
			time.Sleep(150 * time.Millisecond)
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			readAll(conn)
		})
		since, now := end(t, link)
		require.WithinDuration(t, now, since, 50*time.Millisecond, "nothing can follow a close frame")
	})
	t.Run("silence", func(t *testing.T) {
		link := dialLink(t, quiet, func(*websocket.Conn) { time.Sleep(600 * time.Millisecond) })
		since, now := end(t, link)
		require.GreaterOrEqual(t, now.Sub(since), 250*time.Millisecond)
	})
	t.Run("silence after a proven close", func(t *testing.T) {
		link := dialLink(t, quiet, func(conn *websocket.Conn) {
			// Reads the close, answers its ping and then stops.
			_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			readAll(conn)
			time.Sleep(600 * time.Millisecond)
		})
		require.True(t, link.CloseRead().IsZero())
		link.ProveClose()
		since, now := end(t, link)
		require.False(t, link.CloseRead().IsZero())
		require.WithinDuration(t, now, since, 50*time.Millisecond, "a session starts no work after it read session.close")
	})
	t.Run("silence after an ordinary pong", func(t *testing.T) {
		link := dialLink(t, Timings{Ping: 20 * time.Millisecond, Silence: 300 * time.Millisecond}, func(conn *websocket.Conn) {
			_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			readAll(conn)
			time.Sleep(600 * time.Millisecond)
		})
		since, now := end(t, link)
		require.True(t, link.CloseRead().IsZero(), "a keep-alive pong proves no close")
		require.GreaterOrEqual(t, now.Sub(since), 250*time.Millisecond)
	})
}

// TestLinkSlowConsumer checks that time spent between reads does not count as silence
// of the provider.
func TestLinkSlowConsumer(t *testing.T) {
	link := dialLink(t, Timings{Ping: time.Minute, Silence: 100 * time.Millisecond}, func(conn *websocket.Conn) {
		_ = conn.WriteMessage(websocket.TextMessage, []byte("one"))
		time.Sleep(350 * time.Millisecond)
		_ = conn.WriteMessage(websocket.TextMessage, []byte("two"))
		readAll(conn)
	})
	_, first, err := link.Read()
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	_, second, err := link.Read()
	require.NoError(t, err)
	require.Equal(t, []string{"one", "two"}, []string{string(first), string(second)})
}

// TestLinkUnproven checks a provider that may not answer pings: until its first pong only
// the longer silence of all its frames ends the session, afterwards the ordinary one.
func TestLinkUnproven(t *testing.T) {
	timings := Timings{Ping: 20 * time.Millisecond, Silence: 150 * time.Millisecond, Unproven: 700 * time.Millisecond}
	end := func(t *testing.T, link *Link) (int, time.Duration) {
		t.Helper()
		frames, last := 0, time.Now()
		for {
			if _, _, err := link.Read(); err != nil {
				require.True(t, Lost(err), "got %v", err)
				return frames, time.Since(last)
			}
			frames, last = frames+1, time.Now()
		}
	}
	t.Run("never answers", func(t *testing.T) {
		link := dialLink(t, timings, func(conn *websocket.Conn) {
			for range 3 {
				time.Sleep(300 * time.Millisecond)
				_ = conn.WriteMessage(websocket.TextMessage, []byte("heartbeat"))
			}
			time.Sleep(2 * time.Second)
		})
		frames, silent := end(t, link)
		require.Equal(t, 3, frames, "its heartbeats keep the session")
		require.GreaterOrEqual(t, silent, 650*time.Millisecond)
		require.Less(t, silent, 1500*time.Millisecond)
	})
	t.Run("answered once", func(t *testing.T) {
		link := dialLink(t, timings, func(conn *websocket.Conn) {
			_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			readAll(conn)
			_ = conn.WriteMessage(websocket.TextMessage, []byte("last"))
			time.Sleep(2 * time.Second)
		})
		frames, silent := end(t, link)
		require.Equal(t, 1, frames)
		require.Less(t, silent, 500*time.Millisecond, "a provider that has answered pings is held to it")
	})
}

// TestTimingsFor checks which providers count as known to answer pings.
func TestTimingsFor(t *testing.T) {
	const bound = time.Minute
	for endpoint, want := range map[string]time.Duration{
		"wss://api.openai.com/v1/realtime?model=x":                 0,
		"wss://EU.api.openai.com./v1/realtime":                     0,
		"wss://res.openai.azure.com/openai/realtime":               0,
		"wss://res.cognitiveservices.azure.com/openai/v1/realtime": 0,
		"wss://generativelanguage.googleapis.com/ws/x":             0,
		"wss://europe-west4-aiplatform.googleapis.com/ws/x":        0,
		"wss://open.bigmodel.cn/api/paas/v4/realtime":              bound,
		"wss://notopenai.com/v1/realtime":                          bound,
		"wss://api.openai.com.example.org/v1/realtime":             bound,
		"ws://127.0.0.1:8080/v1/realtime":                          bound,
		"%zz":                                                      bound,
		"":                                                         bound,
	} {
		require.Equal(t, Timings{Ping: 1, Silence: 2, Unproven: want}, Timings{Ping: 1, Silence: 2}.For(endpoint, bound), endpoint)
	}
	require.Equal(t, time.Second, Timings{Unproven: time.Second}.For("wss://open.bigmodel.cn", bound).Unproven)
	require.Zero(t, Timings{Unproven: time.Second}.For("wss://api.openai.com", bound).Unproven)
}
