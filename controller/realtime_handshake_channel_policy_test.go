package controller

import (
	"cmp"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/middleware"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	// realtimeHandshakeRevision is the channel's persisted upstream revision.
	realtimeHandshakeRevision int64 = 3
	// realtimeHandshakeQuota is a balance far above any session reservation.
	realtimeHandshakeQuota int64 = 1_000_000_000_000
)

// realtimeHandshake is one session that is routed to a channel of a type and a model. mapping is
// the channel's model mapping, provider answers the WebSocket handshake (nil dials a closed port)
// and revision is the upstream revision of the channel that the request was routed with.
type realtimeHandshake struct {
	channel  int
	model    string
	mapping  string
	provider http.HandlerFunc
	revision int64
}

// run opens the session through the production handler until the gateway ends it. Parameters: t
// owns cleanup. Returns: every attempt that reached channel error processing, which the real policy
// then handled, and the routed ability.
func (h realtimeHandshake) run(t *testing.T) ([]processChannelRelayErrorParams, model.Ability) {
	t.Helper()
	for _, name := range []string{"CHANNEL_SUSPEND_SECONDS_FOR_429", "CHANNEL_SUSPEND_SECONDS_FOR_5XX"} {
		t.Setenv(name, "") // registers restoration of the original value
		require.NoError(t, os.Unsetenv(name))
	}
	memory, disable := config.MemoryCacheEnabled, config.AutomaticDisableChannelEnabled
	// Auto-disable notifies the root user; the auth suspension is asserted instead.
	config.MemoryCacheEnabled, config.AutomaticDisableChannelEnabled = false, false
	var (
		handlers sync.WaitGroup
		mu       sync.Mutex
		captured []processChannelRelayErrorParams
	)
	processChannelRelayErrorForTest = func(ctx context.Context, params processChannelRelayErrorParams) {
		mu.Lock()
		captured = append(captured, params)
		mu.Unlock()
		processChannelRelayError(ctx, params)
	}
	t.Cleanup(func() {
		processChannelRelayErrorForTest = nil
		config.MemoryCacheEnabled, config.AutomaticDisableChannelEnabled = memory, disable
	})
	useLiveLedger(t, ":memory:", handlers.Wait)
	seedLiveWallet(t, realtimeHandshakeQuota, realtimeHandshakeQuota, false)

	// Nothing listens on the port of a closed server.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	base := "http://" + listener.Addr().String()
	require.NoError(t, listener.Close())
	if h.provider != nil {
		provider := httptest.NewServer(h.provider)
		t.Cleanup(provider.Close)
		base = provider.URL
	}
	channel := &model.Channel{Id: liveTestChannelID, UUID: liveTestChannelUUID, Type: h.channel, Name: "live-channel", Key: liveTestProviderKey,
		Status: model.ChannelStatusEnabled, Group: "default", Models: h.model, BaseURL: &base}
	if h.mapping != "" {
		channel.ModelMapping = &h.mapping
	}
	require.NoError(t, model.DB.Create(channel).Error)
	require.NoError(t, model.DB.Model(channel).Update("upstream_revision", realtimeHandshakeRevision).Error)
	require.NoError(t, model.DB.First(channel, channel.Id).Error)
	require.Equal(t, realtimeHandshakeRevision, channel.UpstreamRevision)
	require.NoError(t, channel.AddAbilities())
	// A replica may still route with a key or an endpoint that has been replaced since.
	routed := *channel
	routed.UpstreamRevision = h.revision

	engine := gin.New()
	engine.GET("/v1/realtime", func(c *gin.Context) {
		handlers.Add(1)
		defer handlers.Done()
		gmw.SetLogger(c, logger.Logger)
		// These are the values TokenAuth and Distribute publish in production.
		c.Set(ctxkey.RequestId, "realtime-handshake-request")
		c.Set(ctxkey.Id, liveTestUserID)
		c.Set(ctxkey.UserUUID, liveTestUserUUID)
		c.Set(ctxkey.Group, "default")
		c.Set(ctxkey.TokenId, liveTestTokenID)
		c.Set(ctxkey.TokenUUID, liveTestTokenUUID)
		c.Set(ctxkey.TokenName, "live-token")
		c.Set(ctxkey.TokenQuota, realtimeHandshakeQuota)
		c.Set(ctxkey.RequestModel, h.model)
		middleware.SetupContextForSelectedChannel(c, &routed, h.model)
		RelayRealtime(c)
	})
	gateway := httptest.NewServer(engine)
	t.Cleanup(gateway.Close)

	conn, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/realtime?model="+h.model, nil)
	if response != nil && response.Body != nil {
		require.NoError(t, response.Body.Close())
	}
	if err == nil {
		// The OpenAI-protocol adaptors upgrade the client before dialing the provider.
		awaitClose(conn, 10*time.Second)
		require.NoError(t, conn.Close())
	}
	done := make(chan struct{})
	go func() { handlers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		require.FailNow(t, "RelayRealtime did not return")
	}
	drainLiveSettlements(t)
	var ability model.Ability
	require.NoError(t, model.DB.Where("channel_id = ? AND model = ?", channel.Id, h.model).Take(&ability).Error)
	mu.Lock()
	defer mu.Unlock()
	return captured, ability
}

// TestRealtimeHandshakeFeedsChannelPolicy verifies what a session that never starts does to its
// channel. A provider's 429 or 5xx reaches the same policy as over HTTP and cools the routed
// ability on the adaptive ladder, and its 401 suspends the ability. A session that started, a dial
// that no provider answered and a failure of a replaced channel snapshot leave the ability alone.
// In every case the caller pays nothing.
func TestRealtimeHandshakeFeedsChannelPolicy(t *testing.T) {
	const cooled, suspended = "cooled", "suspended"
	refuse := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "private-provider-handshake-detail", status)
		}
	}
	start := func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second))
		_ = conn.Close()
	}
	for name, tc := range map[string]struct {
		channel         int
		model           string
		mapping, actual string
		provider        http.HandlerFunc
		stale           bool
		// status is the reported failure, zero for none. local tells that no provider caused it.
		status int
		local  bool
		effect string
	}{
		"openai 429": {channel: channeltype.OpenAI, model: "gpt-realtime", provider: refuse(429), status: 429, effect: cooled},
		"openai 503": {channel: channeltype.OpenAI, model: "gpt-realtime", provider: refuse(503), status: 503, effect: cooled},
		"openai 401": {channel: channeltype.OpenAI, model: "gpt-realtime", provider: refuse(401), status: 401, effect: suspended},
		"openai mapped alias 429": {channel: channeltype.OpenAI, model: "realtime-handshake-alias", mapping: `{"realtime-handshake-alias":"gpt-realtime"}`,
			actual: "gpt-realtime", provider: refuse(429), status: 429, effect: cooled},
		"gemini 429":      {channel: channeltype.Gemini, model: liveBudgetModel, provider: refuse(429), status: 429, effect: cooled},
		"gemini 500":      {channel: channeltype.Gemini, model: liveBudgetModel, provider: refuse(500), status: 500, effect: cooled},
		"session started": {channel: channeltype.OpenAI, model: "gpt-realtime", provider: start},
		"no provider":     {channel: channeltype.OpenAI, model: "gpt-realtime", status: http.StatusBadGateway, local: true},
		"stale snapshot":  {channel: channeltype.OpenAI, model: "gpt-realtime", provider: refuse(429), stale: true, status: 429},
	} {
		t.Run(name, func(t *testing.T) {
			revision := realtimeHandshakeRevision
			if tc.stale {
				revision--
			}
			captured, ability := realtimeHandshake{channel: tc.channel, model: tc.model, mapping: tc.mapping, provider: tc.provider, revision: revision}.run(t)
			if tc.status == 0 {
				require.Empty(t, captured, "a session that started is settled by billing, not channel error processing")
			} else {
				require.Len(t, captured, 1, "the failed handshake must reach channel error processing exactly once")
				params := captured[0]
				require.Equal(t, tc.status, params.Err.StatusCode)
				require.Equal(t, !tc.local, params.Err.FromUpstream)
				require.Equal(t, liveTestChannelID, params.ChannelId)
				require.Equal(t, "live-channel", params.ChannelName)
				require.Equal(t, "default", params.Group)
				require.Equal(t, tc.model, params.OriginalModel, "channel policy must address the routed ability")
				require.Equal(t, cmp.Or(tc.actual, tc.model), params.ActualModel)
				require.Equal(t, revision, params.Revision)
				require.False(t, params.ReadOnly, "a WebSocket upgrade is a GET but opens a generation session")
				require.Equal(t, 1, params.Attempt)
				require.Equal(t, "realtime-handshake-request", params.RequestID)
				require.Equal(t, liveTestUserID, params.UserId)
				require.Equal(t, liveTestTokenID, params.TokenId)
				require.True(t, strings.HasPrefix(params.RequestURL, "/v1/realtime?model="), params.RequestURL)
				require.False(t, params.StartedAt.IsZero())
				require.Equal(t, time.UTC, params.StartedAt.Location())
				require.False(t, params.CompletedAt.Before(params.StartedAt))
				require.WithinDuration(t, time.Now().UTC(), params.CompletedAt, time.Minute)
			}
			if tc.effect == cooled {
				require.Equal(t, 1, ability.CooldownFailures, "the provider failure must climb the adaptive ladder")
				require.NotNil(t, ability.AdaptiveSuspendUntil)
				require.True(t, ability.AdaptiveSuspendUntil.After(time.Now().UTC()))
			} else {
				require.Zero(t, ability.CooldownFailures)
				require.Nil(t, ability.AdaptiveSuspendUntil)
			}
			if tc.effect == suspended {
				require.NotNil(t, ability.SuspendUntil, "a provider 401 must suspend the ability for authentication")
				require.True(t, ability.SuspendUntil.After(time.Now().UTC()))
			} else {
				require.Nil(t, ability.SuspendUntil)
			}
			user, token := liveBalances(t)
			require.Equal(t, []int64{realtimeHandshakeQuota, realtimeHandshakeQuota}, []int64{user, token}, "a session without work is free")
		})
	}
}
