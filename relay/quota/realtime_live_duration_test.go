package quota_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// gptLiveModels are the GPT-Live session models; every one publishes the same
// $0.05/min active and $0.02/min standby duration tariff.
var gptLiveModels = []string{"gpt-live-1.2", "gpt-live-1.1", "gpt-live-1"}

// TestGPTLiveDurationSettlesActiveAndPausedSeconds proves a GPT-Live session
// receipt settles active and standby seconds at their own published per-second
// prices, without rounding to whole minutes. Expected values are hand-derived
// from the published USD prices, not from catalog multipliers. Parameter t
// reports failures.
func TestGPTLiveDurationSettlesActiveAndPausedSeconds(t *testing.T) {
	t.Parallel()
	require.EqualValues(t, 500000, ratio.QuotaPerUsd, "quota scale assumption")
	for _, name := range gptLiveModels {
		for _, tc := range []struct {
			label          string
			active, paused float64
			group          float64
			want           int64
		}{
			// 90 s * $0.05/60 + 30 s * $0.02/60 = $0.075 + $0.010 = $0.085.
			{"active_and_paused", 90, 30, 1, 42500},
			// The same session in a 1.5x group: ceil(42500 * 1.5).
			{"group_scaled", 90, 30, 1.5, 63750},
			// 61 s bills $0.0508333..., not two whole minutes ($0.10).
			{"per_second_not_per_minute", 61, 0, 1, 25417},
			// 45 s standby only: $0.015.
			{"paused_only", 0, 45, 1, 7500},
			// Half an active second: ceil($0.000416666... * 500000).
			{"fractional_second", 0.5, 0, 1, 209},
		} {
			t.Run(name+"/"+tc.label, func(t *testing.T) {
				t.Parallel()
				input := nativeLiveReceiptInput(name, realtime.Record{Duration: true, Seconds: tc.active, PausedSeconds: tc.paused})
				input.GroupRatio = tc.group
				result := quota.Compute(input)
				require.Empty(t, result.BillingIssues)
				require.False(t, result.UnpricedUsage)
				require.Equal(t, tc.want, result.TotalQuota)
				usd := (tc.active*0.05/60 + tc.paused*0.02/60) * tc.group
				require.InDelta(t, usd*ratio.QuotaPerUsd, float64(result.TotalQuota), 1, "hand-computed USD cross-check")
			})
		}
	}
}

// TestGPTLivePausedSecondsWithoutPausedPriceAreUnpriced proves standby time is
// never free: a channel tariff that prices only active seconds bills paused
// seconds at the active rate and labels the charge as an upper bound.
// Parameter t reports failures.
func TestGPTLivePausedSecondsWithoutPausedPriceAreUnpriced(t *testing.T) {
	t.Parallel()
	activeOnly := map[string]modelcfg.ModelConfigLocal{
		"gpt-live-1.2": {Audio: &modelcfg.AudioPricingLocal{UsdPerSecond: 0.05 / 60}},
	}
	input := nativeLiveReceiptInput("gpt-live-1.2", realtime.Record{Duration: true, Seconds: 90, PausedSeconds: 30})
	input.ChannelModelConfigs = activeOnly
	result := quota.Compute(input)
	require.False(t, result.UnpricedUsage, "the conservative charge is complete, not a lower bound")
	require.Empty(t, result.BillingIssues)
	require.Equal(t, "paused_duration_priced_at_active_rate", result.UpperBoundReason)
	require.Equal(t, int64(50000), result.TotalQuota, "120 s at the active $0.05/min rate; paused time is never free")

	// Control: the same active-only tariff is exact when nothing was paused.
	input = nativeLiveReceiptInput("gpt-live-1.2", realtime.Record{Duration: true, Seconds: 90})
	input.ChannelModelConfigs = activeOnly
	result = quota.Compute(input)
	require.Empty(t, result.BillingIssues)
	require.Empty(t, result.UpperBoundReason)
	require.False(t, result.UnpricedUsage)
	require.Equal(t, int64(37500), result.TotalQuota)

	// A channel tariff that sets both prices overrides the catalog for both.
	input = nativeLiveReceiptInput("gpt-live-1.2", realtime.Record{Duration: true, Seconds: 60, PausedSeconds: 60})
	input.ChannelModelConfigs = map[string]modelcfg.ModelConfigLocal{
		"gpt-live-1.2": {Audio: &modelcfg.AudioPricingLocal{UsdPerSecond: 0.10 / 60, PausedUsdPerSecond: 0.04 / 60}},
	}
	result = quota.Compute(input)
	require.Empty(t, result.BillingIssues)
	require.Equal(t, int64(70000), result.TotalQuota) // $0.10 + $0.04
}

// TestGPTLiveTokenReceiptIsRejected proves a token receipt under a GPT-Live
// model, which has no token tariff, is flagged instead of settling free,
// whether it is the session model or an independent record, while a free
// group or an explicit zero flat channel ratio stays authoritatively free.
// Parameter t reports failures.
func TestGPTLiveTokenReceiptIsRejected(t *testing.T) {
	t.Parallel()
	tokens := realtime.Tokens{Input: 100, Audio: 100, Output: 40, OutputAudio: 40}
	for _, name := range gptLiveModels {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, input := range []quota.ComputeInput{
				nativeLiveReceiptInput(name, realtime.Record{Tokens: tokens}),
				nativeLiveReceiptInput("gpt-realtime-2.1", realtime.Record{Model: name, Tokens: tokens}),
			} {
				result := quota.Compute(input)
				require.True(t, result.UnpricedUsage)
				require.Len(t, result.BillingIssues, 1)
				require.Contains(t, result.BillingIssues[0], "token receipt for duration-priced model")
				require.Zero(t, result.TotalQuota)
			}

			free := nativeLiveReceiptInput(name, realtime.Record{Tokens: tokens})
			free.GroupRatio = 0
			result := quota.Compute(free)
			require.Empty(t, result.BillingIssues, "a free group is authoritative")
			require.Zero(t, result.TotalQuota)

			explicit := nativeLiveReceiptInput(name, realtime.Record{Tokens: tokens})
			explicit.ChannelModelRatio = map[string]float64{name: 0}
			result = quota.Compute(explicit)
			require.Empty(t, result.BillingIssues, "an explicit zero flat channel ratio is an operator free tariff")
			require.Zero(t, result.TotalQuota)
		})
	}
}

// TestDurationPricedModelTokenReceiptIsUnpricedOnREST proves the generic token
// settlement path treats a duration-only model's missing token ratio as
// unpriced, never free, while token-priced models, a free group and an
// explicit zero flat channel ratio keep their existing results. Parameter t
// reports failures.
func TestDurationPricedModelTokenReceiptIsUnpricedOnREST(t *testing.T) {
	t.Parallel()
	provider := &openai.Adaptor{ChannelType: channeltype.OpenAI}
	usage := func() *rmodel.Usage { return &rmodel.Usage{PromptTokens: 1000, CompletionTokens: 200} }
	for _, name := range append(append([]string(nil), gptLiveModels...), "gpt-realtime-translate") {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, ok := provider.GetDefaultModelPricing()[name]
			require.True(t, ok, "%s must be cataloged", name)
			require.Zero(t, cfg.Ratio, "%s carries no token tariff", name)
			require.Zero(t, provider.GetModelRatio(name), "a cataloged duration model must not borrow the unknown-model fallback ratio")

			result := quota.Compute(quota.ComputeInput{Usage: usage(), ModelName: name, ModelRatio: provider.GetModelRatio(name),
				GroupRatio: 1, PricingAdaptor: provider})
			require.True(t, result.UnpricedUsage, "a zero token ratio on a duration-priced model is missing pricing")
			require.Equal(t, []string{"token receipt for duration-priced model"}, result.BillingIssues)
			require.Zero(t, result.TotalQuota)

			free := quota.Compute(quota.ComputeInput{Usage: usage(), ModelName: name, GroupRatio: 0, PricingAdaptor: provider})
			require.False(t, free.UnpricedUsage, "a free group is authoritative")

			explicit := quota.Compute(quota.ComputeInput{Usage: usage(), ModelName: name, GroupRatio: 1, PricingAdaptor: provider,
				ChannelModelRatio: map[string]float64{name: 0}})
			require.False(t, explicit.UnpricedUsage, "an explicit zero flat channel ratio is an operator free tariff")

			empty := quota.Compute(quota.ComputeInput{Usage: &rmodel.Usage{}, ModelName: name, GroupRatio: 1, PricingAdaptor: provider})
			require.False(t, empty.UnpricedUsage, "a receipt without tokens has nothing unpriced")
		})
	}

	// Control: whisper-1 has both a token ratio and a duration price; its token
	// receipts keep their established exact token settlement.
	whisper := quota.Compute(quota.ComputeInput{Usage: usage(), ModelName: "whisper-1",
		ModelRatio: provider.GetModelRatio("whisper-1"), GroupRatio: 1, PricingAdaptor: provider})
	require.False(t, whisper.UnpricedUsage)
	require.Empty(t, whisper.BillingIssues)
	require.Positive(t, whisper.TotalQuota)
	require.False(t, math.IsNaN(float64(whisper.TotalQuota)))
}

// nativeLiveReceiptInput is receiptInput priced by a native OpenAI channel:
// GPT-Live is native-only, so an unbound adaptor (no evidence of native
// OpenAI) does not carry its tariff. Parameters: name is the session model and
// records the receipts. Returns: the compute input.
func nativeLiveReceiptInput(name string, records ...realtime.Record) quota.ComputeInput {
	input := receiptInput(name, records...)
	input.PricingAdaptor = &openai.Adaptor{ChannelType: channeltype.OpenAI}
	return input
}
