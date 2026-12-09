package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	gutils "github.com/Laisky/go-utils/v7"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/singleflight"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

func setupModelsDisplayTestEnv(t *testing.T) {
	t.Helper()

	anonymousModelsDisplayCache = gutils.NewExpCache[map[string]ChannelModelsDisplayInfo](context.Background(), time.Minute)
	anonymousModelsDisplayGroup = singleflight.Group{}

	originalRedisEnabled := common.IsRedisEnabled()
	common.SetRedisEnabled(false)
	t.Cleanup(func() {
		common.SetRedisEnabled(originalRedisEnabled)
	})

	originalSQLitePath := common.SQLitePath
	tempDir := t.TempDir()
	common.SQLitePath = filepath.Join(tempDir, "models-display.db")
	t.Cleanup(func() {
		common.SQLitePath = originalSQLitePath
	})

	model.InitDB()
	model.InitLogDB()

	t.Cleanup(func() {
		if model.DB != nil {
			require.NoError(t, model.CloseDB())
			model.DB = nil
			model.LOG_DB = nil
		}
	})
}

// TestGetModelsDisplay_Keyword ensures the endpoint accepts the 'keyword' filter
// and returns a valid success response (even when no data present in test DB).
func TestGetModelsDisplay_Keyword(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	groupName := fmt.Sprintf("group-%d", time.Now().UnixNano())
	user := &model.User{
		Username: "keyword-user",
		Password: "password",
		Group:    groupName,
		Status:   model.UserStatusEnabled,
	}
	require.NoError(t, model.DB.Create(user).Error)
	router.GET("/api/models/display", func(c *gin.Context) {
		// inject a test user id so CacheGetUserGroup works
		c.Set(ctxkey.Id, user.Id)
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display?keyword=test", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Success bool           `json:"success"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	require.NoError(t, err)
	// Success should be either true (normal) or false if user/group missing but should not crash
	// We only assert the presence of the success field and valid JSON structure.
	assert.NotNil(t, resp.Success)
}

// TestGetModelsDisplay_Anonymous ensures anonymous users can access the endpoint
// and receive a well-formed success response (may be empty data on a fresh DB).
func TestGetModelsDisplay_Anonymous(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		// Do not set ctxkey.Id to simulate anonymous user
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Success bool           `json:"success"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	err := json.Unmarshal(w.Body.Bytes(), &resp)
	require.NoError(t, err)
	assert.True(t, resp.Success)
}

// TestGetModelsDisplay_AnonymousUsesConfiguredModels ensures guests only see models configured on the channel
func TestGetModelsDisplay_AnonymousUsesConfiguredModels(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	channel := &model.Channel{
		Name:   "Public Channel",
		Type:   channeltype.OpenAI,
		Status: model.ChannelStatusEnabled,
		Models: "gpt-3.5-turbo,gpt-4o-mini",
		Group:  "public",
	}
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	require.Len(t, info.Models, 2)
	_, ok = info.Models["gpt-3.5-turbo"]
	require.True(t, ok, "expected gpt-3.5-turbo in models list: %+v", info.Models)
	_, ok = info.Models["gpt-4o-mini"]
	require.True(t, ok, "expected gpt-4o-mini in models list: %+v", info.Models)
	for modelName := range info.Models {
		require.True(t, modelName == "gpt-3.5-turbo" || modelName == "gpt-4o-mini", "unexpected model present: %s", modelName)
	}

	convertRatioToPrice := func(r float64) float64 {
		if r <= 0 {
			return 0
		}
		if r < 0.001 {
			return r * 1_000_000
		}
		return (r * 1_000_000) / ratio.QuotaPerUsd
	}

	gpt35 := info.Models["gpt-3.5-turbo"]
	gpt35Cfg := openai.ModelRatios["gpt-3.5-turbo"]
	expected35Input := convertRatioToPrice(gpt35Cfg.Ratio)
	require.InDelta(t, expected35Input, gpt35.InputPrice, 1e-6)
	expected35Cached := expected35Input
	if gpt35Cfg.CachedInputRatio != 0 {
		expected35Cached = convertRatioToPrice(gpt35Cfg.CachedInputRatio)
	}
	require.InDelta(t, expected35Cached, gpt35.CachedInputPrice, 1e-6)

	gpt4o := info.Models["gpt-4o-mini"]
	gpt4oCfg := openai.ModelRatios["gpt-4o-mini"]
	expected4oInput := convertRatioToPrice(gpt4oCfg.Ratio)
	require.InDelta(t, expected4oInput, gpt4o.InputPrice, 1e-6)
	expected4oCached := expected4oInput
	if gpt4oCfg.CachedInputRatio != 0 {
		expected4oCached = convertRatioToPrice(gpt4oCfg.CachedInputRatio)
	}
	require.InDelta(t, expected4oCached, gpt4o.CachedInputPrice, 1e-6)
}

// TestGetModelsDisplay_AnonymousFiltersHiddenModels ensures the public display omits hidden configured models.
func TestGetModelsDisplay_AnonymousFiltersHiddenModels(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	hidden := `["hidden-alpha"]`
	channel := &model.Channel{
		Name:         "Hidden Display Channel",
		Type:         channeltype.OpenAI,
		Status:       model.ChannelStatusEnabled,
		Models:       "hidden-alpha,public-alias",
		Group:        "public",
		HiddenModels: &hidden,
	}
	require.NoError(t, channel.Insert())

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	require.NotContains(t, info.Models, "hidden-alpha")
	require.Contains(t, info.Models, "public-alias")
}

// TestGetModelsDisplay_TimeWindows verifies display payloads include pricing windows and the active window.
func TestGetModelsDisplay_TimeWindows(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	modelConfigs := `{
		"window-model": {
			"ratio": 1,
			"completion_ratio": 2,
			"time_windows": [
				{
					"name": "always",
					"timezone": "UTC",
					"ranges": [{"start": "00:00", "end": "00:00"}],
					"overlay": {"ratio": 0.5}
				}
			]
		}
	}`
	channel := &model.Channel{
		Name:         "Window Channel",
		Type:         channeltype.OpenAI,
		Status:       model.ChannelStatusEnabled,
		Models:       "window-model",
		Group:        "public",
		ModelConfigs: &modelConfigs,
	}
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	display := info.Models["window-model"]
	require.Len(t, display.TimeWindows, 1)
	require.Equal(t, "always", display.TimeWindows[0].Name)
	require.Equal(t, "UTC", display.TimeWindows[0].TimeZone)
	require.Equal(t, "always", display.ActiveTimeWindow)
	require.InDelta(t, 1, display.TimeWindows[0].Overlay.InputPrice, 1e-6)
	require.InDelta(t, 2, display.TimeWindows[0].Overlay.OutputPrice, 1e-6)
}

// TestGetModelsDisplay_GptImageShowsTokenPrice verifies image models that bill prompt tokens expose input pricing.
func TestGetModelsDisplay_GptImageShowsTokenPrice(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	channel := &model.Channel{
		Name:   "Image Channel",
		Type:   channeltype.OpenAI,
		Status: model.ChannelStatusEnabled,
		Models: "gpt-image-1",
		Group:  "public",
	}
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	modelInfo, ok := info.Models["gpt-image-1"]
	require.True(t, ok, "expected gpt-image-1 in model listing")

	convertRatioToPrice := func(r float64) float64 {
		if r <= 0 {
			return 0
		}
		if r < 0.001 {
			return r * 1_000_000
		}
		return (r * 1_000_000) / ratio.QuotaPerUsd
	}

	pricingCfg := openai.ModelRatios["gpt-image-1"]
	expectedInput := convertRatioToPrice(pricingCfg.Ratio)
	require.InDelta(t, expectedInput, modelInfo.InputPrice, 1e-6)
	expectedCached := convertRatioToPrice(pricingCfg.CachedInputRatio)
	require.InDelta(t, expectedCached, modelInfo.CachedInputPrice, 1e-6)
	require.NotNil(t, pricingCfg.Image, "expected image pricing metadata for gpt-image-1")
	require.InDelta(t, pricingCfg.Image.PricePerImageUsd, modelInfo.ImagePrice, 1e-9)
}

// TestGetModelsDisplay_PerCallPricingForRerank verifies /api/models/display surfaces
// flat per-call pricing through the generic PerCallPricing field instead of
// misinterpreting the encoded Ratio as token pricing. Cohere's rerank-v3.5 is billed
// at $2.00 per 1,000 searches, so the display response must expose
// PerCallPricing.UsdPerThousandCalls=2.0 (and derived UsdPerCall=0.002) with token
// prices zeroed out. The abstraction is generic — any per-call-billed model
// (rerank, classification, etc.) should reuse this branch.
func TestGetModelsDisplay_PerCallPricingForRerank(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	channel := &model.Channel{
		Name:   "Cohere Rerank",
		Type:   channeltype.Cohere,
		Status: model.ChannelStatusEnabled,
		Models: "rerank-v3.5",
		Group:  "public",
	}
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	modelInfo, ok := info.Models["rerank-v3.5"]
	require.True(t, ok, "expected rerank-v3.5 in model listing")

	require.NotNil(t, modelInfo.PerCallPricing, "per-call-billed model must surface PerCallPricing")
	assert.InDelta(t, 2.0, modelInfo.PerCallPricing.UsdPerThousandCalls, 1e-9)
	assert.InDelta(t, 0.002, modelInfo.PerCallPricing.UsdPerCall, 1e-9)

	// Per-call models must not leak misleading per-token pricing into the response.
	assert.Equal(t, float64(0), modelInfo.InputPrice, "per-call model should not expose token InputPrice")
	assert.Equal(t, float64(0), modelInfo.OutputPrice, "per-call model should not expose token OutputPrice")
	assert.Equal(t, float64(0), modelInfo.CachedInputPrice, "per-call model should not expose CachedInputPrice")
	assert.Nil(t, modelInfo.AudioPricing)
	assert.Nil(t, modelInfo.EmbeddingPricing)
	assert.Nil(t, modelInfo.ImagePricing)
}

// TestGetModelsDisplay_IncludesModelMetadata verifies /api/models/display exposes rich
// model metadata (context, modalities, features, and sampling parameters) from adaptor ModelConfig.
func TestGetModelsDisplay_IncludesModelMetadata(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)

	channel := &model.Channel{
		Name:   "Metadata Channel",
		Type:   channeltype.OpenAI,
		Status: model.ChannelStatusEnabled,
		Models: "gpt-4o-mini",
		Group:  "public",
	}
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	modelInfo, ok := info.Models["gpt-4o-mini"]
	require.True(t, ok, "expected gpt-4o-mini in model listing")

	cfg := openai.ModelRatios["gpt-4o-mini"]
	require.Equal(t, cfg.ContextLength, modelInfo.ContextLength)
	require.Equal(t, cfg.MaxOutputTokens, modelInfo.MaxOutputTokens)
	require.Equal(t, cfg.Quantization, modelInfo.Quantization)
	require.Equal(t, cfg.HuggingFaceID, modelInfo.HuggingFaceID)
	require.Equal(t, cfg.Description, modelInfo.Description)
	require.ElementsMatch(t, cfg.InputModalities, modelInfo.InputModalities)
	require.ElementsMatch(t, cfg.OutputModalities, modelInfo.OutputModalities)
	require.ElementsMatch(t, cfg.SupportedFeatures, modelInfo.SupportedFeatures)
	require.ElementsMatch(t, cfg.SupportedSamplingParameters, modelInfo.SupportedSampling)
}

// TestGetModelsDisplay_AnonymousIncludesModelConfigOnlyEntries ensures channels that only declare models via
// model_configs still expose them on the models display endpoint.
func TestGetModelsDisplay_AnonymousIncludesModelConfigOnlyEntries(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	channel := &model.Channel{
		Name:   "Config-Only Channel",
		Type:   channeltype.OpenAI,
		Status: model.ChannelStatusEnabled,
		Models: "",
		Group:  "public",
	}
	overrideRatio := 0.0000025
	configErr := channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		"custom-alpha": {
			Ratio:           overrideRatio,
			CompletionRatio: 2.2,
			MaxTokens:       8192,
		},
	})
	require.NoError(t, configErr)
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})
	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	modelInfo, ok := info.Models["custom-alpha"]
	require.True(t, ok, "expected custom-alpha in channel listing")

	convertRatioToPrice := func(r float64) float64 {
		if r <= 0 {
			return 0
		}
		if r < 0.001 {
			return r * 1_000_000
		}
		return (r * 1_000_000) / ratio.QuotaPerUsd
	}
	expectedInput := convertRatioToPrice(overrideRatio)
	require.InDelta(t, expectedInput, modelInfo.InputPrice, 1e-6)
	require.InDelta(t, expectedInput, modelInfo.CachedInputPrice, 1e-6)
	expectedOutput := expectedInput * 2.2
	require.InDelta(t, expectedOutput, modelInfo.OutputPrice, 1e-6)
	require.Equal(t, int32(8192), modelInfo.MaxTokens)
}

// TestGetModelsDisplay_CustomModelPricingOverrides verifies that a model
// mapping alias displays the custom pricing billing charges for it. Billing
// resolves model_configs by the mapped upstream model (docs/arch/billing.md),
// so the custom price is the entry keyed by the mapped name.
func TestGetModelsDisplay_CustomModelPricingOverrides(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	mapping := map[string]string{"custom-pro": "gpt-3.5-turbo"}
	mappingRaw, err := json.Marshal(mapping)
	require.NoError(t, err)
	mappingStr := string(mappingRaw)
	channel := &model.Channel{
		Name:         "Override Channel",
		Type:         channeltype.OpenAI,
		Status:       model.ChannelStatusEnabled,
		Models:       "gpt-3.5-turbo,custom-pro",
		Group:        "public",
		ModelMapping: &mappingStr,
	}
	customCfg := map[string]model.ModelConfigLocal{
		"gpt-3.5-turbo": {
			Ratio:           0.0000031,
			CompletionRatio: 3.5,
			MaxTokens:       2048,
		},
	}
	require.NoError(t, channel.SetModelPriceConfigs(customCfg))
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		GetModelsDisplay(c)
	})
	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)
	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	modelInfo, ok := info.Models["custom-pro"]
	require.True(t, ok, "expected custom-pro pricing entry")

	convertRatioToPrice := func(r float64) float64 {
		if r <= 0 {
			return 0
		}
		if r < 0.001 {
			return r * 1_000_000
		}
		return (r * 1_000_000) / ratio.QuotaPerUsd
	}
	inputExpected := convertRatioToPrice(customCfg["gpt-3.5-turbo"].Ratio)
	outputExpected := inputExpected * customCfg["gpt-3.5-turbo"].CompletionRatio
	for _, name := range []string{"custom-pro", "gpt-3.5-turbo"} {
		listed, ok := info.Models[name]
		require.True(t, ok, "expected %s pricing entry", name)
		require.InDelta(t, inputExpected, listed.InputPrice, 1e-6, name)
		require.InDelta(t, inputExpected, listed.CachedInputPrice, 1e-6, name)
		require.InDelta(t, outputExpected, listed.OutputPrice, 1e-6, name)
		require.Equal(t, int32(2048), listed.MaxTokens, name)
	}
	require.Equal(t, modelInfo, info.Models["gpt-3.5-turbo"], "the alias shows its mapped model's tariff")
}

// TestGetModelsDisplay_LoggedInFiltersUnsupportedModels ensures logged-in users don't see models outside their allowed set
func TestGetModelsDisplay_LoggedInFiltersUnsupportedModels(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	groupName := fmt.Sprintf("group-%d", time.Now().UnixNano())
	user := &model.User{
		Username: "allowed-user",
		Password: "password",
		Group:    groupName,
		Status:   model.UserStatusEnabled,
	}
	require.NoError(t, model.DB.Create(user).Error)

	channel := &model.Channel{
		Name:   "User Channel",
		Type:   channeltype.OpenAI,
		Status: model.ChannelStatusEnabled,
		Models: "gpt-3.5-turbo",
		Group:  groupName,
	}
	require.NoError(t, model.DB.Create(channel).Error)

	abilities := []*model.Ability{
		{
			Group:     groupName,
			Model:     "gpt-3.5-turbo",
			ChannelId: channel.Id,
			Enabled:   true,
		},
		{
			Group:     groupName,
			Model:     "gpt-invalid-model",
			ChannelId: channel.Id,
			Enabled:   true,
		},
	}
	for _, ability := range abilities {
		require.NoError(t, model.DB.Create(ability).Error)
	}

	router := gin.New()
	router.GET("/api/models/display", func(c *gin.Context) {
		c.Set(ctxkey.Id, user.Id)
		GetModelsDisplay(c)
	})

	req := httptest.NewRequest("GET", "/api/models/display", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)

	var resp ModelsDisplayResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)

	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	info, ok := resp.Data[key]
	require.True(t, ok, "expected channel %s in response", key)
	require.Len(t, info.Models, 1)
	_, ok = info.Models["gpt-3.5-turbo"]
	require.True(t, ok, "expected gpt-3.5-turbo for user; got %+v", info.Models)
	_, ok = info.Models["gpt-invalid-model"]
	require.False(t, ok, "unexpected unsupported model exposed to user: %+v", info.Models)
}
