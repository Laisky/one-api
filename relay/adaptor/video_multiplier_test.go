package adaptor

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// tieredVideoPricing returns a price block shaped like the provider catalogs: 720p is
// the documented base, 1080p costs double and 4K four times as much.
func tieredVideoPricing() *VideoPricingConfig {
	return &VideoPricingConfig{PerSecondUsd: 0.1, BaseResolution: "1280x720", ResolutionMultipliers: map[string]float64{
		"1280x720": 1, "1920x1080": 2, "4k": 4,
	}}
}

// TestResolveMultiplierKeepsKnownResolutionsExact verifies that every legitimate
// spelling of a priced resolution keeps its exact price and is not an estimate.
func TestResolveMultiplierKeepsKnownResolutionsExact(t *testing.T) {
	for stated, want := range map[string]float64{
		"1280x720": 1, "720x1280": 1, "1280X720": 1, "1280*720": 1, "720*1280": 1, "1280×720": 1, " 1280 x 720 ": 1,
		"1280:720": 1, "720p": 1, "720P": 1, " 720p ": 1, "720": 1,
		"1920x1080": 2, "1080x1920": 2, "1080p": 2, "1080P": 2, "1080": 2, "FHD": 2, "1920x1088": 2, "1088x1920": 2,
		"4k": 4, "4K": 4, "UHD": 4, "2160p": 4, "3840x2160": 4, "2160x3840": 4, "4096x2160": 4,
	} {
		t.Run(stated, func(t *testing.T) {
			require.Equal(t, VideoMultiplier{Value: want}, tieredVideoPricing().ResolveMultiplier(stated))
		})
	}
}

// TestResolveMultiplierLabelTableMatchesFrames verifies that a table keyed by labels
// prices the frame sizes of those heights, including the encoder's 1088 lines.
func TestResolveMultiplierLabelTableMatchesFrames(t *testing.T) {
	cfg := &VideoPricingConfig{PerSecondUsd: 0.1, BaseResolution: "480p", ResolutionMultipliers: map[string]float64{"720p": 1.4, "1080P": 2.5}}
	for stated, want := range map[string]VideoMultiplier{
		"":          {Value: 1},
		"480p":      {Value: 1},
		"854x480":   {Value: 1},
		"640x480":   {Value: 1},
		"720x1280":  {Value: 1.4},
		"720x720":   {Value: 1.4},
		"1088x1920": {Value: 2.5},
		"360p":      {Value: 2.5, EstimateReason: VideoResolutionUnknownReason},
		"2k":        {Value: 2.5, EstimateReason: VideoResolutionUnknownReason},
		"2560x720":  {Value: 2.5, EstimateReason: VideoResolutionUnknownReason}, // twice the pixels of 720p
	} {
		require.Equal(t, want, cfg.ResolveMultiplier(stated), "resolution %q", stated)
	}
}

// TestResolveMultiplierChargesHighestForUnknown verifies that a resolution outside the
// price table costs the model's highest multiplier and is labeled as an estimate.
func TestResolveMultiplierChargesHighestForUnknown(t *testing.T) {
	for _, stated := range []string{"1440p", "2560x1440", "8k", "7680x4320", "2k", "hd", "original", "720i", "0x0", "-1x5", "99999999999x1", "1280x720x2", "<script>"} {
		require.Equal(t, VideoMultiplier{Value: 4, EstimateReason: VideoResolutionUnknownReason}, tieredVideoPricing().ResolveMultiplier(stated), "resolution %q", stated)
		require.Equal(t, 4.0, tieredVideoPricing().EffectiveMultiplier(stated), "resolution %q", stated)
	}

	discounts := &VideoPricingConfig{PerSecondUsd: 0.1, BaseResolution: "1080p", ResolutionMultipliers: map[string]float64{"480p": 0.4, "720p": 0.6}}
	require.Equal(t, VideoMultiplier{Value: 1, EstimateReason: VideoResolutionUnknownReason}, discounts.ResolveMultiplier("1440p"),
		"a table of discounts must not lower the price of an unknown resolution below the base rate")
	require.Equal(t, VideoMultiplier{Value: 0.4}, discounts.ResolveMultiplier("480p"))

	noBase := &VideoPricingConfig{PerSecondUsd: 0.1, ResolutionMultipliers: map[string]float64{"480p": 0.4, "720p": 0.6}}
	require.Equal(t, VideoMultiplier{Value: 1, EstimateReason: VideoResolutionUnknownReason}, noBase.ResolveMultiplier("1440p"))
	require.Equal(t, VideoMultiplier{Value: 1, EstimateReason: VideoDefaultResolutionUnknownReason}, noBase.ResolveMultiplier(""))

	sameHeight := &VideoPricingConfig{PerSecondUsd: 0.1, BaseResolution: "1280x720", ResolutionMultipliers: map[string]float64{"960x720": 1.5, "4k": 5}}
	require.Equal(t, VideoMultiplier{Value: 1.5, EstimateReason: VideoResolutionUnknownReason}, sameHeight.ResolveMultiplier("720p"),
		"a label that names two frame sizes with different prices costs the dearer one")
}

// TestResolveMultiplierOmittedResolution verifies that only a table with a documented
// base rate prices a request without a resolution exactly.
func TestResolveMultiplierOmittedResolution(t *testing.T) {
	for _, stated := range [][]string{nil, {""}, {" ", ""}, {"16:9"}, {"", "9:16"}, {"21:9"}} {
		require.Equal(t, VideoMultiplier{Value: 1}, tieredVideoPricing().ResolveMultiplier(stated...), "fields %q", stated)
	}
	surcharged := &VideoPricingConfig{BaseResolution: "720p", ResolutionMultipliers: map[string]float64{"1280x720": 1, "720p": 1.2, "1080p": 2}}
	require.Equal(t, VideoMultiplier{Value: 1.2}, surcharged.ResolveMultiplier(""), "the base resolution's own multiplier applies")

	entryAtBaseRate := &VideoPricingConfig{ResolutionMultipliers: map[string]float64{"720p": 1, "1080p": 2}}
	require.Equal(t, VideoMultiplier{Value: 1}, entryAtBaseRate.ResolveMultiplier(""))

	undocumented := &VideoPricingConfig{ResolutionMultipliers: map[string]float64{"1080p": 2, "4k": 4}}
	require.Equal(t, VideoMultiplier{Value: 4, EstimateReason: VideoDefaultResolutionUnknownReason}, undocumented.ResolveMultiplier(""))
	require.Equal(t, VideoMultiplier{Value: 2}, undocumented.ResolveMultiplier("1080p"))
}

// TestResolveMultiplierSinglePriceIsExact verifies that a model with one price for all
// resolutions never yields an estimate.
func TestResolveMultiplierSinglePriceIsExact(t *testing.T) {
	for name, cfg := range map[string]*VideoPricingConfig{
		"nil":               nil,
		"no multipliers":    {PerSecondUsd: 0.1, BaseResolution: "1280x720"},
		"all at base rate":  {PerSecondUsd: 0.1, BaseResolution: "720p", ResolutionMultipliers: map[string]float64{"720p": 1, "1080p": 1}},
		"unusable entries":  {PerSecondUsd: 0.1, ResolutionMultipliers: map[string]float64{"720p": 0, "1080p": -2, "4k": math.NaN(), "8k": math.Inf(1)}},
		"empty multipliers": {PerSecondUsd: 0.1, ResolutionMultipliers: map[string]float64{}},
	} {
		for _, stated := range []string{"", "720p", "1080p", "4k", "anything"} {
			require.Equal(t, VideoMultiplier{Value: 1}, cfg.ResolveMultiplier(stated), "%s at %q", name, stated)
			require.Equal(t, 1.0, cfg.EffectiveMultiplier(stated), "%s at %q", name, stated)
		}
	}
}

// TestResolveMultiplierConflictingFieldsChargeTheDearest verifies that a cheap value in
// one resolution field cannot hide a dear one in the other.
func TestResolveMultiplierConflictingFieldsChargeTheDearest(t *testing.T) {
	require.Equal(t, VideoMultiplier{Value: 4}, tieredVideoPricing().ResolveMultiplier("1280x720", "4k"))
	require.Equal(t, VideoMultiplier{Value: 4}, tieredVideoPricing().ResolveMultiplier("4k", "1280x720"))
	require.Equal(t, VideoMultiplier{Value: 2}, tieredVideoPricing().ResolveMultiplier("16:9", "1080p"))
	require.Equal(t, VideoMultiplier{Value: 4, EstimateReason: VideoResolutionUnknownReason}, tieredVideoPricing().ResolveMultiplier("720p", "1440p"))
	require.Equal(t, VideoMultiplier{Value: 4, EstimateReason: VideoResolutionUnknownReason}, tieredVideoPricing().ResolveMultiplier("4k", "8k"))
	require.Equal(t, VideoMultiplier{Value: 1}, tieredVideoPricing().ResolveMultiplier("720p", "1280x720"))
}
