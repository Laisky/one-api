package quota_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	model "github.com/Laisky/one-api/model"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// doubaoVisionUsage returns a doubao-embedding-vision receipt of text, image
// and video tokens. Parameters: text, image and video are the token counts.
// Returns: the usage, whose prompt total is their sum.
func doubaoVisionUsage(text, image, video int) *relaymodel.Usage {
	return &relaymodel.Usage{PromptTokens: text + image + video, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{
		TextTokens: text, ImageTokens: image, VideoTokens: video,
	}}
}

// TestComputeEntryTierFloorsInheritedEmbeddingTariff verifies a doubao channel
// entry that sets no ratio and no embedding block but states its own tiers
// never bills a classified modality token below the input price its applicable
// tier states. The provider publishes text CNY 0.7 and image/video CNY 1.8 per
// million; the entry states CNY 2.5 (or 1.0) per million from 3,000 prompt
// tokens. Before the fix every token above the threshold billed the inherited
// provider modality prices, undercutting the tier the entry states. Below the
// threshold the entry bills the provider's block unchanged, and an entry with
// its own embedding block keeps the prices it states.
func TestComputeEntryTierFloorsInheritedEmbeddingTariff(t *testing.T) {
	t.Parallel()
	const name = "doubao-embedding-vision"
	provider := channelPricingAdaptor(t, channeltype.Doubao)
	r := billingratio.MilliTokensRmb
	tiers := func(ratio float64) []model.ModelRatioTierLocal {
		return []model.ModelRatioTierLocal{{InputTokenThreshold: 3000, Ratio: ratio}}
	}
	for _, tc := range []struct {
		name  string
		local model.ModelConfigLocal
		usage *relaymodel.Usage
		want  int64
	}{
		{
			name:  "tier_above_every_modality_floors_all",
			local: model.ModelConfigLocal{Tiers: tiers(2.5 * r)},
			usage: doubaoVisionUsage(1000, 2000, 500),
			want:  embeddingQuota(1000, 2000, 500, 2.5*r, 2.5*r, 2.5*r),
		},
		{
			// The tier floors text only: the provider's image and video
			// prices already exceed it and are never discounted.
			name:  "tier_between_modalities_floors_cheaper_ones",
			local: model.ModelConfigLocal{Tiers: tiers(1.0 * r)},
			usage: doubaoVisionUsage(1000, 2000, 500),
			want:  embeddingQuota(1000, 2000, 500, 1.0*r, 1.8*r, 1.8*r),
		},
		{
			name:  "below_threshold_bills_provider_block",
			local: model.ModelConfigLocal{Tiers: tiers(2.5 * r)},
			usage: doubaoVisionUsage(500, 1500, 500),
			want:  embeddingQuota(500, 1500, 500, 0.7*r, 1.8*r, 1.8*r),
		},
		{
			// A later tier that omits its ratio keeps the earlier tier's
			// input price, and so its floor.
			name: "ratio_less_later_tier_keeps_floor",
			local: model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{
				{InputTokenThreshold: 3000, Ratio: 2.5 * r}, {InputTokenThreshold: 3200, CompletionRatio: 2},
			}},
			usage: doubaoVisionUsage(1000, 2000, 500),
			want:  embeddingQuota(1000, 2000, 500, 2.5*r, 2.5*r, 2.5*r),
		},
		{
			name: "own_embedding_block_keeps_stated_prices",
			local: model.ModelConfigLocal{Tiers: tiers(2.5 * r),
				Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5 * r, ImageTokenRatio: 1.5 * r}},
			usage: doubaoVisionUsage(1000, 2000, 500),
			want:  embeddingQuota(1000, 2000, 500, 0.5*r, 1.5*r, 0.5*r),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := quotautil.Compute(channelComputeInput(t, name, tc.local, provider, tc.usage))
			require.Equal(t, tc.want, result.TotalQuota)
		})
	}
}

// TestComputeEntryTierEmbeddingFloorPlainPromptUnchanged verifies a receipt
// without modality details, as an embedding reservation estimates, still bills
// the applicable entry tier's input price for every prompt token.
func TestComputeEntryTierEmbeddingFloorPlainPromptUnchanged(t *testing.T) {
	t.Parallel()
	const name = "doubao-embedding-vision"
	provider := channelPricingAdaptor(t, channeltype.Doubao)
	r := billingratio.MilliTokensRmb
	local := model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 3000, Ratio: 2.5 * r}}}
	result := quotautil.Compute(channelComputeInput(t, name, local, provider, &relaymodel.Usage{PromptTokens: 3500}))
	require.Equal(t, int64(math.Ceil(3500*2.5*r)), result.TotalQuota)
}

// TestComputeEntryTierFloorsInheritedProviderWindowBlock verifies a
// metadata-only DeepInfra google/embeddinggemma-300m entry that states its own
// USD 0.01 per million tier from 1,000 prompt tokens: before the provider's
// 2026-11-23 forwarding window the tier floors the inherited USD 0.002 text
// price, and inside the window the provider's USD 0.02 surcharge is kept.
// Before the fix the pre-window receipt billed USD 0.002.
func TestComputeEntryTierFloorsInheritedProviderWindowBlock(t *testing.T) {
	t.Parallel()
	const name = "google/embeddinggemma-300m"
	provider := channelPricingAdaptor(t, channeltype.DeepInfra)
	m := billingratio.MilliTokensUsd
	local := model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 0.01 * m}}}
	for _, tc := range []struct {
		name string
		at   time.Time
		want int64
	}{
		{name: "before_forwarding", at: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC), want: int64(math.Ceil(100_000 * 0.01 * m))},
		{name: "after_forwarding", at: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), want: int64(math.Ceil(100_000 * 0.02 * m))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			input := channelComputeInput(t, name, local, provider, &relaymodel.Usage{PromptTokens: 100_000,
				PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 100_000}})
			input.RequestTime = tc.at
			input.ModelRatio = pricing.ResolveModelRatioAt(name, input.ChannelModelConfigs, input.ChannelModelRatio, provider, tc.at)
			require.Equal(t, tc.want, quotautil.Compute(input).TotalQuota)
		})
	}
}
