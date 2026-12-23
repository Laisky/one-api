package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestE2EGPTLiveSDKHandshakeWithoutModel drives the official SDK shape through
// the production relay router: GET /v1/live/sessions without any query
// parameter, the one-api key in Authorization, and the model only in the first
// session.start frame. Channel selection is deferred until that frame, the
// provider receives the channel key, and 60 active seconds settle at exactly
// 60 * 0.05/60 USD = 25,000 quota.
func TestE2EGPTLiveSDKHandshakeWithoutModel(t *testing.T) {
	var providerAuth atomic.Value
	var sessionCloses atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerAuth.Store(r.Header.Get("Authorization") + " " + r.URL.Path + "?" + r.URL.RawQuery)
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
		if _, first, err := conn.ReadMessage(); err != nil || !strings.Contains(string(first), `"model":"gpt-live-1.2"`) {
			t.Errorf("provider session.start: %s err=%v", first, err)
			return
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.started","session":{"id":"live_e2e","model":"gpt-live-1.2"}}`)); err != nil {
			t.Error(err)
			return
		}
		for {
			_, message, err := conn.ReadMessage()
			if err != nil {
				t.Error(errors.Wrap(err, "provider waiting for session.close"))
				return
			}
			if strings.Contains(string(message), `"session.close"`) {
				sessionCloses.Add(1)
				break
			}
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.closed","reason":"close_requested","usage":{"seconds":60,"active_seconds":60,"paused_seconds":0}}`))
	}))
	t.Cleanup(upstream.Close)

	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		t.Errorf("unexpected REST provider call %s %s", call.Method, call.Path)
		return e2eReply{}
	}, e2eChannel{ID: 939701, Type: channeltype.OpenAI, Key: "sk-live-provider", BaseURL: upstream.URL, Models: "gpt-live-1.2"})
	before := env.ledger(t)
	gateway := httptest.NewServer(env.engine)
	t.Cleanup(gateway.Close)

	client, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/live/sessions",
		http.Header{"Authorization": []string{"Bearer sk-" + env.key}})
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(time.Minute)))
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.start","session":{"model":"gpt-live-1.2"}}`)))
	_, started, err := client.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(started), `"session.started"`)
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"session.close"}`)))
	var sawClosed bool
	for {
		_, message, err := client.ReadMessage()
		if err != nil {
			break
		}
		sawClosed = sawClosed || strings.Contains(string(message), `"session.closed"`)
	}
	require.True(t, sawClosed)
	require.Equal(t, int64(1), sessionCloses.Load())
	require.Equal(t, "Bearer sk-live-provider /v1/live/sessions?", providerAuth.Load(),
		"the provider gets the channel key, never the caller key, and no query parameters")

	require.Eventually(t, func() bool {
		drainCriticalTasksForRouter(t)
		return env.ledger(t).TokenUsed-before.TokenUsed == 25_000
	}, 20*time.Second, 50*time.Millisecond)
	after := env.ledger(t)
	require.Equal(t, before.UserQuota-25_000, after.UserQuota)
}

// TestE2EGPTLiveSessionOperationsStayWithTheOwner drives the operations on existing
// sessions through the production relay router. A session of another user is unknown,
// and an ended one of the caller refuses control but can still be downloaded with the
// credential of its own channel. None of it is charged.
func TestE2EGPTLiveSessionOperationsStayWithTheOwner(t *testing.T) {
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		return e2eReply{Status: http.StatusOK, ContentType: "audio/ogg", Body: "recording"}
	}, e2eChannel{ID: 939702, Type: channeltype.OpenAI, Key: "sk-live-provider", BaseURL: e2eNativeOpenAIBase, Models: "gpt-live-1.2"})
	before := env.ledger(t)
	var channel model.Channel
	require.NoError(t, model.DB.First(&channel, 939702).Error)
	seed := func(id, provider string, userID int) {
		require.NoError(t, model.DB.Create(&model.LiveSession{ID: id, ProviderSessionID: provider, State: model.LiveSessionSettled,
			Transport: model.LiveTransportWebRTC, UserID: userID, ChannelID: channel.Id, ChannelUUID: channel.UUID, ChannelType: channeltype.OpenAI,
			Model: "gpt-live-1.2", OriginModel: "gpt-live-1.2", GroupRatio: 1, StartedAtMs: time.Now().UTC().UnixMilli()}).Error)
	}
	seed("row-mine", "live_mine", e2eUserID)
	seed("row-theirs", "live_theirs", e2eUserID+1)
	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodPost, "/v1/live/sessions/live_theirs/hangup", http.StatusNotFound},
		{http.MethodGet, "/v1/live/sessions/live_theirs/content", http.StatusNotFound},
		{http.MethodPost, "/v1/live/sessions/live_theirs/fork", http.StatusNotFound},
		{http.MethodPost, "/v1/live/sessions/live_mine/hangup", http.StatusConflict},
		{http.MethodPost, "/v1/live/sessions/live_mine/refer", http.StatusConflict},
	} {
		res := env.do(t, tc.method, tc.path, `{"transport":{"type":"webrtc","sdp":"v=0"}}`, nil)
		require.Equal(t, tc.code, res.Code, "%s %s body=%s", tc.method, tc.path, res.Body)
	}
	require.Zero(t, env.upstream.total())

	res := env.do(t, http.MethodGet, "/v1/live/sessions/live_mine/content", "", nil)
	require.Equal(t, http.StatusOK, res.Code, res.Body)
	require.Equal(t, "recording", res.Body)
	calls := env.upstream.callsFor("sk-live-provider")
	require.Len(t, calls, 1)
	require.Equal(t, "/v1/live/sessions/live_mine/content", calls[0].Path)
	after := env.ledger(t)
	require.Equal(t, before.UserQuota, after.UserQuota)
	require.Equal(t, before.TokenUsed, after.TokenUsed)
}

// TestE2EGPTLiveRESTRefusedBeforeDispatch checks that Chat Completions and
// Responses requests for a GPT-Live model are refused locally, with a pointer
// to the WebSocket transport, without reaching the provider or charging.
func TestE2EGPTLiveRESTRefusedBeforeDispatch(t *testing.T) {
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		t.Errorf("unexpected provider call %s %s", call.Method, call.Path)
		return e2eReply{}
	}, e2eChannel{ID: 939703, Type: channeltype.OpenAI, Key: "sk-live-provider", BaseURL: e2eNativeOpenAIBase, Models: "gpt-live-1.2"})
	before := env.ledger(t)
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"gpt-live-1.2","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"gpt-live-1.2","input":"hi"}`},
	} {
		res := env.do(t, http.MethodPost, tc.path, tc.body, nil)
		require.GreaterOrEqual(t, res.Code, 400, "%s body=%s", tc.path, res.Body)
		require.Less(t, res.Code, 500, "%s body=%s", tc.path, res.Body)
		require.Contains(t, res.Body, "/v1/live/sessions", tc.path)
	}
	require.Zero(t, env.upstream.total())
	drainCriticalTasksForRouter(t)
	after := env.ledger(t)
	require.Equal(t, before.TokenUsed, after.TokenUsed)
	require.Equal(t, before.UserQuota, after.UserQuota)
}

// TestE2EGPTLiveDelegatedModelPermission checks through the production relay router
// that a token which may use the Live model, but not the model its session delegates
// to, is refused before the provider is dialed and without a charge.
func TestE2EGPTLiveDelegatedModelPermission(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "fixture refused", http.StatusBadRequest)
	}))
	t.Cleanup(upstream.Close)
	env := newE2EEnv(t, func(call e2eCall) e2eReply {
		t.Errorf("unexpected REST provider call %s", call.Path)
		return e2eReply{}
	}, e2eChannel{ID: 939705, Type: channeltype.OpenAI, Key: "sk-live-provider", BaseURL: upstream.URL, Models: "gpt-live-1.2,gpt-6-sol"})
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", e2eTokenID).Update("models", "gpt-live-1.2").Error)
	before := env.ledger(t)
	gateway := httptest.NewServer(env.engine)
	t.Cleanup(gateway.Close)
	client, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/live/sessions",
		http.Header{"Authorization": []string{"Bearer sk-" + env.key}})
	require.NoError(t, err)
	_ = response.Body.Close()
	defer client.Close()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(10*time.Second)))
	require.NoError(t, client.WriteMessage(websocket.TextMessage,
		[]byte(`{"type":"session.start","session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`)))
	_, message, err := client.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(message), "model_not_allowed")
	require.Zero(t, calls.Load())
	after := env.ledger(t)
	require.Equal(t, before.UserQuota, after.UserQuota)
	require.Equal(t, before.TokenUsed, after.TokenUsed)
}
