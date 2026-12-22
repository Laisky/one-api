package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// TestResolveTariffTokenScheduleMatchesBillingResolvers verifies the token
// schedule carries the base ratios billing's resolvers return outside any
// window, for a channel entry, an entry that inherits the provider schedule,
// a provider default and an unknown model.
func TestResolveTariffTokenScheduleMatchesBillingResolvers(t *testing.T) {
	provider := &localMockAdaptor{pricing: map[string]adaptor.ModelConfig{
		"tiered": {Ratio: 2, CompletionRatio: 4, CachedInputRatio: 1,
			Tiers: []adaptor.ModelRatioTier{{Ratio: 3, InputTokenThreshold: 1000}}},
	}}
	configs := map[string]model.ModelConfigLocal{"entry": {Ratio: 5}, "tiered": {MaxTokens: 10}}
	ratios := map[string]float64{"entry": 5}
	for _, name := range []string{"entry", "tiered", "unknown"} {
		tariff := ResolveTariff(TariffQuery{Model: name, Configs: configs, ModelRatios: ratios, Provider: provider})
		require.InDelta(t, ResolveModelRatioAt(name, configs, ratios, provider, time.Now()), tariff.Token.Ratio, 1e-12, name)
		require.Positive(t, tariff.Token.CompletionRatio, name)
		require.Empty(t, tariff.Token.TimeWindows, "windows are carried by the tariff, not the token schedule")
	}
	inherited := ResolveTariff(TariffQuery{Model: "tiered", Configs: configs, Provider: provider})
	require.Len(t, inherited.Token.Tiers, 1, "a metadata-only entry inherits the provider tiers")
	require.Zero(t, inherited.Token.CachedInputRatio, "cache prices are never inherited")
	require.InDelta(t, 4, inherited.Token.CompletionRatio, 1e-12, "an omitted completion ratio follows the provider")

	peak := adaptor.TimeWindow{Name: "peak", TimeZone: "UTC", Ranges: []adaptor.ClockRange{{Start: "08:00", End: "20:00"}},
		Overlay: adaptor.ModelConfig{Ratio: 6, CachedInputRatio: 2}}
	windowed := &localMockAdaptor{pricing: map[string]adaptor.ModelConfig{"windowed": {Ratio: 2, CompletionRatio: 4, TimeWindows: []adaptor.TimeWindow{peak}}}}
	metadata := map[string]model.ModelConfigLocal{"windowed": {MaxTokens: 10}}
	tariff := ResolveTariff(TariffQuery{Model: "windowed", Configs: metadata, Provider: windowed})
	require.Len(t, tariff.TimeWindows, 1, "a metadata-only entry inherits the provider windows")
	require.InDelta(t, 6, tariff.TimeWindows[0].Overlay.Ratio, 1e-12)
	require.Zero(t, tariff.TimeWindows[0].Overlay.CachedInputRatio, "an inherited window never grants the provider's cache discount")
	merged := tariff.Token
	merged.TimeWindows = tariff.TimeWindows
	for _, at := range []time.Time{time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), time.Date(2026, 11, 24, 22, 0, 0, 0, time.UTC)} {
		billed := ResolveModelRatioAt("windowed", metadata, nil, windowed, at)
		require.InDelta(t, billed, ApplyTimeWindowRatioOnly(merged, at).Ratio, 1e-12, "the tariff reprices like billing at %s", at)
	}
}

// TestSelectVideoTariffFollowsRelayPrecedence pins the video relay's unit
// precedence, shared by RelayVideoHelper and the models display.
func TestSelectVideoTariffFollowsRelayPrecedence(t *testing.T) {
	perCall := &adaptor.PerCallPricingConfig{UsdPerThousandCalls: 200}
	video := &adaptor.VideoPricingConfig{PerSecondUsd: 0.1}
	callProvider := adaptor.ModelConfig{PerCall: perCall}
	secondProvider := adaptor.ModelConfig{Video: video}
	local := &adaptor.PerCallPricingConfig{UsdPerThousandCalls: 20}

	require.Equal(t, VideoTariff{PerCall: local}, selectVideoTariff(adaptor.ModelConfig{PerCall: local}, true, callProvider, true))
	require.Equal(t, VideoTariff{QuotaPerCall: 35}, selectVideoTariff(adaptor.ModelConfig{Ratio: 35}, true, callProvider, true))
	require.Equal(t, VideoTariff{PerCall: perCall, FromProviderLayer: true}, selectVideoTariff(adaptor.ModelConfig{MaxTokens: 1}, true, callProvider, true))
	require.Equal(t, VideoTariff{PerSecond: video}, selectVideoTariff(adaptor.ModelConfig{Video: video, Ratio: 3}, true, callProvider, true),
		"a channel video block keeps per-second billing")
	require.Equal(t, VideoTariff{PerSecond: video, FromProviderLayer: true}, selectVideoTariff(adaptor.ModelConfig{Ratio: 3}, true, secondProvider, true))
	require.Equal(t, VideoTariff{}, selectVideoTariff(adaptor.ModelConfig{Ratio: 3}, true, adaptor.ModelConfig{}, false))
}

// TestResolveTariffUnitWindowsFollowTheirSource verifies a media unit priced
// by the provider layer carries the provider's windows (with the entry's
// inherited token prices when it inherits them), while a unit priced by the
// entry keeps the entry's own schedule.
func TestResolveTariffUnitWindowsFollowTheirSource(t *testing.T) {
	window := adaptor.TimeWindow{Name: "dated", TimeZone: "UTC", DateFrom: "2026-11-02",
		Ranges:  []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
		Overlay: adaptor.ModelConfig{Ratio: 7, Image: &adaptor.ImagePricingConfig{PricePerImageUsd: 0.04}}}
	provider := &localMockAdaptor{pricing: map[string]adaptor.ModelConfig{"img": {Ratio: 1, CompletionRatio: 1,
		Image: &adaptor.ImagePricingConfig{PricePerImageUsd: 0.05}, TimeWindows: []adaptor.TimeWindow{window}}}}

	metadata := ResolveTariff(TariffQuery{Model: "img", Configs: map[string]model.ModelConfigLocal{"img": {MaxTokens: 1}}, Provider: provider})
	require.Len(t, metadata.TimeWindows, 1)
	require.InDelta(t, 0.04, metadata.TimeWindows[0].Overlay.Image.PricePerImageUsd, 1e-12)
	require.InDelta(t, 7, metadata.TimeWindows[0].Overlay.Ratio, 1e-12, "the inherited token overlay is kept")

	scalar := ResolveTariff(TariffQuery{Model: "img", Configs: map[string]model.ModelConfigLocal{"img": {Ratio: 2}}, Provider: provider})
	require.Len(t, scalar.TimeWindows, 1)
	require.NotNil(t, scalar.TimeWindows[0].Overlay.Image)
	require.Zero(t, scalar.TimeWindows[0].Overlay.Ratio, "an explicit ratio is never repriced by a provider window")

	own := ResolveTariff(TariffQuery{Model: "img", Configs: map[string]model.ModelConfigLocal{"img": {Ratio: 2,
		Image: &model.ImagePricingLocal{PricePerImageUsd: 0.09}}}, Provider: provider})
	require.Empty(t, own.TimeWindows, "an entry image tariff is not repriced by provider windows")
	require.InDelta(t, 0.09, own.Image.PricePerImageUsd, 1e-12)
}

// TestAudioRatioOverride pins the legacy scalar audio contract.
func TestAudioRatioOverride(t *testing.T) {
	configs := map[string]model.ModelConfigLocal{
		"scalar": {Ratio: 2},
		"native": {Ratio: 2, Audio: &model.AudioPricingLocal{InputUnit: "characters"}},
		"meta":   {MaxTokens: 1},
	}
	require.True(t, AudioRatioOverride("scalar", configs, nil))
	require.False(t, AudioRatioOverride("native", configs, nil))
	require.False(t, AudioRatioOverride("meta", configs, nil))
	require.False(t, AudioRatioOverride("absent", configs, nil))

	provider := &localMockAdaptor{pricing: map[string]adaptor.ModelConfig{"whisper": {Ratio: 3, Audio: &adaptor.AudioPricingConfig{UsdPerSecond: 0.0001}}}}
	for name, tc := range map[string]struct {
		entry model.ModelConfigLocal
		want  bool
	}{
		"the catalogue's own ratio": {model.ModelConfigLocal{Ratio: 3}, false},
		"another ratio":             {model.ModelConfigLocal{Ratio: 3.1}, true},
		"a schedule":                {model.ModelConfigLocal{Ratio: 3, TimeWindows: []model.TimeWindowLocal{{}}}, true},
	} {
		require.Equal(t, tc.want, AudioRatioOverride("whisper", map[string]model.ModelConfigLocal{"whisper": tc.entry}, provider), name)
	}
}
