package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// TestResolveAudioPricingCarriesVideoInputSurcharge proves the video-input
// per-second surcharge survives every audio resolution layer: a channel
// entry, a surcharge-only channel entry, and a time-window overlay, which
// replaces it only when the overlay sets it. Parameter t reports failures.
func TestResolveAudioPricingCarriesVideoInputSurcharge(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	channel := map[string]model.ModelConfigLocal{
		"duration-model": {Audio: &model.AudioPricingLocal{UsdPerSecond: 0.002, PausedUsdPerSecond: 0.0007, VideoInputUsdPerSecond: 0.0009}},
	}
	audio, ok := ResolveAudioPricing("duration-model", channel, nil, at)
	require.True(t, ok)
	require.InDelta(t, 0.002, audio.UsdPerSecond, 1e-15)
	require.InDelta(t, 0.0007, audio.PausedUsdPerSecond, 1e-15)
	require.InDelta(t, 0.0009, audio.VideoInputUsdPerSecond, 1e-15)

	surchargeOnly := map[string]model.ModelConfigLocal{
		"duration-model": {Audio: &model.AudioPricingLocal{VideoInputUsdPerSecond: 0.0009}},
	}
	audio, ok = ResolveAudioPricing("duration-model", surchargeOnly, nil, at)
	require.True(t, ok, "a surcharge-only channel price is audio pricing data")
	require.InDelta(t, 0.0009, audio.VideoInputUsdPerSecond, 1e-15)

	base := adaptor.ModelConfig{Audio: &adaptor.AudioPricingConfig{UsdPerSecond: 0.002, VideoInputUsdPerSecond: 0.0009}}
	require.True(t, base.Audio.HasData())
	require.True(t, (&adaptor.AudioPricingConfig{VideoInputUsdPerSecond: 0.0009}).HasData())
	window := func(overlay *adaptor.AudioPricingConfig) adaptor.ModelConfig {
		cfg := base
		cfg.TimeWindows = []adaptor.TimeWindow{{TimeZone: "UTC", Ranges: []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
			Overlay: adaptor.ModelConfig{Audio: overlay}}}
		return cfg
	}
	merged := ApplyTimeWindow(window(&adaptor.AudioPricingConfig{VideoInputUsdPerSecond: 0.0004}), at)
	require.InDelta(t, 0.002, merged.Audio.UsdPerSecond, 1e-15, "an overlay without an active price keeps the base")
	require.InDelta(t, 0.0004, merged.Audio.VideoInputUsdPerSecond, 1e-15)
	merged = ApplyTimeWindow(window(&adaptor.AudioPricingConfig{UsdPerSecond: 0.004}), at)
	require.InDelta(t, 0.004, merged.Audio.UsdPerSecond, 1e-15)
	require.InDelta(t, 0.0009, merged.Audio.VideoInputUsdPerSecond, 1e-15, "an overlay without a surcharge keeps the base")
	require.InDelta(t, 0.0009, base.Audio.VideoInputUsdPerSecond, 1e-15, "merging must not mutate the source")
}

// TestFreeProvenanceRejectsVideoInputSurcharge proves a free media provenance
// cannot coexist with a paid video-input surcharge. Parameter t reports
// failures.
func TestFreeProvenanceRejectsVideoInputSurcharge(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	cfg := adaptor.ModelConfig{
		Audio: &adaptor.AudioPricingConfig{VideoInputUsdPerSecond: 0.0009},
		PricingProvenance: &adaptor.PricingProvenance{State: adaptor.TariffStateFree, Source: "https://example.test/tariff",
			VerifiedAt: "2026-12-22", Unit: adaptor.TariffUnitGeneration},
	}
	err := ValidateTariffProvenance(cfg, at)
	require.Error(t, err)
	require.Contains(t, err.Error(), "free media provenance conflicts with a paid tariff")

	cfg.Audio = &adaptor.AudioPricingConfig{}
	require.NoError(t, ValidateTariffProvenance(cfg, at), "control: free provenance without a paid price is valid")
}
