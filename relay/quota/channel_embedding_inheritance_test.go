package quota_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	model "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// channelPricingAdaptor returns the pricing adaptor the relay controllers use
// for a channel of channelType (see relay/controller resolvePricingAdaptor).
// Parameters: t owns assertions and channelType is the channel type. Returns:
// the adaptor, told its channel type when it serves several.
func channelPricingAdaptor(t *testing.T, channelType int) adaptor.Adaptor {
	t.Helper()
	provider := relay.GetAdaptor(channeltype.ToAPIType(channelType))
	require.NotNil(t, provider)
	if aware, ok := provider.(adaptor.ChannelTypeAware); ok {
		aware.SetChannelType(channelType)
	}
	return provider
}

// providerOnlyComputeInput builds the ComputeInput for a channel without any
// model_configs entry, the provider-priced control. Parameters: name is the
// model, provider the pricing adaptor, usage the receipt and at the request
// time. Returns: the input, at group ratio 1.
func providerOnlyComputeInput(name string, provider adaptor.Adaptor, usage *relaymodel.Usage, at time.Time) quotautil.ComputeInput {
	return quotautil.ComputeInput{
		Usage: usage, ModelName: name,
		ModelRatio: pricing.ResolveModelRatioAt(name, nil, nil, provider, at),
		GroupRatio: 1, PricingAdaptor: provider, RequestTime: at,
	}
}

// embeddingQuota prices a modality receipt the way computeEmbeddingPromptCost
// does at group ratio 1, in the same summation order. Parameters: text, image
// and video are token counts and their ratios. Returns: the ceiled quota.
func embeddingQuota(text, image, video int, textRatio, imageRatio, videoRatio float64) int64 {
	cost := float64(text)*textRatio*1 + float64(image)*imageRatio*1 + float64(video)*videoRatio*1
	return int64(math.Ceil(cost))
}

// TestComputeChannelEntryInheritsProviderEmbeddingTariff verifies a doubao
// channel entry that sets no ratio and no embedding block bills a multimodal
// embedding receipt at the provider's modality prices (text CNY 0.7, image
// and video CNY 1.8 per million), exactly as a channel without the entry does.
// Before the fix a metadata-only entry dropped the provider's embedding block
// and billed image and video tokens at the CNY 0.7 text input price. An entry
// with its own ratio keeps its flat schedule; an entry with its own embedding
// block uses that block.
func TestComputeChannelEntryInheritsProviderEmbeddingTariff(t *testing.T) {
	t.Parallel()
	const name = "doubao-embedding-vision"
	provider := channelPricingAdaptor(t, channeltype.Doubao)
	r := billingratio.MilliTokensRmb
	usage := func() *relaymodel.Usage {
		return &relaymodel.Usage{PromptTokens: 3500, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{
			TextTokens: 1000, ImageTokens: 2000, VideoTokens: 500,
		}}
	}
	providerPrice := embeddingQuota(1000, 2000, 500, 0.7*r, 1.8*r, 1.8*r)

	control := quotautil.Compute(providerOnlyComputeInput(name, provider, usage(), channelTierAt))
	require.Equal(t, providerPrice, control.TotalQuota, "a channel without an entry bills the provider's modality prices")

	for _, tc := range []struct {
		name  string
		local model.ModelConfigLocal
		want  int64
	}{
		{
			name:  "metadata_only_entry_inherits_provider_embedding",
			local: model.ModelConfigLocal{MaxTokens: 4096},
			want:  providerPrice,
		},
		{
			name:  "operator_ratio_keeps_flat_schedule",
			local: model.ModelConfigLocal{Ratio: 1.0 * r},
			want:  int64(math.Ceil(3500 * 1.0 * r)),
		},
		{
			// Video omits a price, so it follows the entry's own text price.
			name:  "own_embedding_block_replaces_provider_block",
			local: model.ModelConfigLocal{Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5 * r, ImageTokenRatio: 3 * r}},
			want:  embeddingQuota(1000, 2000, 500, 0.5*r, 3*r, 0.5*r),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := quotautil.Compute(channelComputeInput(t, name, tc.local, provider, usage()))
			require.Equal(t, tc.want, result.TotalQuota)
		})
	}
}

// TestComputeInheritedEmbeddingTariffFollowsTimeWindows verifies the time
// windows that apply to an inherited embedding block. A doubao entry window
// that reprices one modality merges onto the inherited provider block, so
// video keeps the provider's CNY 1.8 instead of falling back to the text
// price. A window that states only an input ratio never lets an inherited
// modality price undercut it, and never discounts one below the provider's.
func TestComputeInheritedEmbeddingTariffFollowsTimeWindows(t *testing.T) {
	t.Parallel()
	const name = "doubao-embedding-vision"
	provider := channelPricingAdaptor(t, channeltype.Doubao)
	r := billingratio.MilliTokensRmb
	always := []model.ClockRangeLocal{{Start: "00:00", End: "00:00"}}
	window := func(overlay model.ModelConfigLocal) model.ModelConfigLocal {
		return model.ModelConfigLocal{TimeWindows: []model.TimeWindowLocal{{Name: "always", TimeZone: "UTC", Ranges: always, Overlay: overlay}}}
	}
	for _, tc := range []struct {
		name  string
		local model.ModelConfigLocal
		want  int64
	}{
		{
			name:  "window_embedding_overlay_merges_onto_inherited_block",
			local: window(model.ModelConfigLocal{Embedding: &model.EmbeddingPricingLocal{ImageTokenRatio: 2.5 * r}}),
			want:  embeddingQuota(1000, 2000, 500, 0.7*r, 2.5*r, 1.8*r),
		},
		{
			name:  "window_surcharge_ratio_floors_inherited_modalities",
			local: window(model.ModelConfigLocal{Ratio: 2 * r}),
			want:  embeddingQuota(1000, 2000, 500, 2*r, 2*r, 2*r),
		},
		{
			name:  "window_discount_ratio_keeps_provider_modalities",
			local: window(model.ModelConfigLocal{Ratio: 0.5 * r}),
			want:  embeddingQuota(1000, 2000, 500, 0.7*r, 1.8*r, 1.8*r),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			usage := &relaymodel.Usage{PromptTokens: 3500, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{
				TextTokens: 1000, ImageTokens: 2000, VideoTokens: 500,
			}}
			result := quotautil.Compute(channelComputeInput(t, name, tc.local, provider, usage))
			require.Equal(t, tc.want, result.TotalQuota)
		})
	}
}

// TestComputeInheritedEmbeddingTariffFollowsProviderWindow verifies a
// metadata-only DeepInfra entry for google/embeddinggemma-300m inherits the
// provider window that reprices the embedding block tenfold from 2026-11-23
// UTC (USD 0.02 instead of 0.002 per million), matching a channel without the
// entry on both sides of the boundary.
func TestComputeInheritedEmbeddingTariffFollowsProviderWindow(t *testing.T) {
	t.Parallel()
	const name = "google/embeddinggemma-300m"
	provider := channelPricingAdaptor(t, channeltype.DeepInfra)
	usage := func() *relaymodel.Usage {
		return &relaymodel.Usage{PromptTokens: 100_000, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 100_000}}
	}
	for _, tc := range []struct {
		name string
		at   time.Time
		want int64
	}{
		{name: "before_forwarding", at: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC), want: int64(math.Ceil(100_000 * 0.002 * billingratio.MilliTokensUsd))},
		{name: "after_forwarding", at: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), want: int64(math.Ceil(100_000 * 0.02 * billingratio.MilliTokensUsd))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			control := quotautil.Compute(providerOnlyComputeInput(name, provider, usage(), tc.at))
			require.Equal(t, tc.want, control.TotalQuota, "the provider-priced control")

			input := channelComputeInput(t, name, model.ModelConfigLocal{MaxTokens: 2048}, provider, usage())
			input.RequestTime = tc.at
			input.ModelRatio = pricing.ResolveModelRatioAt(name, input.ChannelModelConfigs, input.ChannelModelRatio, provider, tc.at)
			require.Equal(t, tc.want, quotautil.Compute(input).TotalQuota)
		})
	}
}
