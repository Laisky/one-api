package middleware

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// liveWebRTCTestBody is a valid GPT-Live WebRTC session-creation body.
const liveWebRTCTestBody = `{"session":{"model":"` + liveTestModel + `","instructions":"hi"},"transport":{"type":"webrtc","sdp":"v=0\r\n"}}`

// newLiveWebRTCRequestContext builds a gin context for a request with the given
// method, path, Content-Type and body. Parameters: t is the test handle and the
// remaining arguments describe the request. Returns: the context and recorder.
func newLiveWebRTCRequestContext(t *testing.T, method, path, contentType, body string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = req
	gmw.SetLogger(c, logger.Logger)
	return c, rec
}

// TestGetRequestModelLiveWebRTCSessionCreate verifies that POST
// /v1/live/sessions reads session.model from the JSON body, leaves the body
// readable for the handler, and requires model validation.
// Parameters: t is the test handle.
func TestGetRequestModelLiveWebRTCSessionCreate(t *testing.T) {
	t.Parallel()

	for _, contentType := range []string{"application/json", "application/json; charset=utf-8", ""} {
		c, _ := newLiveWebRTCRequestContext(t, http.MethodPost, "/v1/live/sessions", contentType, liveWebRTCTestBody)
		got, err := getRequestModel(c)
		require.NoError(t, err, contentType)
		require.Equal(t, liveTestModel, got, contentType)
		require.True(t, shouldCheckModel(c), "WebRTC session creation must enforce the token allow-list")

		remaining, err := io.ReadAll(c.Request.Body)
		require.NoError(t, err)
		require.Equal(t, liveWebRTCTestBody, string(remaining), "the handler must still read the full body")
		cached, err := common.GetRequestBody(c)
		require.NoError(t, err)
		require.Equal(t, liveWebRTCTestBody, string(cached))
	}
}

// TestGetRequestModelLiveWebRTCSessionCreateRejects verifies that a WebRTC
// session-creation body without a usable session.model, a non-JSON body and a
// body whose model keys decoders would read differently are all refused.
// Parameters: t is the test handle.
func TestGetRequestModelLiveWebRTCSessionCreateRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		contentType string
		body        string
		wantMessage string
	}{
		{"empty body", "application/json", "", ""},
		{"no session", "application/json", `{"transport":{"type":"webrtc","sdp":"v=0"}}`, "must specify session.model"},
		{"null session", "application/json", `{"session":null}`, "must specify session.model"},
		{"no model", "application/json", `{"session":{"instructions":"hi"}}`, "must specify session.model"},
		{"blank model", "application/json", `{"session":{"model":"   "}}`, "must specify session.model"},
		{"padded model", "application/json", `{"session":{"model":" ` + liveTestModel + `"}}`, "leading or trailing whitespace"},
		{"numeric model", "application/json", `{"session":{"model":5}}`, ""},
		{"string session", "application/json", `{"session":"` + liveTestModel + `"}`, "session must be a JSON object"},
		{"array body", "application/json", `[{"session":{"model":"` + liveTestModel + `"}}]`, ""},
		{"truncated JSON", "application/json", `{"session":{"model":"`, ""},
		{"sdp body", "application/sdp", "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\n", "requires a JSON body"},
		{"form body", "application/x-www-form-urlencoded", "model=" + liveTestModel, "requires a JSON body"},
		{"json labeled as form", "application/x-www-form-urlencoded", liveWebRTCTestBody, "requires a JSON body"},
		{"case-folded model key", "application/json", `{"session":{"Model":"` + liveTestModel + `"}}`, "ambiguous"},
		{"duplicate model key", "application/json", `{"session":{"model":"gpt-live-1","MODEL":"` + liveTestModel + `"}}`, "ambiguous"},
		{"duplicate session key", "application/json", `{"session":{"model":"gpt-live-1"},"Session":{"model":"` + liveTestModel + `"}}`, "ambiguous"},
	}
	for _, tc := range cases {
		c, _ := newLiveWebRTCRequestContext(t, http.MethodPost, "/v1/live/sessions", tc.contentType, tc.body)
		got, err := getRequestModel(c)
		require.Error(t, err, tc.name)
		require.Empty(t, got, tc.name)
		if tc.wantMessage != "" {
			require.Contains(t, err.Error(), tc.wantMessage, tc.name)
		}
		require.True(t, shouldCheckModel(c), "TokenAuth must turn the error into a 400: %s", tc.name)
	}
}

// TestLiveWebRTCSessionCreateScope verifies that only a POST on exactly
// /v1/live/sessions or /v1/live/connections reads the body model: the WebSocket handshake keeps its
// optional query model and no model check, and other Live paths are untouched.
// Parameters: t is the test handle.
func TestLiveWebRTCSessionCreateScope(t *testing.T) {
	t.Parallel()

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/live/sessions"},
		{http.MethodPut, "/v1/live/sessions"},
		{http.MethodPost, "/v1/live/sessions/"},
		{http.MethodPost, "/v1/live/sessions/sess_123/fork"},
		{http.MethodGet, "/v1/live/connections"},
		{http.MethodPost, "/v1/live/connections/conn_123"},
		{http.MethodPost, "/v1/live/webhooks/018f0000-0000-7000-8000-000000009703"},
	}
	for _, tc := range cases {
		label := tc.method + " " + tc.path
		c, _ := newLiveWebRTCRequestContext(t, tc.method, tc.path, "application/sdp", "v=0\r\n")
		require.False(t, isLiveWebRTCSessionCreate(c), label)
		require.False(t, shouldCheckModel(c), label)
		got, err := getRequestModel(c)
		require.NoError(t, err, label)
		require.Empty(t, got, label)
	}

	require.False(t, isLiveWebRTCSessionCreate(nil))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.False(t, isLiveWebRTCSessionCreate(c), "a context without a request is not a session creation")
}

// TestDistributeLiveWebRTCSessionCreateSelectsLiveChannel verifies that WebRTC
// session creation with a body model takes the normal selection path, skips
// channels that do not serve the live endpoint even at a higher priority, and
// never defers selection. Parameters: t is the test handle.
func TestDistributeLiveWebRTCSessionCreateSelectsLiveChannel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 861)
	createLiveTestChannel(t, db, 862, channeltype.OpenAICompatible, liveTestModel, 300, "")
	createLiveTestChannel(t, db, 863, channeltype.OpenAI, liveTestModel, 200, `{"supported_endpoints": ["realtime"]}`)
	live := createLiveTestChannel(t, db, 864, channeltype.OpenAI, liveTestModel, 100, "")

	handlerRan := false
	engine := gin.New()
	engine.POST("/v1/live/sessions", func(c *gin.Context) {
		gmw.SetLogger(c, logger.Logger)
		c.Set(ctxkey.Id, user.Id)
		c.Set(ctxkey.TokenId, 902)
		c.Set(ctxkey.RequestModel, liveTestModel) // as TokenAuth records session.model
		c.Next()
	}, Distribute(), func(c *gin.Context) {
		handlerRan = true
		require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection), "a session creation with a model must not defer selection")
		require.Equal(t, live.Id, c.GetInt(ctxkey.ChannelId))
		require.Equal(t, channeltype.OpenAI, c.GetInt(ctxkey.Channel))
		require.Equal(t, "Bearer "+live.Key, c.Request.Header.Get("Authorization"))
		c.Status(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/live/sessions", strings.NewReader(liveWebRTCTestBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	require.True(t, handlerRan, rec.Body.String())
	require.Equal(t, http.StatusNoContent, rec.Code)
}

// TestDistributeLiveWebRTCSessionCreateWithoutLiveChannel verifies that WebRTC
// session creation is refused with the configuration error when no channel
// serves the live endpoint for the model. Parameters: t is the test handle.
func TestDistributeLiveWebRTCSessionCreateWithoutLiveChannel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 865)
	createLiveTestChannel(t, db, 866, channeltype.Azure, liveTestModel, 200, "")
	createLiveTestChannel(t, db, 867, channeltype.OpenAI, liveTestModel, 100, `{"supported_endpoints": ["realtime"]}`)

	c, rec := newLiveWebRTCRequestContext(t, http.MethodPost, "/v1/live/sessions", "application/json", liveWebRTCTestBody)
	c.Set(ctxkey.Id, user.Id)
	c.Set(ctxkey.TokenId, 903)
	c.Set(ctxkey.RequestModel, liveTestModel)
	Distribute()(c)

	require.True(t, c.IsAborted())
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), "No available channels for Model "+liveTestModel)
	require.Zero(t, c.GetInt(ctxkey.ChannelId))
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))
}

// TestDistributeRejectsModelLessLiveWebRTCSessionCreate verifies that a WebRTC
// session creation that reaches Distribute without a model is refused with
// HTTP 400 naming session.model, instead of being deferred like a WebSocket
// handshake. Parameters: t is the test handle.
func TestDistributeRejectsModelLessLiveWebRTCSessionCreate(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	user := createLiveTestUser(t, db, 868)
	createLiveTestChannel(t, db, 869, channeltype.OpenAI, liveTestModel, 100, "")

	c, rec := newLiveWebRTCRequestContext(t, http.MethodPost, "/v1/live/sessions", "application/json", `{"session":{}}`)
	c.Set(ctxkey.Id, user.Id)
	c.Set(ctxkey.TokenId, 904)
	Distribute()(c)

	require.True(t, c.IsAborted())
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "session.model")
	require.False(t, c.GetBool(ctxkey.LiveDeferredChannelSelection))
	require.Zero(t, c.GetInt(ctxkey.ChannelId))
}

// TestTokenAuthLiveWebRTCSessionCreateModelAllowList verifies that TokenAuth
// enforces the token model allow-list with session.model of a WebRTC
// session-creation body, rejects a body without a usable model, and hands an
// allowed request to the handler with the model recorded and the body intact.
// Parameters: t is the test handle.
func TestTokenAuthLiveWebRTCSessionCreateModelAllowList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := securityOwnerDB(t, false)
	require.NoError(t, db.Model(&dbmodel.Token{}).Where("id = ?", 1).Update("models", "gpt-live-1").Error)

	send := func(contentType, body string) (*httptest.ResponseRecorder, bool) {
		handlerRan := false
		engine := gin.New()
		engine.Use(TokenAuth())
		engine.POST("/v1/live/sessions", func(c *gin.Context) {
			handlerRan = true
			require.Equal(t, "gpt-live-1", c.GetString(ctxkey.RequestModel))
			require.Equal(t, "gpt-live-1", c.GetString(ctxkey.AvailableModels))
			remaining, err := io.ReadAll(c.Request.Body)
			require.NoError(t, err)
			require.Equal(t, body, string(remaining), "the handler must receive the full body")
			c.Status(http.StatusNoContent)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/live/sessions", strings.NewReader(body))
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		req.Header.Set("Authorization", "Bearer sk-admintoken")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec, handlerRan
	}

	rec, ran := send("application/json", liveWebRTCTestBody)
	require.False(t, ran, "a model outside the allow-list must not reach the handler")
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "does not have permission to use the model: "+liveTestModel)

	allowed := `{"session":{"model":"gpt-live-1"},"transport":{"type":"webrtc","sdp":"v=0\r\n"}}`
	rec, ran = send("application/json", allowed)
	require.True(t, ran, rec.Body.String())
	require.Equal(t, http.StatusNoContent, rec.Code)

	for _, tc := range []struct{ contentType, body string }{
		{"application/json", `{"transport":{"type":"webrtc","sdp":"v=0"}}`},
		{"application/json", `{"session":{"model":""}}`},
		{"application/json", `{"session":{"model":"gpt-live-1","Model":"` + liveTestModel + `"}}`},
		{"application/sdp", "v=0\r\no=- 0 0 IN IP4 127.0.0.1\r\n"},
	} {
		rec, ran := send(tc.contentType, tc.body)
		require.False(t, ran, tc.body)
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", tc.body, rec.Body.String())
	}
}
