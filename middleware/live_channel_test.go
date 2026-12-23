package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// liveTestModel is the GPT-Live model used by these tests.
const liveTestModel = "gpt-live-1.2"

// setupLiveChannelTestDB installs an isolated database with memory caching
// disabled so channel selection reads the fixtures directly. Parameters: t is
// the test handle. Returns: the database; cleanup is registered on t.
func setupLiveChannelTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, cleanup := setupDistributorTestDB(t)
	originalMemoryCache := config.MemoryCacheEnabled
	config.MemoryCacheEnabled = false
	t.Cleanup(func() {
		config.MemoryCacheEnabled = originalMemoryCache
		cleanup()
	})
	return db
}

// createLiveTestUser stores an enabled user in the default group. Parameters:
// t is the test handle, db the database and id the user id. Returns: the user.
func createLiveTestUser(t *testing.T, db *gorm.DB, id int) *model.User {
	t.Helper()
	user := &model.User{
		Id:       id,
		Username: "live-user",
		Password: "hashed",
		Group:    "default",
		Status:   model.UserStatusEnabled,
	}
	require.NoError(t, db.Create(user).Error)
	return user
}

// createLiveTestChannel stores a channel in the default group and indexes its
// abilities. Parameters: t is the test handle, db the database, id the channel
// id, channelType its type, models its CSV model list, priority its priority
// and cfg its JSON config ("" for none). Returns: the stored channel.
func createLiveTestChannel(t *testing.T, db *gorm.DB, id, channelType int, models string, priority int64, cfg string) *model.Channel {
	t.Helper()
	channel := &model.Channel{
		Id:       id,
		Name:     "live-channel",
		Type:     channelType,
		Key:      "sk-live-fixture",
		Models:   models,
		Group:    "default",
		Status:   model.ChannelStatusEnabled,
		Priority: &priority,
		Config:   cfg,
	}
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, channel.AddAbilities())
	return channel
}

// newLiveRequestContext builds a gin context for a Live request with the
// identity TokenAuth would have bound. Parameters: t is the test handle, target
// the request URL, upgrade whether to send WebSocket upgrade headers and userId
// the authenticated user. Returns: the context and its recorder.
func newLiveRequestContext(t *testing.T, target string, upgrade bool, userId int) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if upgrade {
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	gmw.SetLogger(c, logger.Logger)
	c.Set(ctxkey.Id, userId)
	c.Set(ctxkey.TokenId, 900)
	return c, rec
}

// TestGetRequestModelLive verifies that a Live handshake needs no model while a
// query hint is honoured, and that Realtime keeps requiring one.
// Parameters: t is the test handle.
func TestGetRequestModelLive(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)

	cases := []struct {
		target string
		want   string
	}{
		{"/v1/live/sessions", ""},
		{"/v1/live/sessions?model=" + liveTestModel, liveTestModel},
		{"/v1/live/sessions?model=%20" + liveTestModel + "%20", liveTestModel},
		{"/v1/live/sessions?model=%20%20", ""},
	}
	for _, tc := range cases {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, tc.target, nil)
		got, err := getRequestModel(c)
		require.NoError(t, err, tc.target)
		require.Equal(t, tc.want, got, tc.target)
		require.False(t, shouldCheckModel(c), "a Live handshake must not require a model: %s", tc.target)
	}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	_, err := getRequestModel(c)
	require.Error(t, err, "Realtime must keep requiring a query model")
	require.True(t, shouldCheckModel(c))
}

// TestDistributeDefersModelLessLiveHandshake verifies that a model-less,
// unpinned Live WebSocket handshake reaches its handler without a channel and
// with the deferred-selection flag set. Parameters: t is the test handle.
func TestDistributeDefersModelLessLiveHandshake(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 801)
	createLiveTestChannel(t, db, 811, channeltype.OpenAI, liveTestModel, 100, "")

	handlerRan := false
	engine := gin.New()
	engine.GET("/v1/live/sessions", func(c *gin.Context) {
		gmw.SetLogger(c, logger.Logger)
		c.Set(ctxkey.Id, user.Id)
		c.Set(ctxkey.TokenId, 901)
		c.Next()
	}, Distribute(), func(c *gin.Context) {
		handlerRan = true
		require.True(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))
		require.Zero(t, c.GetInt(ctxkey.ChannelId), "no channel may be selected before session.start")
		_, hasChannel := c.Get(ctxkey.ChannelModel)
		require.False(t, hasChannel)
		require.Equal(t, "default", c.GetString(ctxkey.Group), "the group must still be resolved for later selection")
		c.Status(http.StatusSwitchingProtocols)
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/live/sessions", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	require.True(t, handlerRan, "Distribute must continue the chain for a deferred Live handshake")
	require.Equal(t, http.StatusSwitchingProtocols, rec.Code)
}

// TestDistributeRejectsModelLessLiveWithoutUpgrade verifies that a model-less
// Live request that is not a WebSocket upgrade is refused with HTTP 400 instead
// of a misleading channel error. Parameters: t is the test handle.
func TestDistributeRejectsModelLessLiveWithoutUpgrade(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 802)
	createLiveTestChannel(t, db, 812, channeltype.OpenAI, liveTestModel, 100, "")

	c, rec := newLiveRequestContext(t, "/v1/live/sessions", false, user.Id)
	Distribute()(c)

	require.True(t, c.IsAborted())
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "WebSocket")
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))
}

// TestDistributeLiveQueryHintSelectsLiveChannel verifies that a Live handshake
// with a ?model= hint keeps the normal selection path and skips channels that
// do not serve the live endpoint, even at a higher priority.
// Parameters: t is the test handle.
func TestDistributeLiveQueryHintSelectsLiveChannel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 803)
	createLiveTestChannel(t, db, 813, channeltype.OpenAICompatible, liveTestModel, 300, "")
	createLiveTestChannel(t, db, 814, channeltype.OpenAI, liveTestModel, 200, `{"supported_endpoints": ["realtime"]}`)
	live := createLiveTestChannel(t, db, 815, channeltype.OpenAI, liveTestModel, 100, "")

	c, _ := newLiveRequestContext(t, "/v1/live/sessions?model="+liveTestModel, true, user.Id)
	c.Set(ctxkey.RequestModel, liveTestModel) // as TokenAuth records the hint
	Distribute()(c)

	require.False(t, c.IsAborted())
	require.Equal(t, live.Id, c.GetInt(ctxkey.ChannelId))
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))
}

// TestSelectLiveSessionChannelSelectsLiveChannel verifies the happy path: the
// session model is authorized, the live-capable channel is selected and bound,
// and the deferred flag is cleared. Parameters: t is the test handle.
func TestSelectLiveSessionChannelSelectsLiveChannel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	createLiveTestChannel(t, db, 821, channeltype.OpenAICompatible, liveTestModel, 300, "")
	createLiveTestChannel(t, db, 822, channeltype.OpenAI, "gpt-live-1", 200, "")
	live := createLiveTestChannel(t, db, 823, channeltype.OpenAI, liveTestModel+",gpt-live-1", 100, "")

	c, rec := newLiveRequestContext(t, "/v1/live/sessions", true, 804)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.AvailableModels, "gpt-live-1,"+liveTestModel)
	c.Set(ctxkey.LiveDeferredChannelSelection, true)

	require.NoError(t, SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, nil))
	require.Equal(t, live.Id, c.GetInt(ctxkey.ChannelId))
	require.Equal(t, channeltype.OpenAI, c.GetInt(ctxkey.Channel))
	require.Equal(t, liveTestModel, c.GetString(ctxkey.RequestModel))
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))
	require.Equal(t, "Bearer "+live.Key, c.Request.Header.Get("Authorization"))
	require.False(t, c.IsAborted(), "selection must never touch the hijacked response")
	require.Zero(t, rec.Body.Len())
}

// TestSelectLiveSessionChannelRejectsInvalidModel verifies that an empty or
// padded session model and a model outside the token allow-list are refused
// before any channel is bound. Parameters: t is the test handle.
func TestSelectLiveSessionChannelRejectsInvalidModel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	createLiveTestChannel(t, db, 831, channeltype.OpenAI, liveTestModel, 100, "")

	for _, requested := range []string{"", "   ", " " + liveTestModel} {
		c, _ := newLiveRequestContext(t, "/v1/live/sessions", true, 805)
		c.Set(ctxkey.Group, "default")
		err := SelectLiveSessionChannel(c, requested, relaymode.Live, nil)
		require.Error(t, err, "%q", requested)
		require.Equal(t, errkind.InvalidRequest, errkind.Of(err), "%q", requested)
		require.Zero(t, c.GetInt(ctxkey.ChannelId))
	}

	c, rec := newLiveRequestContext(t, "/v1/live/sessions", true, 805)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.AvailableModels, "gpt-live-1")
	c.Set(ctxkey.LiveDeferredChannelSelection, true)
	err := SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, nil)
	require.Error(t, err)
	require.Equal(t, errkind.Forbidden, errkind.Of(err))
	require.Contains(t, err.Error(), "does not have permission to use the model: "+liveTestModel)
	require.Zero(t, c.GetInt(ctxkey.ChannelId))
	require.True(t, c.GetBool(ctxkey.LiveDeferredChannelSelection), "a refused session stays unbound")
	require.Zero(t, rec.Body.Len())
}

// TestSelectLiveSessionChannelNoChannel verifies the configuration error when
// no live-capable channel serves the model in the caller's group.
// Parameters: t is the test handle.
func TestSelectLiveSessionChannelNoChannel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	// Serves the model but not the live endpoint, at every priority tier.
	createLiveTestChannel(t, db, 841, channeltype.Azure, liveTestModel, 200, "")
	createLiveTestChannel(t, db, 842, channeltype.OpenAI, liveTestModel, 100, `{"supported_endpoints": ["realtime"]}`)

	c, rec := newLiveRequestContext(t, "/v1/live/sessions", true, 806)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.LiveDeferredChannelSelection, true)

	err := SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, nil)
	require.Error(t, err)
	require.Equal(t, errkind.Config, errkind.Of(err))
	require.Equal(t, "No available channels for Model "+liveTestModel+" under Group default", err.Error())
	require.Zero(t, c.GetInt(ctxkey.ChannelId))
	require.Zero(t, rec.Body.Len())
}

// TestSelectLiveSessionChannelPinnedChannel verifies the admin-pinned path:
// an eligible pinned channel is bound even when it is not the highest priority,
// and unknown, disabled, model-incompatible or live-incapable pinned channels
// are refused with the matching error kind. Parameters: t is the test handle.
func TestSelectLiveSessionChannelPinnedChannel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	createLiveTestChannel(t, db, 851, channeltype.OpenAI, liveTestModel, 300, "")
	pinned := createLiveTestChannel(t, db, 852, channeltype.OpenAI, liveTestModel, 100, "")
	otherModel := createLiveTestChannel(t, db, 853, channeltype.OpenAI, "gpt-live-1", 100, "")
	noLive := createLiveTestChannel(t, db, 854, channeltype.OpenAI, liveTestModel, 100, `{"supported_endpoints": ["realtime"]}`)
	disabled := createLiveTestChannel(t, db, 855, channeltype.OpenAI, liveTestModel, 100, "")
	require.NoError(t, db.Model(disabled).Update("status", model.ChannelStatusManuallyDisabled).Error)

	c, _ := newLiveRequestContext(t, "/v1/live/sessions", true, 807)
	c.Set(ctxkey.Group, "default")
	c.Set(ctxkey.SpecificChannelId, pinned.Id)
	c.Set(ctxkey.LiveDeferredChannelSelection, true)
	require.NoError(t, SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, nil))
	require.Equal(t, pinned.Id, c.GetInt(ctxkey.ChannelId))
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))

	cases := []struct {
		name      string
		channelId int
		kind      errkind.Kind
	}{
		{"unknown", 999, errkind.InvalidRequest},
		{"disabled", disabled.Id, errkind.Config},
		{"unsupported model", otherModel.Id, errkind.InvalidRequest},
		{"no live endpoint", noLive.Id, errkind.InvalidRequest},
	}
	for _, tc := range cases {
		c, rec := newLiveRequestContext(t, "/v1/live/sessions", true, 807)
		c.Set(ctxkey.Group, "default")
		c.Set(ctxkey.SpecificChannelId, tc.channelId)
		err := SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, nil)
		require.Error(t, err, tc.name)
		require.Equal(t, tc.kind, errkind.Of(err), tc.name)
		require.Zero(t, c.GetInt(ctxkey.ChannelId), tc.name)
		require.Zero(t, rec.Body.Len(), tc.name)
	}
}

// serveLiveHandshake sends one Live WebSocket handshake through Distribute and
// ChannelRateLimit, then selects the channel the way the Live handler does: a
// deferred handshake is bound by SelectLiveSessionChannel with sessionModel, and
// an already routed one must name the routed model. Parameters: t is the test
// handle, target the request URL, pinnedChannel the admin-pinned channel id (0
// for none), userId the authenticated user and sessionModel the session.start
// model. Returns: the context the handler saw (nil when a middleware refused the
// request), the handler's selection error and the HTTP recorder.
func serveLiveHandshake(t *testing.T, target string, pinnedChannel, userId int, sessionModel string) (*gin.Context, error, *httptest.ResponseRecorder) {
	t.Helper()
	var seen *gin.Context
	var selectErr error
	engine := gin.New()
	engine.GET("/v1/live/sessions", func(c *gin.Context) {
		gmw.SetLogger(c, logger.Logger)
		c.Set(ctxkey.Id, userId)
		c.Set(ctxkey.TokenId, 905)
		c.Set(ctxkey.RequestModel, c.Query("model")) // as TokenAuth records the hint
		if pinnedChannel != 0 {
			c.Set(ctxkey.SpecificChannelId, pinnedChannel)
		}
		c.Next()
	}, Distribute(), ChannelRateLimit(), func(c *gin.Context) {
		seen = c.Copy()
		if c.GetBool(ctxkey.LiveDeferredChannelSelection) || c.GetInt(ctxkey.ChannelId) == 0 {
			selectErr = SelectLiveSessionChannel(c, sessionModel, relaymode.Live, nil)
		} else if routed := c.GetString(ctxkey.RequestModel); routed != sessionModel {
			selectErr = errkind.InvalidRequestErr(errors.Errorf("session.start model %q does not match the routed model %q", sessionModel, routed))
		}
		seen = c.Copy()
	})

	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	return seen, selectErr, rec
}

// TestDistributeDefersModelLessPinnedLiveHandshake verifies that an admin-pinned
// Live handshake without a query model accepts the model named by session.start:
// the pinned channel is validated and bound only once that model is known.
// Parameters: t is the test handle.
func TestDistributeDefersModelLessPinnedLiveHandshake(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 871)
	createLiveTestChannel(t, db, 872, channeltype.OpenAI, liveTestModel, 300, "")
	pinned := createLiveTestChannel(t, db, 873, channeltype.OpenAI, liveTestModel, 100, "")
	disabled := createLiveTestChannel(t, db, 874, channeltype.OpenAI, liveTestModel, 100, "")
	require.NoError(t, db.Model(disabled).Update("status", model.ChannelStatusManuallyDisabled).Error)

	c, err, rec := serveLiveHandshake(t, "/v1/live/sessions", pinned.Id, user.Id, liveTestModel)
	require.NotNil(t, c, "the pinned handshake must reach its handler: %s", rec.Body)
	require.NoError(t, err, "a valid session.start model must not be refused as a mismatch")
	require.Equal(t, pinned.Id, c.GetInt(ctxkey.ChannelId), "the pin must win over a higher-priority channel")
	require.Equal(t, liveTestModel, c.GetString(ctxkey.RequestModel))
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))

	c, err, _ = serveLiveHandshake(t, "/v1/live/sessions", pinned.Id, user.Id, "gpt-live-1")
	require.NotNil(t, c)
	require.Equal(t, errkind.InvalidRequest, errkind.Of(err), "%v", err)
	require.Contains(t, err.Error(), "does not support the requested model: gpt-live-1")
	require.Zero(t, c.GetInt(ctxkey.ChannelId))

	c, err, _ = serveLiveHandshake(t, "/v1/live/sessions", disabled.Id, user.Id, liveTestModel)
	require.NotNil(t, c)
	require.Equal(t, errkind.Config, errkind.Of(err), "%v", err)
	require.Zero(t, c.GetInt(ctxkey.ChannelId))
}

// TestDistributePinnedLiveQueryHint verifies that a pinned Live handshake with a
// ?model= hint keeps binding the pinned channel before the upgrade, and still
// refuses a hint the pinned channel does not serve with HTTP 400.
// Parameters: t is the test handle.
func TestDistributePinnedLiveQueryHint(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 875)
	createLiveTestChannel(t, db, 876, channeltype.OpenAI, liveTestModel+",gpt-live-1", 300, "")
	pinned := createLiveTestChannel(t, db, 877, channeltype.OpenAI, liveTestModel, 100, "")

	c, _ := newLiveRequestContext(t, "/v1/live/sessions?model="+liveTestModel, true, user.Id)
	c.Set(ctxkey.RequestModel, liveTestModel)
	c.Set(ctxkey.SpecificChannelId, pinned.Id)
	Distribute()(c)
	require.False(t, c.IsAborted())
	require.Equal(t, pinned.Id, c.GetInt(ctxkey.ChannelId))
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))

	c, rec := newLiveRequestContext(t, "/v1/live/sessions?model=gpt-live-1", true, user.Id)
	c.Set(ctxkey.RequestModel, "gpt-live-1")
	c.Set(ctxkey.SpecificChannelId, pinned.Id)
	Distribute()(c)
	require.True(t, c.IsAborted())
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "does not support the requested model: gpt-live-1")
}
