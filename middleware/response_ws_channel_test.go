package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/state"
)

// requireDeferredResponseWebSocket checks that a handshake without a model has bound no
// channel, and selects the one of the model that the first event names. Parameters: t
// owns the assertions, c is the request after Distribute and requestModel the model.
func requireDeferredResponseWebSocket(t *testing.T, c *gin.Context, requestModel string) {
	t.Helper()
	require.True(t, c.GetBool(ctxkey.ResponseWSDeferredChannelSelection))
	require.Zero(t, c.GetInt(ctxkey.ChannelId), "the model decides the channel, so none is bound before")
	require.Empty(t, c.Request.Header.Get("Authorization"), "no channel credential is bound either")
	require.NoError(t, SelectResponseWebSocketChannel(c, requestModel, ""))
	require.False(t, c.GetBool(ctxkey.ResponseWSDeferredChannelSelection))
	require.Equal(t, requestModel, c.GetString(ctxkey.RequestModel))
}

// newResponseWSRequest builds an authenticated WebSocket upgrade. Parameters: target is
// the request path with its query and specific the pinned channel, 0 for none. Returns:
// the request context.
func newResponseWSRequest(target string, specific int) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, target, nil)
	c.Request.Header.Set("Connection", "Upgrade")
	c.Request.Header.Set("Upgrade", "websocket")
	gmw.SetLogger(c, logger.Logger)
	c.Set(ctxkey.Id, 801)
	c.Set(ctxkey.TokenId, 901)
	c.Set(ctxkey.SpecificChannelId, specific)
	return c
}

// TestResponseWebSocketSelectionRules proves that the model of the first event passes the
// same rules as a model in the handshake: allow-list, group, transport and pinned channel.
// Parameters: t is the test handle.
func TestResponseWebSocketSelectionRules(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	require.NoError(t, db.Create(&model.User{Id: 801, Username: "ws-rules", Password: "hashed", Group: "default", Status: model.UserStatusEnabled}).Error)
	const wsOnly = `{"supported_endpoints": ["response_api"]}`
	createLiveTestChannel(t, db, 861, channeltype.Azure, "gpt-5-mini,gpt-5-nano", 300, wsOnly)
	openAI := createLiveTestChannel(t, db, 862, channeltype.OpenAI, "gpt-5-mini", 200, wsOnly)
	createLiveTestChannel(t, db, 863, channeltype.OpenAI, "gpt-5-mini", 100, `{"supported_endpoints": ["chat_completions"]}`)

	for _, tc := range []struct {
		name, model, allowed string
		pinned               int
		kind                 errkind.Kind
	}{
		{name: "first_usable_channel", model: "gpt-5-mini"},
		{name: "allowed", model: "gpt-5-mini", allowed: "gpt-5-nano,gpt-5-mini"},
		{name: "not_allowed", model: "gpt-5-mini", allowed: "gpt-5-nano", kind: errkind.Forbidden},
		{name: "unknown", model: "gpt-unknown", kind: errkind.Config},
		{name: "only_on_another_transport", model: "gpt-5-nano", kind: errkind.Config},
		{name: "pinned", model: "gpt-5-mini", pinned: openAI.Id},
		{name: "pinned_without_the_model", model: "gpt-5-nano", pinned: openAI.Id, kind: errkind.InvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newResponseWSRequest(responseWebSocketPath, tc.pinned)
			if tc.allowed != "" {
				c.Set(ctxkey.AvailableModels, tc.allowed)
			}
			Distribute()(c)
			require.False(t, c.IsAborted())
			if tc.kind == errkind.Unknown {
				requireDeferredResponseWebSocket(t, c, tc.model)
				require.Equal(t, openAI.Id, c.GetInt(ctxkey.ChannelId))
				return
			}
			err := SelectResponseWebSocketChannel(c, tc.model, "")
			require.Equal(t, tc.kind, errkind.Of(err), "%v", err)
			require.Zero(t, c.GetInt(ctxkey.ChannelId))
			require.True(t, c.GetBool(ctxkey.ResponseWSDeferredChannelSelection))
		})
	}

	t.Run("pinned_to_another_transport", func(t *testing.T) {
		c := newResponseWSRequest(responseWebSocketPath, 861)
		Distribute()(c)
		require.True(t, c.IsAborted(), "the handshake itself is refused, as before")
		require.Equal(t, http.StatusBadRequest, c.Writer.Status())
	})
	t.Run("retry_candidates", func(t *testing.T) {
		c := newResponseWSRequest(responseWebSocketPath, 0)
		var azure, chatOnly model.Channel
		require.NoError(t, db.First(&azure, 861).Error)
		require.NoError(t, db.First(&chatOnly, 863).Error)
		require.True(t, ChannelSupportsEndpointForRequest(c, openAI, relaymode.ResponseAPI, "gpt-5-mini"))
		require.False(t, ChannelSupportsEndpointForRequest(c, &azure, relaymode.ResponseAPI, "gpt-5-mini"), "it has no such socket")
		require.False(t, ChannelSupportsEndpointForRequest(c, &chatOnly, relaymode.ResponseAPI, "gpt-5-mini"))
	})
}

// TestResponseWebSocketDefersOnlyWithoutModel proves that a model in the handshake binds
// its channel at once, and that no other request is deferred. Parameters: t is the test
// handle.
func TestResponseWebSocketDefersOnlyWithoutModel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	require.NoError(t, db.Create(&model.User{Id: 801, Username: "ws-rules", Password: "hashed", Group: "default", Status: model.UserStatusEnabled}).Error)
	openAI := createLiveTestChannel(t, db, 871, channeltype.OpenAI, "gpt-5-mini", 200, "")

	c := newResponseWSRequest(responseWebSocketPath+"?model=gpt-5-mini", 0)
	Distribute()(c)
	require.False(t, c.GetBool(ctxkey.ResponseWSDeferredChannelSelection))
	require.Equal(t, openAI.Id, c.GetInt(ctxkey.ChannelId))

	for name, change := range map[string]func(*gin.Context){
		"no_upgrade":     func(c *gin.Context) { c.Request.Header.Del("Upgrade") },
		"stored_answer":  func(c *gin.Context) { c.Request.URL.Path = responseWebSocketPath + "/resp_1" },
		"other_endpoint": func(c *gin.Context) { c.Request.URL.Path = "/v1/chat/completions" },
	} {
		t.Run(name, func(t *testing.T) {
			c := newResponseWSRequest(responseWebSocketPath, 0)
			change(c)
			require.False(t, namesModelInFirstEvent(c, relaymode.GetByPath(c.Request.URL.Path), ""))
		})
	}
}

// TestResponseWebSocketContinuationSelection proves which channel a first event reaches
// that continues a stored response: the one that holds it, though another has the higher
// priority. The preference overrides neither the key's models nor a pinned channel, and a
// response the caller does not own changes nothing. Parameters: t is the test handle.
func TestResponseWebSocketContinuationSelection(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	require.NoError(t, db.Create(&model.User{Id: 801, Username: "ws-continue", Password: "hashed", Group: "default", Status: model.UserStatusEnabled}).Error)
	const wsOnly = `{"supported_endpoints": ["response_api"]}`
	usual := createLiveTestChannel(t, db, 881, channeltype.OpenAI, "gpt-5-mini,gpt-5-nano", 300, wsOnly)
	holder := createLiveTestChannel(t, db, 882, channeltype.OpenAI, "gpt-5-mini", 200, wsOnly)
	createLiveTestChannel(t, db, 883, channeltype.Azure, "gpt-5-mini", 100, wsOnly)
	mine := state.OwnerScope{UserID: 801, TokenID: 901}

	for _, tc := range []struct {
		name, model, allowed string
		// continues is the id of the event and owner who has it on channel, 0 for nobody.
		continues string
		owner     state.OwnerScope
		channel   int
		pinned    int
		// scope limits the stored state to some channels.
		scope string
		want  int
		kind  errkind.Kind
	}{
		{name: "nothing", model: "gpt-5-mini", want: usual.Id},
		{name: "mine", model: "gpt-5-mini", continues: "resp_1", owner: mine, channel: 882, want: holder.Id},
		{name: "unknown", model: "gpt-5-mini", continues: "resp_1", want: usual.Id},
		{name: "of_another_user", model: "gpt-5-mini", continues: "resp_1", owner: state.OwnerScope{UserID: 802, TokenID: 902}, channel: 882, want: usual.Id},
		{name: "of_another_key", model: "gpt-5-mini", continues: "resp_1", owner: state.OwnerScope{UserID: 801, TokenID: 902}, channel: 882, want: usual.Id},
		{name: "of_another_user_on_a_missing_channel", model: "gpt-5-mini", continues: "resp_1", owner: state.OwnerScope{UserID: 802, TokenID: 902}, channel: 889, want: usual.Id},
		{name: "no_channel_known", model: "gpt-5-mini", continues: "resp_1", owner: mine, want: usual.Id},
		{name: "state_not_used_on_the_channel", model: "gpt-5-mini", continues: "resp_1", owner: mine, channel: 882, scope: "channel:881", want: usual.Id},
		{name: "oversized_id", model: "gpt-5-mini", continues: "resp_" + strings.Repeat("1", maxContinuedResponseIDLength), owner: mine, channel: 882, want: usual.Id},
		{name: "channel_is_gone", model: "gpt-5-mini", continues: "resp_1", owner: mine, channel: 889, kind: errkind.Config},
		{name: "channel_without_the_socket", model: "gpt-5-mini", continues: "resp_1", owner: mine, channel: 883, kind: errkind.Config},
		{name: "channel_without_the_model", model: "gpt-5-nano", continues: "resp_1", owner: mine, channel: 882, kind: errkind.Config},
		{name: "model_not_allowed", model: "gpt-5-mini", allowed: "gpt-5-nano", continues: "resp_1", owner: mine, channel: 882, kind: errkind.Forbidden},
		{name: "pinned_channel", model: "gpt-5-mini", continues: "resp_1", owner: mine, channel: 882, pinned: usual.Id, want: usual.Id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := state.NewMemoryStore(state.DefaultLimits())
			state.SetForTest(store, state.WithAllowlist(tc.scope))
			t.Cleanup(func() { state.SetForTest(nil) })
			if tc.owner.Valid() {
				_, err := store.CreateResponse(t.Context(), &state.ResponseStateRecord{GatewayResponseID: tc.continues, Owner: tc.owner,
					Status: state.StatusCompleted, StoreMode: true, Binding: &state.ProviderBinding{ChannelID: tc.channel}}, "")
				require.NoError(t, err)
			}
			c := newResponseWSRequest(responseWebSocketPath, tc.pinned)
			if tc.allowed != "" {
				c.Set(ctxkey.AvailableModels, tc.allowed)
			}
			Distribute()(c)
			require.False(t, c.IsAborted())
			err := SelectResponseWebSocketChannel(c, tc.model, tc.continues)
			require.Equal(t, tc.kind, errkind.Of(err), "%v", err)
			require.Equal(t, tc.want, c.GetInt(ctxkey.ChannelId))
			require.Equal(t, tc.kind != errkind.Unknown, c.GetBool(ctxkey.ResponseWSDeferredChannelSelection))
			affinity := 0
			if tc.want == holder.Id {
				affinity = holder.Id
			}
			require.Equal(t, affinity, c.GetInt(ctxkey.ResponseStateAffinityChannelId))
		})
	}
}
