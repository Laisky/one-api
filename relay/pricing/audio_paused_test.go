package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// TestResolveAudioPricingCarriesPausedDurationPrice proves the paused
// (standby) per-second price survives every audio resolution layer: a channel
// entry, a provider catalog entry, and a time-window overlay, which replaces
// it only when the overlay sets it. Parameter t reports failures.
func TestResolveAudioPricingCarriesPausedDurationPrice(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	channel := map[string]model.ModelConfigLocal{
		"duration-model": {Audio: &model.AudioPricingLocal{UsdPerSecond: 0.002, PausedUsdPerSecond: 0.0007}},
	}
	audio, ok := ResolveAudioPricing("duration-model", channel, nil, at)
	require.True(t, ok)
	require.InDelta(t, 0.002, audio.UsdPerSecond, 1e-15)
	require.InDelta(t, 0.0007, audio.PausedUsdPerSecond, 1e-15)

	pausedOnly := map[string]model.ModelConfigLocal{
		"duration-model": {Audio: &model.AudioPricingLocal{PausedUsdPerSecond: 0.0007}},
	}
	audio, ok = ResolveAudioPricing("duration-model", pausedOnly, nil, at)
	require.True(t, ok, "a paused-only channel price is audio pricing data")
	require.InDelta(t, 0.0007, audio.PausedUsdPerSecond, 1e-15)

	base := adaptor.ModelConfig{Audio: &adaptor.AudioPricingConfig{UsdPerSecond: 0.002, PausedUsdPerSecond: 0.0007}}
	window := func(overlay *adaptor.AudioPricingConfig) adaptor.ModelConfig {
		cfg := base
		cfg.TimeWindows = []adaptor.TimeWindow{{TimeZone: "UTC", Ranges: []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
			Overlay: adaptor.ModelConfig{Audio: overlay}}}
		return cfg
	}
	merged := ApplyTimeWindow(window(&adaptor.AudioPricingConfig{PausedUsdPerSecond: 0.0003}), at)
	require.InDelta(t, 0.002, merged.Audio.UsdPerSecond, 1e-15, "an overlay without an active price keeps the base")
	require.InDelta(t, 0.0003, merged.Audio.PausedUsdPerSecond, 1e-15)
	merged = ApplyTimeWindow(window(&adaptor.AudioPricingConfig{UsdPerSecond: 0.004}), at)
	require.InDelta(t, 0.004, merged.Audio.UsdPerSecond, 1e-15)
	require.InDelta(t, 0.0007, merged.Audio.PausedUsdPerSecond, 1e-15, "an overlay without a paused price keeps the base")
	require.InDelta(t, 0.0007, base.Audio.PausedUsdPerSecond, 1e-15, "merging must not mutate the source")
}
