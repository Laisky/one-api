package quota_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestGPTLiveVideoSecondsCarryVideoSurcharge proves active seconds with video
// input settle at the published $0.07/min video rate ($0.05 audio plus $0.02
// video) on gpt-live-1.2, while active seconds without video and standby
// seconds keep their own prices. Expected values are hand-derived from the
// published USD prices, not from catalog multipliers. Parameter t reports
// failures.
func TestGPTLiveVideoSecondsCarryVideoSurcharge(t *testing.T) {
	t.Parallel()
	require.EqualValues(t, 500000, ratio.QuotaPerUsd, "quota scale assumption")
	for _, tc := range []struct {
		label                 string
		active, paused, video float64
		group                 float64
		want                  int64
	}{
		// 60 s * ($0.05 + $0.02)/60 = $0.07.
		{"all_active_with_video", 60, 0, 60, 1, 35000},
		// 90 s * $0.05/60 + 30 s * $0.02/60 + 90 s * $0.02/60 = $0.075 + $0.010 + $0.030.
		{"active_paused_and_video", 90, 30, 90, 1, 57500},
		// 120 s active of which 30 s with video: $0.10 + $0.01.
		{"partial_video", 120, 0, 30, 1, 55000},
		// The first case in a 1.5x group: $0.105.
		{"group_scaled", 60, 0, 60, 1.5, 52500},
	} {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			input := nativeLiveReceiptInput("gpt-live-1.2",
				realtime.Record{Duration: true, Seconds: tc.active, PausedSeconds: tc.paused, VideoSeconds: tc.video})
			input.GroupRatio = tc.group
			result := quota.Compute(input)
			require.Empty(t, result.BillingIssues)
			require.False(t, result.UnpricedUsage)
			require.False(t, result.UnpricedModality)
			require.Equal(t, tc.want, result.TotalQuota)
			usd := (tc.active*0.05/60 + tc.paused*0.02/60 + tc.video*0.02/60) * tc.group
			require.InDelta(t, usd*ratio.QuotaPerUsd, float64(result.TotalQuota), 1, "hand-computed USD cross-check")
		})
	}
}

// TestGPTLiveVideoSecondsWithoutSurchargeAreUnpricedModality proves video
// seconds are never free: a tariff without a video-input surcharge (the
// audio-only GPT-Live catalog entries, or a channel override that omits it)
// keeps the known active charge as a lower bound and flags the receipt as an
// unpriced modality, so settlement retains the funded estimate. Parameter t
// reports failures.
func TestGPTLiveVideoSecondsWithoutSurchargeAreUnpricedModality(t *testing.T) {
	t.Parallel()
	noSurcharge := map[string]modelcfg.ModelConfigLocal{
		"gpt-live-1.2": {Audio: &modelcfg.AudioPricingLocal{UsdPerSecond: 0.05 / 60, PausedUsdPerSecond: 0.02 / 60}},
	}
	for _, tc := range []struct {
		label   string
		model   string
		configs map[string]modelcfg.ModelConfigLocal
	}{
		{"channel_override_without_surcharge", "gpt-live-1.2", noSurcharge},
		{"audio_only_catalog_model", "gpt-live-1.1", nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			t.Parallel()
			input := nativeLiveReceiptInput(tc.model, realtime.Record{Duration: true, Seconds: 60, VideoSeconds: 60})
			input.ChannelModelConfigs = tc.configs
			result := quota.Compute(input)
			require.True(t, result.UnpricedUsage)
			require.True(t, result.UnpricedModality, "settlement must keep the funded estimate, not this lower bound")
			require.Len(t, result.BillingIssues, 1)
			require.Contains(t, result.BillingIssues[0], `video input surcharge for model "`+tc.model+`"`)
			require.Contains(t, result.BillingIssues[0], "realtime price unavailable")
			require.Equal(t, int64(25000), result.TotalQuota, "the known 60 s at $0.05/min stays chargeable")

			// Control: the same tariff is exact when no second carried video.
			input = nativeLiveReceiptInput(tc.model, realtime.Record{Duration: true, Seconds: 60})
			input.ChannelModelConfigs = tc.configs
			result = quota.Compute(input)
			require.Empty(t, result.BillingIssues)
			require.False(t, result.UnpricedUsage)
			require.False(t, result.UnpricedModality)
			require.Equal(t, int64(25000), result.TotalQuota)
		})
	}

	// A channel override that sets the surcharge replaces the catalog price.
	input := nativeLiveReceiptInput("gpt-live-1.2", realtime.Record{Duration: true, Seconds: 60, VideoSeconds: 60})
	input.ChannelModelConfigs = map[string]modelcfg.ModelConfigLocal{
		"gpt-live-1.2": {Audio: &modelcfg.AudioPricingLocal{UsdPerSecond: 0.10 / 60, VideoInputUsdPerSecond: 0.04 / 60}},
	}
	result := quota.Compute(input)
	require.Empty(t, result.BillingIssues)
	require.False(t, result.UnpricedUsage)
	require.Equal(t, int64(70000), result.TotalQuota) // $0.10 + $0.04
}

// TestGPTLiveVideoSecondsExceedingActiveSecondsAreRejected proves a receipt
// claiming more video seconds than active seconds is invalid usage rather than
// a silently capped or inflated charge. Parameter t reports failures.
func TestGPTLiveVideoSecondsExceedingActiveSecondsAreRejected(t *testing.T) {
	t.Parallel()
	input := nativeLiveReceiptInput("gpt-live-1.2", realtime.Record{Duration: true, Seconds: 30, PausedSeconds: 60, VideoSeconds: 31})
	result := quota.Compute(input)
	require.True(t, result.UnpricedUsage)
	require.Len(t, result.BillingIssues, 1)
	require.Contains(t, result.BillingIssues[0], "realtime video duration exceeds active duration")
	require.Zero(t, result.TotalQuota, "an invalid receipt is not settled from its own numbers")

	// Control: video seconds equal to active seconds are valid.
	input = nativeLiveReceiptInput("gpt-live-1.2", realtime.Record{Duration: true, Seconds: 30, PausedSeconds: 60, VideoSeconds: 30})
	result = quota.Compute(input)
	require.Empty(t, result.BillingIssues)
	require.False(t, result.UnpricedUsage)
	// 30 s * $0.07/60 + 60 s * $0.02/60 = $0.035 + $0.020.
	require.Equal(t, int64(27500), result.TotalQuota)
}

// TestVideoSurchargeOnlyTariffIsDurationPriced proves a tariff whose only
// price is the video-input surcharge is duration-priced: its zero token ratio
// is missing pricing, so a token receipt is flagged on both the REST and the
// realtime settlement paths instead of settling free. Parameter t reports
// failures.
func TestVideoSurchargeOnlyTariffIsDurationPriced(t *testing.T) {
	t.Parallel()
	const name = "gpt-live-1.2"
	configs := map[string]modelcfg.ModelConfigLocal{name: {Audio: &modelcfg.AudioPricingLocal{VideoInputUsdPerSecond: 0.02 / 60}}}

	rest := nativeLiveReceiptInput(name)
	rest.Usage = &rmodel.Usage{PromptTokens: 1000, CompletionTokens: 200}
	rest.ChannelModelConfigs = configs
	result := quota.Compute(rest)
	require.True(t, result.UnpricedUsage, "a surcharge-only tariff has no token price")
	require.Equal(t, []string{"token receipt for duration-priced model"}, result.BillingIssues)
	require.Zero(t, result.TotalQuota)

	live := nativeLiveReceiptInput(name, realtime.Record{Tokens: realtime.Tokens{Input: 100, Audio: 100, Output: 40, OutputAudio: 40}})
	live.ChannelModelConfigs = configs
	result = quota.Compute(live)
	require.True(t, result.UnpricedUsage)
	require.Len(t, result.BillingIssues, 1)
	require.Contains(t, result.BillingIssues[0], "token receipt for duration-priced model")
	require.Zero(t, result.TotalQuota)
}
