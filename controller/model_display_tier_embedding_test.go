package controller

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	adaptorpkg "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// geminiTierEmbeddingModel publishes a multimodal embedding block (text
// $0.20/M, image $0.45/M, audio $6.50/M, video $12/M) on the Gemini
// OpenAI-compatible channel type.
const geminiTierEmbeddingModel = "gemini-embedding-2"

// mergeDisplayedEmbedding overlays the non-zero prices of overlay onto base,
// the way billing merges a sparse window embedding overlay. Parameters: base
// and overlay are displayed blocks, either possibly nil. Returns: the merged
// block, nil when both are nil.
func mergeDisplayedEmbedding(base, overlay *EmbeddingDisplayPricing) *EmbeddingDisplayPricing {
	if overlay == nil {
		return base
	}
	if base == nil {
		return overlay
	}
	merged := *base
	merged.TextTokenPrice = cmpOr(overlay.TextTokenPrice, merged.TextTokenPrice)
	merged.ImageTokenPrice = cmpOr(overlay.ImageTokenPrice, merged.ImageTokenPrice)
	merged.AudioTokenPrice = cmpOr(overlay.AudioTokenPrice, merged.AudioTokenPrice)
	merged.VideoTokenPrice = cmpOr(overlay.VideoTokenPrice, merged.VideoTokenPrice)
	merged.DocumentTokenPrice = cmpOr(overlay.DocumentTokenPrice, merged.DocumentTokenPrice)
	merged.UsdPerImage = cmpOr(overlay.UsdPerImage, merged.UsdPerImage)
	merged.UsdPerAudioSecond = cmpOr(overlay.UsdPerAudioSecond, merged.UsdPerAudioSecond)
	merged.UsdPerVideoFrame = cmpOr(overlay.UsdPerVideoFrame, merged.UsdPerVideoFrame)
	merged.UsdPerDocumentPage = cmpOr(overlay.UsdPerDocumentPage, merged.UsdPerDocumentPage)
	return &merged
}

// displayedEmbeddingPrices returns the embedding block and input price the
// display quotes for an embedding prompt of promptTokens: the active window's
// overlay merged onto the base block when a window is shown as active, then
// the last displayed tier row the prompt reaches, whose block is complete.
// Parameters: info is the displayed entry and promptTokens the prompt size.
// Returns: the quoted block and the input price text tokens fall back to.
func displayedEmbeddingPrices(info ModelDisplayInfo, promptTokens int) (*EmbeddingDisplayPricing, float64) {
	shown, input, tiers := info.EmbeddingPricing, info.InputPrice, info.Tiers
	for _, window := range info.TimeWindows {
		if info.ActiveTimeWindow == "" || window.Name != info.ActiveTimeWindow {
			continue
		}
		input = cmpOr(window.Overlay.InputPrice, input)
		shown = mergeDisplayedEmbedding(shown, window.Overlay.EmbeddingPricing)
		tiers = window.Overlay.Tiers
		break
	}
	for _, row := range tiers {
		if promptTokens < row.InputTokenThreshold {
			continue
		}
		// A row carries the complete block, so a row without one quotes none.
		input, shown = row.InputPrice, row.EmbeddingPricing
	}
	return shown, input
}

// embeddingReceipt returns an OpenAI embeddings body whose usage splits the
// prompt into text and image tokens. Parameters: text and image are the
// token counts. Returns: JSON.
func embeddingReceipt(text, image int) string {
	return fmt.Sprintf(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":%q,`+
		`"usage":{"prompt_tokens":%d,"total_tokens":%d,"prompt_tokens_details":{"text_tokens":%d,"image_tokens":%d}}}`,
		geminiTierEmbeddingModel, text+image, text+image, text, image)
}

// TestModelsDisplayTierEmbeddingMatchesRelayCharge pins the tier embedding
// overlay: a channel entry that inherits a provider's embedding block while
// stating its own tiers floors the inherited modality prices at each tier's
// input price, so above a threshold image tokens bill above the base block.
// Each case drives a real embeddings request and requires the displayed
// prices (tier rows included) to quote the settled charge exactly.
func TestModelsDisplayTierEmbeddingMatchesRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	tiers := []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: 2000, Ratio: 1 * m}}
	for _, tc := range []struct {
		name        string
		local       dbmodel.ModelConfigLocal
		text, image int
	}{
		{name: "entry_tier_above_threshold", local: dbmodel.ModelConfigLocal{Tiers: tiers}, text: 1000, image: 2000},
		{name: "entry_tier_below_threshold", local: dbmodel.ModelConfigLocal{Tiers: tiers}, text: 500, image: 1000},
		// $0.30/M lifts text ($0.20/M) but not image ($0.45/M), so the row
		// must carry per-modality prices, not just the tier input price.
		{name: "entry_tier_floors_only_cheaper_modalities", local: dbmodel.ModelConfigLocal{Tiers: []dbmodel.ModelRatioTierLocal{
			{InputTokenThreshold: 2000, Ratio: 0.3 * m}}}, text: 1000, image: 2000},
		{name: "ratio_less_tier_keeps_floor", local: dbmodel.ModelConfigLocal{Tiers: append(append([]dbmodel.ModelRatioTierLocal(nil), tiers...),
			dbmodel.ModelRatioTierLocal{InputTokenThreshold: 2500, CompletionRatio: 2})}, text: 1000, image: 2000},
		{name: "window_tier_above_threshold", local: dbmodel.ModelConfigLocal{Tiers: tiers,
			TimeWindows: []dbmodel.TimeWindowLocal{alwaysWindow("always", dbmodel.ModelConfigLocal{Ratio: 3 * m})}}, text: 1000, image: 2000},
		{name: "window_own_tier_above_threshold", local: dbmodel.ModelConfigLocal{TimeWindows: []dbmodel.TimeWindowLocal{alwaysWindow("always",
			dbmodel.ModelConfigLocal{Tiers: []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: 2000, Ratio: 2 * m}}})}}, text: 1000, image: 2000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, displayParityCase{channelType: channeltype.GeminiOpenAICompatible, models: geminiTierEmbeddingModel,
				configs: map[string]dbmodel.ModelConfigLocal{geminiTierEmbeddingModel: tc.local}, clientModel: geminiTierEmbeddingModel,
				path: "/v1/embeddings", upstreamPath: "/embeddings", respond: jsonUpstream(embeddingReceipt(tc.text, tc.image)),
				body: `{"model":"` + geminiTierEmbeddingModel + `","input":"display parity"}`})
			requireDisplayParitySettled(t, res)
			shown, input := displayedEmbeddingPrices(res.display, tc.text+tc.image)
			require.EqualValues(t, res.charge, int64(math.Ceil(displayedEmbeddingQuote(shown, input, tc.text, tc.image, 0)-1e-9)),
				"display must quote the relay charge: %s", displayJSON(t, res.display))
		})
	}
}

// TestBuildDisplayTiersMergeEmbeddingOverlays pins how tier rows render
// embedding prices: a tier's sparse overlay merges onto the model's block, a
// later tier without one keeps the earlier overlay (billing merges every
// applicable tier), a window's sparse overlay merges onto the base block
// before its tiers apply, and a model without a block shows none.
func TestBuildDisplayTiersMergeEmbeddingOverlays(t *testing.T) {
	m := ratio.MilliTokensUsd
	base := adaptorpkg.ModelConfig{Ratio: 1 * m, CompletionRatio: 1,
		Embedding: &adaptorpkg.EmbeddingPricingConfig{TextTokenRatio: 1 * m, ImageTokenRatio: 3 * m, UsdPerImage: 0.001},
		Tiers: []adaptorpkg.ModelRatioTier{
			{InputTokenThreshold: 1000, Ratio: 2 * m, Embedding: &adaptorpkg.EmbeddingPricingConfig{ImageTokenRatio: 5 * m}},
			{InputTokenThreshold: 2000, CompletionRatio: 2},
		}}
	rows := buildDisplayTiers(base, convertDisplayRatio)
	want := &EmbeddingDisplayPricing{TextTokenPrice: 1, ImageTokenPrice: 5, UsdPerImage: 0.001}
	require.Equal(t, want, rows[0].EmbeddingPricing, "a sparse tier overlay merges onto the block")
	require.Equal(t, want, rows[1].EmbeddingPricing, "a later tier keeps the earlier overlay")

	window := adaptorpkg.ModelConfig{Embedding: &adaptorpkg.EmbeddingPricingConfig{TextTokenRatio: 4 * m}}
	windowRows := buildDisplayTiers(windowTierConfig(base, window), convertDisplayRatio)
	require.Equal(t, &EmbeddingDisplayPricing{TextTokenPrice: 4, ImageTokenPrice: 5, UsdPerImage: 0.001}, windowRows[0].EmbeddingPricing,
		"the window overlay merges onto the block before its tiers apply")

	plain := adaptorpkg.ModelConfig{Ratio: 1 * m, CompletionRatio: 1, Tiers: []adaptorpkg.ModelRatioTier{{InputTokenThreshold: 1000, Ratio: 2 * m}}}
	require.Nil(t, buildDisplayTiers(plain, convertDisplayRatio)[0].EmbeddingPricing, "a model without a block shows none")
}
