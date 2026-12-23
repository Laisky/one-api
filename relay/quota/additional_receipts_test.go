package quota_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// settlementInput returns the settlement input of a first-party Claude Sonnet 5.6
// request (USD 2 in, 10 out per million) whose work is described by receipts.
func settlementInput(receipts ...relaymodel.UsageReceipt) quota.ComputeInput {
	return quota.ComputeInput{ModelName: "claude-sonnet-5-6", ModelRatio: 1, GroupRatio: 1, PricingAdaptor: &anthropic.Adaptor{},
		Usage: &relaymodel.Usage{PromptTokens: 1, CompletionTokens: 1, SettlementReceipts: receipts}}
}

// TestSettlementReceiptsUseTheirOwnTariff prices parts of one request that ran on
// different models, speeds and locations with the request's group ratio, residency
// surcharge, tool cost and channel price overrides.
func TestSettlementReceiptsUseTheirOwnTariff(t *testing.T) {
	t.Parallel()
	own := relaymodel.UsageReceipt{PromptTokens: 1000, CompletionTokens: 1000}
	// USD 4/20 per million, doubled at fast speed.
	advisor := relaymodel.UsageReceipt{Model: "claude-opus-5-5", PromptTokens: 1000, CompletionTokens: 1000}
	const ownQuota, advisorQuota = 6000, 12_000

	result := quota.Compute(settlementInput(own, advisor))
	require.EqualValues(t, ownQuota+advisorQuota, result.TotalQuota)
	require.Equal(t, 2000, result.PromptTokens, "every billed token is reported to the log")
	require.InDelta(t, 1, result.UsedModelRatio, 1e-9, "the log shows the requested model's ratio")
	require.False(t, result.UnpricedUsage)

	fast := advisor
	fast.Speed = "fast"
	require.EqualValues(t, ownQuota+2*advisorQuota, quota.Compute(settlementInput(own, fast)).TotalQuota)

	// A speed the provider did not state for the part counts only where it exists.
	assumed := fast
	assumed.SpeedAssumed = true
	require.EqualValues(t, ownQuota+2*advisorQuota, quota.Compute(settlementInput(own, assumed)).TotalQuota)
	assumed.Model = "claude-opus-5-6"
	result = quota.Compute(settlementInput(own, assumed))
	require.EqualValues(t, ownQuota+advisorQuota, result.TotalQuota)
	require.False(t, result.UnpricedUsage)

	input := settlementInput(own, advisor)
	input.GroupRatio, input.ResidencyMultiplier, input.Usage.ToolsCost = 2, 1.1, 77
	require.InDelta(t, (ownQuota+advisorQuota)*2.2+77, quota.Compute(input).TotalQuota, 2)

	// The channel's price for the other model wins over the catalog.
	input = settlementInput(own, advisor)
	input.ChannelModelConfigs = map[string]model.ModelConfigLocal{"claude-opus-5-5": {Ratio: 10, CompletionRatio: 2}}
	require.EqualValues(t, ownQuota+30_000, quota.Compute(input).TotalQuota)
	input = settlementInput(own, advisor)
	input.ChannelModelRatio = map[string]float64{"claude-opus-5-5": 10}
	require.EqualValues(t, ownQuota+60_000, quota.Compute(input).TotalQuota)

	// Parts state cached tokens apart. The log keeps a prompt that includes them, and
	// the factor of the price when all parts share it.
	input = settlementInput(relaymodel.UsageReceipt{PromptTokens: 1000, CachedTokens: 3000, InferenceGeo: "us"}, relaymodel.UsageReceipt{Model: "claude-opus-5-5", PromptTokens: 500, InferenceGeo: "us"})
	input.Usage.PromptTokens, input.Usage.PromptCache = 4500, relaymodel.PromptCacheIncluded
	result = quota.Compute(input)
	require.Equal(t, 4500, result.PromptTokens)
	require.InDelta(t, 1.1, result.ProcessingMultiplier, 1e-9)
	input.Usage.SettlementReceipts[1].InferenceGeo = ""
	require.Zero(t, quota.Compute(input).ProcessingMultiplier, "no single factor reproduces the charge")

	// Empty parts and an impossible sum neither charge nor refund.
	require.EqualValues(t, ownQuota, quota.Compute(settlementInput(relaymodel.UsageReceipt{Model: "claude-opus-5-5"}, own)).TotalQuota)
	huge := relaymodel.UsageReceipt{Model: "claude-opus-5-5", PromptTokens: math.MaxInt / 4, CompletionTokens: math.MaxInt / 4}
	require.Positive(t, quota.Compute(settlementInput(own, huge, huge)).TotalQuota)
}

// TestUnknownReceiptModelIsNeverCheaperThanTheRequest proves work of an unlisted
// model costs at least the dearest catalog price and the requested model's price.
func TestUnknownReceiptModelIsNeverCheaperThanTheRequest(t *testing.T) {
	t.Parallel()
	unknown := relaymodel.UsageReceipt{Model: "claude-unlisted-9", PromptTokens: 1000, CompletionTokens: 1000}
	result := quota.Compute(settlementInput(unknown))
	// Claude Opus 4 (USD 15/75) is the dearest listed model.
	require.EqualValues(t, 45_000, result.TotalQuota)
	require.True(t, result.UnpricedUsage)

	input := settlementInput(unknown)
	input.ChannelModelConfigs = map[string]model.ModelConfigLocal{input.ModelName: {Ratio: 100, CompletionRatio: 5}}
	input.ModelRatio = 100
	require.EqualValues(t, 600_000, quota.Compute(input).TotalQuota)
}

// TestProcessingAdmissionFactor covers the factor flat admission quotes use for
// the processing a request asks for.
func TestProcessingAdmissionFactor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model, speed, geo string
		residency, want   float64
	}{
		{"claude-opus-5-5", "", "", 0, 1},
		{"claude-opus-5-5", "standard", "global", 1, 1},
		{"claude-opus-5-5", "fast", "", 0, 2},
		{"claude-opus-5-5", "", "us", 0, 1.1},
		{"claude-opus-5-5", "fast", "us", 0, 2.2},
		{"claude-opus-5-5", "", "", 1.1, 1.1},
		// Without a published fast price the factor is the one settlement charges.
		{"claude-sonnet-5-6", "fast", "", 1.1, 2.2},
	} {
		input := quota.ComputeInput{ModelName: tc.model, PricingAdaptor: &anthropic.Adaptor{}, ResidencyMultiplier: tc.residency,
			Usage: &relaymodel.Usage{Speed: tc.speed, InferenceGeo: tc.geo}}
		require.InDelta(t, tc.want, quota.ProcessingAdmissionFactor(input), 1e-9, "%+v", tc)
	}
	require.InDelta(t, 1, quota.ProcessingAdmissionFactor(quota.ComputeInput{ModelName: "claude-opus-5-5", PricingAdaptor: &anthropic.Adaptor{}}), 1e-9)
}
