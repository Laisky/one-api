package model

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAudioExactTariffRoundTrip preserves rates and denominations through stored
// channel configuration, including explicit free pricing and duration minimums.
func TestAudioExactTariffRoundTrip(t *testing.T) {
	for _, unit := range []string{"characters", "utf8_bytes", "seconds"} {
		for _, price := range []float64{0, .111, 7.15} {
			input := &AudioPricingLocal{InputUnit: unit, InputPriceUsd: price, InputPriceQuantity: 3600, MinimumBillableSeconds: 10, BillingIncrementSeconds: .1}
			channel := &Channel{}
			require.NoError(t, channel.SetModelPriceConfigs(map[string]ModelConfigLocal{"audio": {Audio: input}}))
			got := channel.GetModelPriceConfigs()["audio"].Audio
			require.Equal(t, input, got)
			got.InputPriceUsd = 999
			require.Equal(t, price, channel.GetModelPriceConfigs()["audio"].Audio.InputPriceUsd, "returned values must not alias stored configuration")
		}
	}
}

// TestAudioExactTariffRejectsInvalid validates each monetary and temporal field
// before a malformed rate can enter quota arithmetic or be persisted.
func TestAudioExactTariffRejectsInvalid(t *testing.T) {
	for _, bad := range []float64{-1, math.NaN(), math.Inf(1)} {
		for _, field := range []string{"price", "quantity", "seconds", "paused_seconds", "video_input_seconds", "minimum", "increment"} {
			cfg := &AudioPricingLocal{InputUnit: "seconds", InputPriceQuantity: 60, InputPriceUsd: .003}
			switch field {
			case "price":
				cfg.InputPriceUsd = bad
			case "quantity":
				cfg.InputPriceQuantity = bad
			case "seconds":
				cfg.UsdPerSecond = bad
			case "paused_seconds":
				cfg.PausedUsdPerSecond = bad
			case "video_input_seconds":
				cfg.VideoInputUsdPerSecond = bad
			case "minimum":
				cfg.MinimumBillableSeconds = bad
			case "increment":
				cfg.BillingIncrementSeconds = bad
			}
			_, err := normalizeAudioPricingLocal(cfg)
			require.Error(t, err)
			_, err = validateAudioPricingLocal(cfg, "audio")
			require.Error(t, err, "%s must be rejected by channel validation too", field)
		}
	}
	for _, cfg := range []*AudioPricingLocal{
		{InputUnit: "bananas", InputPriceQuantity: 1}, {InputPriceUsd: 1}, {InputPriceQuantity: 1}, {InputUnit: "characters"},
	} {
		_, err := normalizeAudioPricingLocal(cfg)
		require.Error(t, err)
	}
}

// TestAudioPausedDurationTariffRoundTrip proves a duration-only tariff with a
// paused (standby) per-second price is recognized as pricing data, persists
// through channel configuration unchanged, and is decoded from its JSON key.
func TestAudioPausedDurationTariffRoundTrip(t *testing.T) {
	pausedOnly := &AudioPricingLocal{PausedUsdPerSecond: 0.02 / 60}
	require.True(t, hasAudioPricingData(pausedOnly), "a paused-only price is pricing data")
	hasData, err := validateAudioPricingLocal(pausedOnly, "gpt-live-1.2")
	require.NoError(t, err)
	require.True(t, hasData)

	input := &AudioPricingLocal{UsdPerSecond: 0.05 / 60, PausedUsdPerSecond: 0.02 / 60}
	channel := &Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]ModelConfigLocal{"gpt-live-1.2": {Audio: input}}))
	require.Equal(t, input, channel.GetModelPriceConfigs()["gpt-live-1.2"].Audio)

	var decoded ModelConfigLocal
	require.NoError(t, json.Unmarshal([]byte(`{"audio":{"usd_per_second":0.001,"paused_usd_per_second":0.0005}}`), &decoded))
	require.Equal(t, 0.0005, decoded.Audio.PausedUsdPerSecond)
	encoded, err := json.Marshal(decoded)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"paused_usd_per_second":0.0005`)
}

// TestAudioVideoInputSurchargeRoundTrip proves the video-input per-second
// surcharge is recognized as pricing data even on its own, persists through
// channel configuration unchanged, and is decoded from its JSON key.
func TestAudioVideoInputSurchargeRoundTrip(t *testing.T) {
	surchargeOnly := &AudioPricingLocal{VideoInputUsdPerSecond: 0.02 / 60}
	require.True(t, hasAudioPricingData(surchargeOnly), "a surcharge-only price is pricing data")
	hasData, err := validateAudioPricingLocal(surchargeOnly, "gpt-live-1.2")
	require.NoError(t, err)
	require.True(t, hasData)

	input := &AudioPricingLocal{UsdPerSecond: 0.05 / 60, PausedUsdPerSecond: 0.02 / 60, VideoInputUsdPerSecond: 0.02 / 60}
	channel := &Channel{}
	require.NoError(t, channel.SetModelPriceConfigs(map[string]ModelConfigLocal{"gpt-live-1.2": {Audio: input}}))
	require.Equal(t, input, channel.GetModelPriceConfigs()["gpt-live-1.2"].Audio)

	var decoded ModelConfigLocal
	require.NoError(t, json.Unmarshal([]byte(`{"audio":{"usd_per_second":0.001,"video_input_usd_per_second":0.0004}}`), &decoded))
	require.Equal(t, 0.0004, decoded.Audio.VideoInputUsdPerSecond)
	encoded, err := json.Marshal(decoded)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"video_input_usd_per_second":0.0004`)
}
