package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
)

// TestChannelLiveWebhookSecretIsWriteOnly drives the channel API through the life of a
// webhook secret: it can be set, replaced and removed, an edit that does not name it keeps
// it, and no answer or log entry ever contains it.
func TestChannelLiveWebhookSecretIsWriteOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fixture, cleanup := setupUUIDContractTestEnvironment(t)
	t.Cleanup(cleanup)
	core, logs := observer.New(zapcore.DebugLevel)
	captured, err := glog.New(glog.WithName("channel-secret"), glog.WithLevel(glog.LevelDebug),
		glog.WithZapOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core })))
	require.NoError(t, err)
	previous := logger.Logger
	logger.Logger = captured
	t.Cleanup(func() { logger.Logger = previous })

	router := gin.New()
	router.Use(func(c *gin.Context) { gmw.SetLogger(c, captured); c.Next() })
	router.GET("/api/channel/", GetAllChannels)
	router.GET("/api/channel/search", SearchChannels)
	router.GET("/api/channel/:id", GetChannel)
	router.GET("/api/channel/pricing/:id", GetChannelPricing)
	router.POST("/api/channel/", AddChannel)
	router.POST("/api/channel/:id/duplicate", DuplicateChannel)
	router.PUT("/api/channel/", UpdateChannel)
	router.PUT("/api/channel/pricing/:id", UpdateChannelPricing)
	router.GET("/api/debug/channels", DebugAllChannelModelConfigs)

	secrets := []string{"whsec_Zmlyc3Qtd2ViaG9vay1zZWNyZXQtdmFsdWUh", "whsec_c2Vjb25kLXdlYmhvb2stc2VjcmV0LXZhbHVl", "raw-webhook-secret-with-enough-bytes", "too-short-secret"}
	call := func(method, path, body string) (string, bool) {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		var outcome struct {
			Success bool `json:"success"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &outcome), recorder.Body.String())
		for _, secret := range secrets {
			require.NotContains(t, recorder.Body.String(), strings.TrimPrefix(secret, "whsec_"), "%s %s", method, path)
		}
		return recorder.Body.String(), outcome.Success
	}
	id := fixture.channel.UUID
	put := func(config string, extra string) (string, bool) {
		t.Helper()
		encoded, err := json.Marshal(config)
		require.NoError(t, err)
		return call(http.MethodPut, "/api/channel/", `{"uuid":"`+id+`","name":"uuid-contract-channel","type":1,"models":"gpt-4o","config":`+string(encoded)+extra+`}`)
	}
	stored := func() string {
		t.Helper()
		var channel model.Channel
		require.NoError(t, model.DB.First(&channel, fixture.channel.Id).Error)
		config, err := channel.LoadConfig()
		require.NoError(t, err)
		return config.LiveWebhookSecret
	}
	reads := func(set bool) {
		t.Helper()
		for _, path := range []string{"/api/channel/", "/api/channel/search?keyword=uuid-contract", "/api/channel/" + id} {
			body, ok := call(http.MethodGet, path, "")
			require.True(t, ok, path)
			require.Equal(t, set, strings.Contains(body, `"live_webhook_secret_set":true`), "%s: %s", path, body)
		}
		for _, path := range []string{"/api/channel/pricing/" + id, "/api/debug/channels"} {
			_, ok := call(http.MethodGet, path, "")
			require.True(t, ok, path)
		}
	}

	reads(false)
	body, ok := put(`{"region":"r1","live_webhook_secret":"`+secrets[0]+`"}`, "")
	require.True(t, ok, body)
	require.Contains(t, body, `"live_webhook_secret_set":true`)
	require.Equal(t, secrets[0], stored())
	reads(true)

	// Editors that send back what they read, clear other settings or change the tool
	// policy keep the secret.
	for _, edit := range [][2]string{{`{"region":"r1"}`, ""}, {`{}`, ""}, {``, ""}, {`{"region":"r2"}`, `,"tooling":"{\"whitelist\":[\"code_interpreter\"]}"`}} {
		body, ok = put(edit[0], edit[1])
		require.True(t, ok, body)
		require.Equal(t, secrets[0], stored(), edit[0])
	}
	body, ok = call(http.MethodPut, "/api/channel/pricing/"+id, `{"tooling":"{\"whitelist\":[\"web_search\"]}"}`)
	require.True(t, ok, body)
	require.Equal(t, secrets[0], stored())

	body, ok = put(`{"region":"r2","live_webhook_secret":"`+secrets[3]+`"}`, "")
	require.False(t, ok, "an unusable secret is refused: %s", body)
	require.Equal(t, secrets[0], stored())
	body, ok = put(`{"live_webhook_secret":5}`, "")
	require.False(t, ok, body)

	body, ok = put(`{"region":"r2","live_webhook_secret":" `+secrets[2]+` "}`, `,"tooling":"{\"whitelist\":[\"code_interpreter\"]}"`)
	require.True(t, ok, body)
	require.Equal(t, secrets[2], stored(), "surrounding space is dropped")

	// A copy has its own webhook URL, so the provider signs its events with another secret.
	_, ok = call(http.MethodPost, "/api/channel/"+id+"/duplicate", "")
	require.True(t, ok)
	var duplicate model.Channel
	require.NoError(t, model.DB.Order("id desc").First(&duplicate).Error)
	require.NotEqual(t, fixture.channel.Id, duplicate.Id)
	require.NotContains(t, duplicate.Config, "live_webhook_secret")
	require.Contains(t, duplicate.Config, "r2")

	for _, removal := range []string{`{"live_webhook_secret":""}`, `{"region":"r3","live_webhook_secret":null}`} {
		body, ok = put(`{"live_webhook_secret":"`+secrets[1]+`"}`, "")
		require.True(t, ok, body)
		require.Equal(t, secrets[1], stored())
		body, ok = put(removal, `,"tooling":"{\"whitelist\":[\"code_interpreter\"]}"`)
		require.True(t, ok, body)
		require.Empty(t, stored(), removal)
		reads(false)
	}
	body, ok = call(http.MethodPost, "/api/channel/", `{"name":"created-with-secret","type":1,"models":"gpt-4o","config":"{\"live_webhook_secret\":\"`+secrets[1]+`\"}"}`)
	require.True(t, ok, body)
	var created model.Channel
	require.NoError(t, model.DB.Where("name = ?", "created-with-secret").First(&created).Error)
	config, err := created.LoadConfig()
	require.NoError(t, err)
	require.Equal(t, secrets[1], config.LiveWebhookSecret)

	for _, entry := range logs.All() {
		raw, err := json.Marshal(entry.ContextMap())
		require.NoError(t, err)
		for _, secret := range secrets {
			require.NotContains(t, entry.Message+string(raw), strings.TrimPrefix(secret, "whsec_"))
		}
	}
}
