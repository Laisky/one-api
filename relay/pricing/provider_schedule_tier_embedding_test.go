package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// tierEmbeddingAt is the request time of these fixtures.
var tierEmbeddingAt = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

// embeddingAt resolves modelName for the channel configs and returns the
// embedding block billing selects for a prompt of promptTokens.
// Parameters: t owns assertions, configs are the channel model_configs, provider
// the pricing adaptor, at the request time and promptTokens the prompt size.
// Returns: the selected block.
func embeddingAt(t *testing.T, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time, promptTokens int) *adaptor.EmbeddingPricingConfig {
	t.Helper()
	cfg, found := ResolveModelConfigRatioOnly(embeddingProviderModel, configs, provider, at)
	require.True(t, found)
	full, found := ResolveModelConfig(embeddingProviderModel, configs, provider, at)
	require.True(t, found)
	selected := ResolveEffectivePricingForUsageFromConfig(promptTokens, 0, cfg).Embedding
	require.Equal(t, selected, ResolveEffectivePricingForUsageFromConfig(promptTokens, 0, full).Embedding,
		"both resolvers select the same block")
	return selected
}

// embeddingBlock returns a block pricing text, image and video tokens with
// the provider fixture's per-image price. Parameters: text, image and video
// are the token ratios. Returns: the block.
func embeddingBlock(text, image, video float64) *adaptor.EmbeddingPricingConfig {
	return &adaptor.EmbeddingPricingConfig{TextTokenRatio: text, ImageTokenRatio: image, VideoTokenRatio: video, UsdPerImage: 0.001}
}

// TestEntryTiersFloorInheritedEmbeddingBlock verifies a channel entry without
// ratio and embedding block that states its own tiers bills every inherited
// token modality price at least at the input ratio of the applicable tier,
// while below the first tier the inherited block applies unchanged. A tier
// without a ratio keeps the earlier tier's price and floor, and the per-image
// price is never changed. The provider catalog is never mutated.
func TestEntryTiersFloorInheritedEmbeddingBlock(t *testing.T) {
	provider := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{embeddingProviderModel: embeddingProviderConfig()}}
	configs := map[string]model.ModelConfigLocal{embeddingProviderModel: {Tiers: []model.ModelRatioTierLocal{
		{InputTokenThreshold: 1000, Ratio: 2},
		{InputTokenThreshold: 2000, CompletionRatio: 2},
		{InputTokenThreshold: 3000, Ratio: 4},
	}}}
	cfg, found := ResolveModelConfigRatioOnly(embeddingProviderModel, configs, provider, tierEmbeddingAt)
	require.True(t, found)
	require.Equal(t, embeddingProviderConfig().Embedding, cfg.Embedding, "the base block stays the provider's")
	require.Equal(t, embeddingProviderConfig().Embedding, ResolveTariff(TariffQuery{Model: embeddingProviderModel, Configs: configs, Provider: provider}).Token.Embedding,
		"the display block is the base block")

	for _, tc := range []struct {
		name   string
		prompt int
		want   *adaptor.EmbeddingPricingConfig
	}{
		{name: "below_first_tier", prompt: 500, want: embeddingBlock(1, 3, 3)},
		{name: "tier_floors_cheaper_modalities", prompt: 1500, want: embeddingBlock(2, 3, 3)},
		{name: "ratio_less_tier_keeps_floor", prompt: 2500, want: embeddingBlock(2, 3, 3)},
		{name: "tier_floors_every_modality", prompt: 3500, want: embeddingBlock(4, 4, 4)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, embeddingAt(t, configs, provider, tierEmbeddingAt, tc.prompt))
		})
	}

	selected := embeddingAt(t, configs, provider, tierEmbeddingAt, 3500)
	selected.ImageTokenRatio = 99
	require.Equal(t, embeddingBlock(4, 4, 4), embeddingAt(t, configs, provider, tierEmbeddingAt, 3500), "resolutions never share blocks")
	require.Equal(t, embeddingProviderConfig(), provider.pricing[embeddingProviderModel], "the provider catalog must not be mutated")
}

// TestTierEmbeddingFloorBoundaries verifies who the tier floor applies to:
// the provider's own tiers and block stay exactly as published, an entry that
// inherits both bills as the provider does, an entry with its own block keeps
// its stated prices, and an explicit operator ratio inherits no block.
func TestTierEmbeddingFloorBoundaries(t *testing.T) {
	tiered := embeddingProviderConfig()
	tiered.Tiers = []adaptor.ModelRatioTier{{InputTokenThreshold: 1000, Ratio: 5}}
	provider := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{embeddingProviderModel: tiered}}
	ownTiers := []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 5}}

	require.Equal(t, embeddingBlock(1, 3, 3), embeddingAt(t, nil, provider, tierEmbeddingAt, 1500), "the provider's published schedule")
	require.Equal(t, embeddingBlock(1, 3, 3), embeddingAt(t, map[string]model.ModelConfigLocal{embeddingProviderModel: {MaxTokens: 4096}},
		provider, tierEmbeddingAt, 1500), "an entry inheriting the provider's tiers bills as the provider")
	require.Equal(t, &adaptor.EmbeddingPricingConfig{TextTokenRatio: 0.5, ImageTokenRatio: 2},
		embeddingAt(t, map[string]model.ModelConfigLocal{embeddingProviderModel: {Tiers: ownTiers,
			Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 0.5, ImageTokenRatio: 2}}}, provider, tierEmbeddingAt, 1500),
		"an entry's own block keeps its stated prices")
	require.Nil(t, embeddingAt(t, map[string]model.ModelConfigLocal{embeddingProviderModel: {Ratio: 2, Tiers: ownTiers}},
		provider, tierEmbeddingAt, 1500), "an explicit operator ratio inherits no block")
}

// TestTierEmbeddingFloorComposesWithWindows verifies the tier floor inside an
// active window: the tiers that apply there (the entry's own, or the window's
// own) floor the window's inherited block at their input ratio above their
// threshold, the window's ratio floors it below, a modality price the window
// states is kept as stated, and an inherited provider window's embedding
// surcharge is never lowered by an entry tier.
func TestTierEmbeddingFloorComposesWithWindows(t *testing.T) {
	provider := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{embeddingProviderModel: embeddingProviderConfig()}}
	ownTiers := []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 5}}
	for _, tc := range []struct {
		name         string
		local        model.ModelConfigLocal
		below, above *adaptor.EmbeddingPricingConfig
	}{
		{
			name: "own_window_ratio_and_stated_modality_over_entry_tiers",
			local: model.ModelConfigLocal{Tiers: ownTiers, TimeWindows: []model.TimeWindowLocal{alwaysWindowLocal(
				model.ModelConfigLocal{Ratio: 2, Embedding: &model.EmbeddingPricingLocal{ImageTokenRatio: 2.5}})}},
			below: embeddingBlock(2, 2.5, 3),
			above: embeddingBlock(5, 2.5, 5),
		},
		{
			// Above the threshold the entry tier states input 2, below the
			// window's 6, so the floor follows the tier's price.
			name: "entry_tier_below_window_ratio",
			local: model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 2}},
				TimeWindows: []model.TimeWindowLocal{alwaysWindowLocal(model.ModelConfigLocal{Ratio: 6})}},
			below: embeddingBlock(6, 6, 6),
			above: embeddingBlock(2, 3, 3),
		},
		{
			name: "own_window_tiers_without_entry_tiers",
			local: model.ModelConfigLocal{TimeWindows: []model.TimeWindowLocal{alwaysWindowLocal(
				model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 6}}})}},
			below: embeddingBlock(1, 3, 3),
			above: embeddingBlock(6, 6, 6),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configs := map[string]model.ModelConfigLocal{embeddingProviderModel: tc.local}
			require.Equal(t, tc.below, embeddingAt(t, configs, provider, tierEmbeddingAt, 500))
			require.Equal(t, tc.above, embeddingAt(t, configs, provider, tierEmbeddingAt, 1500))
		})
	}

	// The provider window surcharges text to 10 from 2026-11-23 UTC.
	windowed := embeddingProviderConfig()
	windowed.TimeWindows = []adaptor.TimeWindow{{Name: "surcharge", TimeZone: "UTC", DateFrom: "2026-11-23",
		Ranges:  []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
		Overlay: adaptor.ModelConfig{Ratio: 10, Embedding: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 10}}}}
	surcharged := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{embeddingProviderModel: windowed}}
	configs := map[string]model.ModelConfigLocal{embeddingProviderModel: {Tiers: ownTiers}}
	before := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	require.Equal(t, embeddingBlock(5, 5, 5), embeddingAt(t, configs, surcharged, before, 1500), "the entry tier floors the base block")
	require.Equal(t, embeddingBlock(10, 3, 3), embeddingAt(t, configs, surcharged, tierEmbeddingAt, 500), "the provider window's block below the tier")
	require.Equal(t, embeddingBlock(10, 5, 5), embeddingAt(t, configs, surcharged, tierEmbeddingAt, 1500),
		"the entry tier floors the window's block and never lowers its surcharge")
}

// TestModelConfigCloneCopiesTierEmbedding verifies a cloned config owns its
// tiers' embedding overlays.
func TestModelConfigCloneCopiesTierEmbedding(t *testing.T) {
	cfg := adaptor.ModelConfig{Tiers: []adaptor.ModelRatioTier{{InputTokenThreshold: 1, Embedding: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 1}}}}
	clone := cfg.Clone()
	clone.Tiers[0].Embedding.TextTokenRatio = 2
	require.InDelta(t, 1, cfg.Tiers[0].Embedding.TextTokenRatio, 1e-12)
}
