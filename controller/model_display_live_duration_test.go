package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/pricing"
)

// TestGetModelsDisplay_GPTLiveDurationPricing drives the public display
// endpoint for a native OpenAI channel serving GPT-Live and proves the
// session-duration tariff is published in its own billing unit: the active and
// paused (standby) per-second prices, gpt-live-1.2's video-input surcharge,
// with no token price that a client could mistake for an authoritative free
// token tariff. Parameter t reports failures.
func TestGetModelsDisplay_GPTLiveDurationPricing(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	gin.SetMode(gin.TestMode)
	channel := &model.Channel{
		Name:   "Live Channel",
		Type:   channeltype.OpenAI,
		Status: model.ChannelStatusEnabled,
		Models: "gpt-live-1.2,gpt-live-1",
		Group:  "public",
	}
	require.NoError(t, model.DB.Create(channel).Error)

	router := gin.New()
	router.GET("/api/models/display", GetModelsDisplay)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/models/display", nil))
	require.Equal(t, http.StatusOK, recorder.Code)

	var raw struct {
		Success bool `json:"success"`
		Data    map[string]struct {
			Models map[string]map[string]json.RawMessage `json:"models"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &raw))
	require.True(t, raw.Success)
	key := fmt.Sprintf("%s:%s", channeltype.IdToName(channel.Type), channel.Name)
	models := raw.Data[key].Models
	for _, name := range []string{"gpt-live-1.2", "gpt-live-1"} {
		entry, ok := models[name]
		require.True(t, ok, "expected %s in the display listing", name)
		var audio map[string]float64
		require.NoError(t, json.Unmarshal(entry["audio_pricing"], &audio))
		require.InDelta(t, 0.05, audio["usd_per_second"]*60, 1e-9, "active audio is $0.05/min")
		require.InDelta(t, 0.02, audio["paused_usd_per_second"]*60, 1e-9, "standby is $0.02/min")
		require.NotContains(t, audio, "prompt_token_ratio", "a duration session has no token conversion")
		if name == "gpt-live-1.2" {
			require.InDelta(t, 0.02, audio["video_input_usd_per_second"]*60, 1e-9, "video input adds $0.02/min")
		} else {
			require.NotContains(t, audio, "video_input_usd_per_second", "%s takes no video input", name)
		}

		var input, output float64
		require.NoError(t, json.Unmarshal(entry["input_price"], &input))
		require.NoError(t, json.Unmarshal(entry["output_price"], &output))
		require.Zero(t, input, "no token tariff is published for a duration-priced session")
		require.Zero(t, output)
	}
	var description string
	require.NoError(t, json.Unmarshal(models["gpt-live-1"]["description"], &description))
	require.Contains(t, description, "announced shutdown date 2027-06-01")
}

// TestConvertLocalModelConfigKeepsDurationPrices proves a channel override's
// active, paused and video-input per-second prices reach the display DTO
// unchanged. Parameter t reports failures.
func TestConvertLocalModelConfigKeepsDurationPrices(t *testing.T) {
	t.Parallel()
	converted := pricing.ConvertLocalModelConfig(model.ModelConfigLocal{Audio: &model.AudioPricingLocal{
		UsdPerSecond: 0.10 / 60, PausedUsdPerSecond: 0.04 / 60, VideoInputUsdPerSecond: 0.03 / 60}})
	require.NotNil(t, converted.Audio)
	display := buildAudioDisplayPricing(converted.Audio)
	require.NotNil(t, display)
	require.InDelta(t, 0.10, display.UsdPerSecond*60, 1e-12)
	require.InDelta(t, 0.04, display.PausedUsdPerSecond*60, 1e-12)
	require.InDelta(t, 0.03, display.VideoInputUsdPerSecond*60, 1e-12)

	surchargeOnly := buildAudioDisplayPricing(pricing.ConvertLocalModelConfig(model.ModelConfigLocal{
		Audio: &model.AudioPricingLocal{VideoInputUsdPerSecond: 0.03 / 60}}).Audio)
	require.NotNil(t, surchargeOnly, "a surcharge-only tariff is published, not hidden as empty")
	require.InDelta(t, 0.03, surchargeOnly.VideoInputUsdPerSecond*60, 1e-12)
}
