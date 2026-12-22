package middleware

import (
	"net/http"
	"net/http/httptest"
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
)

// requireDeferredResponseWebSocket checks that a handshake without a model has bound no
// channel, and selects the one of the model that the first event names. Parameters: t
// owns the assertions, c is the request after Distribute and requestModel the model.
func requireDeferredResponseWebSocket(t *testing.T, c *gin.Context, requestModel string) {
	t.Helper()
	require.True(t, c.GetBool(ctxkey.ResponseWSDeferredChannelSelection))
	require.Zero(t, c.GetInt(ctxkey.ChannelId), "the model decides the channel, so none is bound before")
	require.Empty(t, c.Request.Header.Get("Authorization"), "no channel credential is bound either")
	require.NoError(t, SelectResponseWebSocketChannel(c, requestModel))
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
			err := SelectResponseWebSocketChannel(c, tc.model)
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
