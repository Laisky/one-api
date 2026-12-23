package zhipu

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/providerlink"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestRealtimeHeartbeatKeepsTheSession checks that a server which answers no ping, but
// sends its documented heartbeat, is not taken for lost between two heartbeats.
func TestRealtimeHeartbeatKeepsTheSession(t *testing.T) {
	const interval = 30 * time.Second // documented
	require.Greater(t, heartbeatSilence, 3*interval)
	require.Greater(t, interval, providerlink.DefaultTimings().Silence, "the heartbeat alone would not satisfy the ordinary bound")

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for range 3 {
			time.Sleep(300 * time.Millisecond)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat"}`))
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	}))
	t.Cleanup(provider.Close)
	engine := gin.New()
	engine.GET("/v1/realtime", func(c *gin.Context) {
		openai.SetRealtimeSessionControl(c, openai.RealtimeSessionControl{Link: providerlink.Timings{Ping: 20 * time.Millisecond, Silence: 100 * time.Millisecond}})
		_, _ = realtimeHandlerAt(c, &meta.Meta{Mode: relaymode.Realtime, ChannelType: channeltype.Zhipu, APIKey: "k", ActualModelName: "glm-realtime-flash"},
			"ws"+strings.TrimPrefix(provider.URL, "http"))
	})
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/realtime", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
	for range 3 {
		_, message, err := client.ReadMessage()
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"heartbeat"}`, string(message))
	}
	_, _, err = client.ReadMessage()
	require.True(t, websocket.IsCloseError(err, websocket.CloseNormalClosure), "got %v", err)
}
