package controller

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// realtimeLink is one Realtime session with a provider under test and the shortened
// liveness bounds of useFastLiveTimings: 50 ms between pings and 300 ms of silence.
type realtimeLink struct {
	env    *liveEnv
	client *websocket.Conn
	opened time.Time
	// heard tells a scripted provider that the caller received an event.
	heard chan struct{}
}

// realtimeLinkSetup describes the account and the channel of a session under test.
type realtimeLinkSetup struct {
	quota   int64
	channel int
	group   float64
	// timings adjusts the shortened bounds of the session.
	timings func(*liveEngineTimings)
}

// openRealtimeLink starts a session. Parameters: t owns cleanup, path is the endpoint
// with its query, modelName the routed model, handler the endpoint, serve plays the
// provider and change adjusts the account, which holds 1,000,000 quota, and its OpenAI
// channel. Returns: the open session.
func openRealtimeLink(t *testing.T, path, modelName string, handler gin.HandlerFunc, serve func(conn *websocket.Conn), change ...func(*realtimeLinkSetup)) *realtimeLink {
	t.Helper()
	setup := realtimeLinkSetup{quota: 1_000_000, channel: channeltype.OpenAI, group: 1, timings: func(*liveEngineTimings) {}}
	for _, apply := range change {
		apply(&setup)
	}
	useFastLiveTimings(t, setup.timings)
	env := newLiveEnv(t, setup.quota)
	env.group = setup.group
	env.provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		serve(conn)
	}))
	t.Cleanup(env.provider.Close)
	engine := gin.New()
	engine.GET("/*path", func(c *gin.Context) {
		env.handlers.Add(1)
		defer env.handlers.Done()
		gmw.SetLogger(c, env.logger)
		env.bindCaller(c)
		env.bindChannel(c)
		c.Set(ctxkey.Channel, setup.channel)
		c.Set(ctxkey.RequestModel, modelName)
		handler(c)
	})
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.SetReadDeadline(time.Now().Add(20*time.Second)))
	return &realtimeLink{env: env, client: client, opened: time.Now()}
}

// send writes client events. Parameters: events are JSON texts. Returns: none.
func (l *realtimeLink) send(t *testing.T, events ...string) {
	t.Helper()
	for _, event := range events {
		require.NoError(t, l.client.WriteMessage(websocket.TextMessage, []byte(event)))
	}
}

// charged waits for the settlement, which runs after the session: until the single consume
// log states what both the user and the token paid. An account without a reservation has
// no provisional log, so its balances alone would look settled too early. Parameters: t
// owns assertions. Returns: the quota that was paid.
func (l *realtimeLink) charged(t *testing.T) int64 {
	t.Helper()
	l.env.handlers.Wait()
	var user model.User
	var token model.Token
	require.Eventually(t, func() bool {
		var rows []model.Log
		require.NoError(t, model.LOG_DB.Where("type IN ?", []int{model.LogTypeProvisional, model.LogTypeConsume}).Find(&rows).Error)
		require.NoError(t, model.DB.First(&user, l.env.userID).Error)
		require.NoError(t, model.DB.First(&token, l.env.tokenID).Error)
		return len(rows) == 1 && rows[0].Type == model.LogTypeConsume &&
			l.env.quota-int64(rows[0].Quota) == user.Quota && user.Quota == token.RemainQuota
	}, 10*time.Second, 5*time.Millisecond)
	return l.env.quota - user.Quota
}

// realtimeSilence returns an audio event. Parameters: kind is the event type and seconds
// the PCM16 length.
func realtimeSilence(kind string, seconds float64) string {
	return fmt.Sprintf(`{"type":%q,"audio":%q}`, kind, strings.Repeat("AAAA", int(seconds*16000)))
}

// TestRealtimeTranslationProviderVanishes checks a translation session whose provider
// falls silent without closing: the caller is released and told, and the charge covers
// at least the time the session can have run, not only the little audio that was sent.
func TestRealtimeTranslationProviderVanishes(t *testing.T) {
	const quotaPerSecond = 17_000.0 / 60
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	link := openRealtimeLink(t, "/v1/realtime/translations?model=gpt-realtime-translate", "gpt-realtime-translate", RelayRealtimeTranslation,
		func(conn *websocket.Conn) {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.created","session":{"type":"translation"}}`))
			// Reading answers the gateway's pings; then the host vanishes.
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					break
				}
			}
			<-gone
		})
	link.send(t, realtimeSilence("session.input_audio_buffer.append", 0.2))
	types, closed := readUntilClose(link.client)
	lasted := time.Since(link.opened)
	require.Equal(t, []string{"session.created", "error:upstream_connection_lost"}, types)
	require.NotNil(t, closed)
	require.Equal(t, websocket.CloseTryAgainLater, closed.Code)
	require.Greater(t, lasted, time.Second, "a quiet provider that answers pings is alive")
	require.Less(t, lasted, 5*time.Second)

	charge := float64(link.charged(t))
	require.GreaterOrEqual(t, charge, (lasted.Seconds()-0.2)*quotaPerSecond)
	require.LessOrEqual(t, charge, (lasted.Seconds()+1)*quotaPerSecond)
	var row model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Take(&row).Error)
	require.Equal(t, "interrupted_translation_duration", row.Metadata["billing_estimate_reason"])
	require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
}

// TestRealtimeTranslationConnectionEnds checks how the end of the provider connection is
// read. Only a close frame ends a translation in an orderly way, and then the audio is
// the charge. A connection that is reset, or that ends without a close frame, may have
// swallowed translated audio: the caller is told and the running time is charged.
func TestRealtimeTranslationConnectionEnds(t *testing.T) {
	const quotaPerSecond = 17_000.0 / 60
	for _, tc := range []struct {
		name string
		end  func(*websocket.Conn)
		lost bool
	}{
		{"close_frame", func(conn *websocket.Conn) {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseGoingAway, ""), time.Now().Add(time.Second))
		}, false},
		{"no_close_frame", func(*websocket.Conn) {}, true},
		{"reset", func(conn *websocket.Conn) {
			if tcp, ok := conn.NetConn().(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := openRealtimeLink(t, "/v1/realtime/translations?model=gpt-realtime-translate", "gpt-realtime-translate", RelayRealtimeTranslation,
				func(conn *websocket.Conn) {
					// Reading answers the gateway's pings.
					_ = conn.SetReadDeadline(time.Now().Add(time.Second))
					for {
						if _, _, err := conn.ReadMessage(); err != nil {
							break
						}
					}
					tc.end(conn)
				})
			link.send(t, realtimeSilence("session.input_audio_buffer.append", 0.2))
			types, closed := readUntilClose(link.client)
			require.NotNil(t, closed)
			if !tc.lost {
				require.Empty(t, types)
				require.Equal(t, websocket.CloseNormalClosure, closed.Code)
				require.Equal(t, int64(57), link.charged(t), "0.2 seconds of audio at $0.034 per minute")
				return
			}
			require.Equal(t, []string{"error:upstream_connection_lost"}, types)
			require.Equal(t, websocket.CloseTryAgainLater, closed.Code)
			charge := float64(link.charged(t))
			require.GreaterOrEqual(t, charge, 0.9*quotaPerSecond)
			require.LessOrEqual(t, charge, (time.Since(link.opened).Seconds()+1)*quotaPerSecond)
		})
	}
}

// TestRealtimeTranslationVanishAfterTheEnd checks that a provider which confirmed the end
// and then vanished costs nothing extra: no translated audio can be missing.
func TestRealtimeTranslationVanishAfterTheEnd(t *testing.T) {
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	link := openRealtimeLink(t, "/v1/realtime/translations?model=gpt-realtime-translate", "gpt-realtime-translate", RelayRealtimeTranslation,
		func(conn *websocket.Conn) {
			for range 2 {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.closed"}`))
			<-gone
		})
	link.send(t, realtimeSilence("session.input_audio_buffer.append", 0.2), `{"type":"session.close"}`)
	types, closed := readUntilClose(link.client)
	require.Equal(t, []string{"session.closed"}, types)
	require.NotNil(t, closed)
	require.Equal(t, websocket.CloseNormalClosure, closed.Code)
	require.Equal(t, int64(57), link.charged(t), "0.2 seconds of audio at $0.034 per minute")
}

// TestRealtimeProviderVanishes checks an ordinary Realtime conversation. A provider that
// is quiet but answers pings keeps the session, one that vanishes ends it soon and the
// caller is told. The charge stays what the receipts say.
func TestRealtimeProviderVanishes(t *testing.T) {
	gone := make(chan struct{})
	t.Cleanup(func() { close(gone) })
	link := openRealtimeLink(t, "/v1/realtime?model=gpt-realtime", "gpt-realtime", RelayRealtime,
		func(conn *websocket.Conn) {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					break
				}
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.done","response":{"id":"r1","usage":{"input_tokens":1000,"output_tokens":100,"input_token_details":{"text_tokens":1000},"output_token_details":{"text_tokens":100}}}}`))
			<-gone
		})
	link.send(t, `{"type":"response.create"}`)
	types, closed := readUntilClose(link.client)
	lasted := time.Since(link.opened)
	require.Equal(t, []string{"response.done", "error:upstream_connection_lost"}, types)
	require.NotNil(t, closed)
	require.Equal(t, websocket.CloseTryAgainLater, closed.Code)
	require.Greater(t, lasted, time.Second, "a quiet provider that answers pings is alive")
	require.Less(t, lasted, 5*time.Second)
	// 1,000 input tokens at $4 and 100 output tokens at $16 per million.
	require.Equal(t, int64(2_800), link.charged(t))
}

// TestRealtimeProviderWithoutPongs checks a provider that nobody has shown to answer pings,
// here one on an unknown host: its missing pongs do not end a quiet session, because the
// longer bound for silence applies until its first pong.
func TestRealtimeProviderWithoutPongs(t *testing.T) {
	for _, tc := range []struct {
		name, path, model, event string
		handler                  gin.HandlerFunc
	}{
		{"conversation", "/v1/realtime?model=gpt-realtime", "gpt-realtime", `{"type":"rate_limits.updated"}`, RelayRealtime},
		{"translation", "/v1/realtime/translations?model=gpt-realtime-translate", "gpt-realtime-translate", `{"type":"session.updated"}`, RelayRealtimeTranslation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := openRealtimeLink(t, tc.path, tc.model, tc.handler, func(conn *websocket.Conn) {
				// Without a read no ping is answered.
				time.Sleep(time.Second)
				p := scriptedProvider{conn: conn}
				p.say(tc.event)
				p.leave()
			}, func(s *realtimeLinkSetup) { s.timings = func(timings *liveEngineTimings) { timings.Link.Unproven = 0 } })
			types, closed := readUntilClose(link.client)
			require.Len(t, types, 1)
			require.NotContains(t, types[0], "error")
			require.NotNil(t, closed)
			require.Equal(t, websocket.CloseNormalClosure, closed.Code)
			require.Zero(t, link.charged(t))
		})
	}
}
