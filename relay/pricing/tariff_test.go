package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// TestSelectVideoTariffFollowsRelayPrecedence pins the video relay's unit
// precedence.
func TestSelectVideoTariffFollowsRelayPrecedence(t *testing.T) {
	perCall := &adaptor.PerCallPricingConfig{UsdPerThousandCalls: 200}
	video := &adaptor.VideoPricingConfig{PerSecondUsd: 0.1}
	callProvider := adaptor.ModelConfig{PerCall: perCall}
	secondProvider := adaptor.ModelConfig{Video: video}
	local := &adaptor.PerCallPricingConfig{UsdPerThousandCalls: 20}

	require.Equal(t, VideoTariff{PerCall: local}, selectVideoTariff(adaptor.ModelConfig{PerCall: local}, true, callProvider, true))
	require.Equal(t, VideoTariff{QuotaPerCall: 35}, selectVideoTariff(adaptor.ModelConfig{Ratio: 35}, true, callProvider, true))
	require.Equal(t, VideoTariff{PerCall: perCall}, selectVideoTariff(adaptor.ModelConfig{MaxTokens: 1}, true, callProvider, true))
	require.Equal(t, VideoTariff{PerSecond: video}, selectVideoTariff(adaptor.ModelConfig{Video: video, Ratio: 3}, true, callProvider, true),
		"a channel video block keeps per-second billing")
	require.Equal(t, VideoTariff{PerSecond: video}, selectVideoTariff(adaptor.ModelConfig{Ratio: 3}, true, secondProvider, true))
	require.Equal(t, VideoTariff{}, selectVideoTariff(adaptor.ModelConfig{Ratio: 3}, true, adaptor.ModelConfig{}, false))
}

// TestImageTariffWindowsFollowTheirSource verifies that an image price of the provider
// layer is repriced by the provider's window, whatever token price the entry states,
// while an image price of the entry is not.
func TestImageTariffWindowsFollowTheirSource(t *testing.T) {
	window := adaptor.TimeWindow{Name: "dated", TimeZone: "UTC", DateFrom: "2026-11-02",
		Ranges:  []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
		Overlay: adaptor.ModelConfig{Ratio: 7, Image: &adaptor.ImagePricingConfig{PricePerImageUsd: 0.04}}}
	provider := &localMockAdaptor{pricing: map[string]adaptor.ModelConfig{"img": {Ratio: 1, CompletionRatio: 1,
		Image: &adaptor.ImagePricingConfig{PricePerImageUsd: 0.05}, TimeWindows: []adaptor.TimeWindow{window}}}}
	before, inside := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)

	for name, tc := range map[string]struct {
		entry                                model.ModelConfigLocal
		imageBefore, imageInside, tokenPrice float64
	}{
		"metadata":  {model.ModelConfigLocal{MaxTokens: 1}, 0.05, 0.04, 7},
		"own ratio": {model.ModelConfigLocal{Ratio: 2}, 0.05, 0.04, 2},
		"own image": {model.ModelConfigLocal{Ratio: 2, Image: &model.ImagePricingLocal{PricePerImageUsd: 0.09}}, 0.09, 0.09, 2},
	} {
		configs := map[string]model.ModelConfigLocal{"img": tc.entry}
		for at, want := range map[time.Time]float64{before: tc.imageBefore, inside: tc.imageInside} {
			image, ok := ResolveImagePricing("img", configs, provider, at)
			require.True(t, ok, name)
			require.InDelta(t, want, image.PricePerImageUsd, 1e-12, "%s at %s", name, at)
		}
		require.InDelta(t, tc.tokenPrice, ResolveModelRatioAt("img", configs, nil, provider, inside), 1e-12, name)
	}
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
