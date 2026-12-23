package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// requireSurchargedPrices compares two displayed price lists field by field: a
// regional price is 1.1 times the global one, and everything else is identical.
// Parameters: t is the test, path names the compared field, and global and regional
// are decoded JSON. Returns: the number of prices compared.
func requireSurchargedPrices(t *testing.T, path string, global, regional any) int {
	t.Helper()
	switch value := global.(type) {
	case map[string]any:
		other, ok := regional.(map[string]any)
		require.True(t, ok, path)
		compared := 0
		for key, field := range value {
			compared += requireSurchargedPrices(t, path+"."+key, field, other[key])
			delete(other, key)
		}
		delete(other, "residency_multiplier")
		require.Empty(t, other, path)
		return compared
	case []any:
		other, ok := regional.([]any)
		require.True(t, ok, path)
		require.Len(t, other, len(value), path)
		compared := 0
		for i := range value {
			compared += requireSurchargedPrices(t, path+"[]", value[i], other[i])
		}
		return compared
	case float64:
		name := path[strings.LastIndexByte(path, '.')+1:]
		if !strings.HasSuffix(name, "_price") && !strings.HasSuffix(name, "_usd") && !strings.Contains(name, "usd_per_") && !strings.HasPrefix(name, "cache_write_") {
			require.Equal(t, global, regional, path)
			return 0
		}
		require.InDelta(t, value*1.1, regional, 1e-9, path)
		if value > 0 {
			return 1
		}
		return 0
	default:
		require.Equal(t, global, regional, path)
		return 0
	}
}

// TestModelsDisplayRegionalUnitPrices compares every displayed price of one tariff
// per price kind on OpenAI's global host and on a regional host. Billing adds the
// regional surcharge to images, seconds, characters, calls and pages as it does to
// tokens, so a price list that left one out would show less than is charged.
func TestModelsDisplayRegionalUnitPrices(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	m := ratio.MilliTokensUsd
	night := func(overlay model.ModelConfigLocal) []model.TimeWindowLocal {
		return []model.TimeWindowLocal{{Name: "night", TimeZone: "UTC", Ranges: []model.ClockRangeLocal{{Start: "00:00", End: "06:00"}}, Overlay: overlay}}
	}
	configs := map[string]model.ModelConfigLocal{
		"tokens-next": {Ratio: 2 * m, CompletionRatio: 4, CachedInputRatio: m, CacheWrite12hRatio: 5 * m, Tiers: []model.ModelRatioTierLocal{{Ratio: 4 * m, InputTokenThreshold: 1000}}},
		"image-next": {Image: &model.ImagePricingLocal{PricePerImageUsd: .04, SizeMultipliers: map[string]float64{"1024x1024": 2}},
			TimeWindows: night(model.ModelConfigLocal{Image: &model.ImagePricingLocal{PricePerImageUsd: .02}})},
		"video-next":     {Video: &model.VideoPricingLocal{PerSecondUsd: .1, InputImageUsd: .01}},
		"speech-next":    {Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 15}},
		"session-next":   {Ratio: 2 * m, CompletionRatio: 4, Audio: &model.AudioPricingLocal{UsdPerSecond: .01, PausedUsdPerSecond: .001, VideoInputUsdPerSecond: .002}},
		"embedding-next": {Ratio: 2 * m, Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 2 * m, UsdPerImage: .001, UsdPerAudioSecond: .002, UsdPerVideoFrame: .003, UsdPerDocumentPage: .004}},
		"call-next":      {PerCall: &model.PerCallPricingLocal{UsdPerThousandCalls: 2}},
		"page-next":      {PerPage: &model.PerPagePricingLocal{UsdPerThousandPages: 3}},
	}
	names := []string{"gpt-image-2", "gpt-image-2.6-sunburst", "gpt-transcribe"}
	for name := range configs {
		names = append(names, name)
	}
	global := createDisplayChannel(t, "units-global", channeltype.OpenAI, strings.Join(names, ","), "public", configs)
	regional := createDisplayChannel(t, "units-regional", channeltype.OpenAI, strings.Join(names, ","), "public", configs)
	host := "https://eu.api.openai.com"
	require.NoError(t, model.DB.Model(regional).Update("base_url", host).Error)

	for _, hour := range []int{3, 12} {
		pinModelsDisplayClock(t, time.Date(2026, 12, 22, hour, 0, 0, 0, time.UTC))
		data := fetchModelsDisplay(t, 0, "").Data
		prefix := channeltype.IdToName(channeltype.OpenAI) + ":"
		for _, name := range names {
			decoded := make([]any, 0, 2)
			for _, ch := range []*model.Channel{global, regional} {
				info, found := data[prefix+ch.Name].Models[name]
				require.True(t, found, "%s lists %s", ch.Name, name)
				raw, err := json.Marshal(info)
				require.NoError(t, err)
				var fields any
				require.NoError(t, json.Unmarshal(raw, &fields))
				decoded = append(decoded, fields)
			}
			require.Positive(t, requireSurchargedPrices(t, name, decoded[0], decoded[1]), name)
			require.InDelta(t, 1.1, data[prefix+regional.Name].Models[name].ResidencyMultiplier, 1e-12, "%s states the surcharge", name)
			require.Zero(t, data[prefix+global.Name].Models[name].ResidencyMultiplier, name)
		}
	}
}
