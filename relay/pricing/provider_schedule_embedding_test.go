package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// embeddingProviderModel is a provider model whose embedding block prices
// image and video tokens above its text input price.
const embeddingProviderModel = "embedding-provider-model"

// embeddingProviderConfig returns the provider schedule of embeddingProviderModel.
func embeddingProviderConfig() adaptor.ModelConfig {
	return adaptor.ModelConfig{
		Ratio: 1, CompletionRatio: 1,
		Embedding: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 1, ImageTokenRatio: 3, VideoTokenRatio: 3, UsdPerImage: 0.001},
	}
}

// alwaysWindowLocal returns a channel window that is always active.
// Parameters: overlay is the window's sparse overlay. Returns: the window.
func alwaysWindowLocal(overlay model.ModelConfigLocal) model.TimeWindowLocal {
	return model.TimeWindowLocal{Name: "always", TimeZone: "UTC",
		Ranges: []model.ClockRangeLocal{{Start: "00:00", End: "00:00"}}, Overlay: overlay}
}

// TestResolveModelConfigInheritsProviderEmbedding verifies both resolvers
// give a channel entry without ratio and without an embedding block a private
// copy of the provider's embedding block, keep an entry's own block, keep an
// explicit operator ratio flat, and merge an entry window's embedding overlay
// onto the inherited block.
func TestResolveModelConfigInheritsProviderEmbedding(t *testing.T) {
	provider := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{embeddingProviderModel: embeddingProviderConfig()}}
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		local model.ModelConfigLocal
		// want is the expected embedding block; nil means none.
		want *adaptor.EmbeddingPricingConfig
	}{
		{name: "metadata_only", local: model.ModelConfigLocal{MaxTokens: 4096}, want: embeddingProviderConfig().Embedding},
		{name: "explicit_ratio", local: model.ModelConfigLocal{Ratio: 2}},
		{name: "own_block", local: model.ModelConfigLocal{Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 2}},
			want: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 2}},
		{name: "own_window_overlay_merges", local: model.ModelConfigLocal{TimeWindows: []model.TimeWindowLocal{
			alwaysWindowLocal(model.ModelConfigLocal{Embedding: &model.EmbeddingPricingLocal{ImageTokenRatio: 5}}),
		}}, want: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 1, ImageTokenRatio: 5, VideoTokenRatio: 3, UsdPerImage: 0.001}},
		// The window states input 2: inherited token prices never bill below
		// it, prices above it and per-unit prices are kept.
		{name: "own_window_ratio_floors_inherited_prices", local: model.ModelConfigLocal{TimeWindows: []model.TimeWindowLocal{
			alwaysWindowLocal(model.ModelConfigLocal{Ratio: 2}),
		}}, want: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 2, ImageTokenRatio: 3, VideoTokenRatio: 3, UsdPerImage: 0.001}},
		// A modality price the window states itself is kept as stated.
		{name: "own_window_stated_modality_kept", local: model.ModelConfigLocal{TimeWindows: []model.TimeWindowLocal{
			alwaysWindowLocal(model.ModelConfigLocal{Ratio: 4, Embedding: &model.EmbeddingPricingLocal{ImageTokenRatio: 3.5}}),
		}}, want: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 4, ImageTokenRatio: 3.5, VideoTokenRatio: 4, UsdPerImage: 0.001}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configs := map[string]model.ModelConfigLocal{embeddingProviderModel: tc.local}
			full, found := ResolveModelConfig(embeddingProviderModel, configs, provider, at)
			require.True(t, found)
			ratioOnly, found := ResolveModelConfigRatioOnly(embeddingProviderModel, configs, provider, at)
			require.True(t, found)
			require.Equal(t, tc.want, full.Embedding)
			require.Equal(t, tc.want, ratioOnly.Embedding)
			if full.Embedding != nil {
				full.Embedding.ImageTokenRatio = 99
				ratioOnly.Embedding.VideoTokenRatio = 99
			}
		})
	}
	require.Equal(t, embeddingProviderConfig().Embedding, provider.pricing[embeddingProviderModel].Embedding, "the provider catalog must not be mutated")
}

// TestResolveModelConfigEmbeddingInheritanceBoundaries verifies the embedding
// block follows the provider-schedule layers and boundaries: the global
// catalog when the provider does not know the model, never for request-free
// checks (nil provider) or operator-tariff-only models, and a provider
// window's embedding overlay with an inherited block only.
func TestResolveModelConfigEmbeddingInheritanceBoundaries(t *testing.T) {
	setTestGlobalModelConfigs(t, map[string]adaptor.ModelConfig{embeddingProviderModel: embeddingProviderConfig()})
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	metadataOnly := map[string]model.ModelConfigLocal{embeddingProviderModel: {MaxTokens: 4096}}

	global := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{}}
	cfg, found := ResolveModelConfigRatioOnly(embeddingProviderModel, metadataOnly, global, at)
	require.True(t, found)
	require.Equal(t, embeddingProviderConfig().Embedding, cfg.Embedding, "the global catalog's block when the provider does not know the model")

	cfg, found = ResolveModelConfigRatioOnly(embeddingProviderModel, metadataOnly, nil, at)
	require.True(t, found)
	require.Nil(t, cfg.Embedding, "a request-free check never inherits")

	operatorOnly := &operatorTariffMockAdaptor{MockAdaptor: MockAdaptor{pricing: map[string]adaptor.ModelConfig{embeddingProviderModel: embeddingProviderConfig()}},
		operatorOnly: map[string]bool{embeddingProviderModel: true}}
	cfg, found = ResolveModelConfig(embeddingProviderModel, metadataOnly, operatorOnly, at)
	require.True(t, found)
	require.Nil(t, cfg.Embedding, "an operator-tariff-only model never borrows the provider block")

	windowed := embeddingProviderConfig()
	windowed.TimeWindows = []adaptor.TimeWindow{{Name: "surcharge", TimeZone: "UTC", DateFrom: "2026-11-23",
		Ranges:  []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
		Overlay: adaptor.ModelConfig{Ratio: 10, Embedding: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 10}}}}
	provider := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{embeddingProviderModel: windowed}}
	cfg, found = ResolveModelConfigRatioOnly(embeddingProviderModel, metadataOnly, provider, at)
	require.True(t, found)
	require.Equal(t, &adaptor.EmbeddingPricingConfig{TextTokenRatio: 10, ImageTokenRatio: 3, VideoTokenRatio: 3, UsdPerImage: 0.001}, cfg.Embedding,
		"the inherited block follows the provider window's embedding overlay")
	cfg, found = ResolveUnwindowedModelConfig(embeddingProviderModel, metadataOnly, provider)
	require.True(t, found)
	require.Equal(t, embeddingProviderConfig().Embedding, cfg.Embedding,
		"the unwindowed block is the provider's base block")

	ownBlock := map[string]model.ModelConfigLocal{embeddingProviderModel: {Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 2}}}
	cfg, found = ResolveModelConfigRatioOnly(embeddingProviderModel, ownBlock, provider, at)
	require.True(t, found)
	require.InDelta(t, 10, cfg.Ratio, 1e-12, "the entry still inherits the provider window's input price")
	require.Equal(t, &adaptor.EmbeddingPricingConfig{TextTokenRatio: 2}, cfg.Embedding, "an entry's own block ignores the provider window's embedding overlay")
}
