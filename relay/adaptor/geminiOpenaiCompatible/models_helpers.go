package geminiOpenaiCompatible

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// geminiImageConfig returns the baseline image metadata for Gemini image generation models.
func geminiImageConfig(pricePerImage float64) *adaptor.ImagePricingConfig {
	return &adaptor.ImagePricingConfig{
		PricePerImageUsd: pricePerImage,
		DefaultSize:      "1024x1024",
		DefaultQuality:   "standard",
		MinImages:        1,
		SizeMultipliers: map[string]float64{
			"1024x1024": 1,
		},
	}
}

const (
	gemini3ProImageBasePrice = 0.134
	gemini3ProImage4KPrice   = 0.24

	gemini31FlashImage512Price = 0.045
	gemini31FlashImage1KPrice  = 0.067
	gemini31FlashImage2KPrice  = 0.101
	gemini31FlashImage4KPrice  = 0.151 // 4K (2520 tokens) = $0.151/image per Google pricing footnote

	geminiEmbedding001TextPrice              = 0.15
	geminiEmbedding2PreviewTextPrice         = 0.20
	geminiEmbedding2PreviewImagePrice        = 0.45
	geminiEmbedding2PreviewAudioPrice        = 6.50
	geminiEmbedding2PreviewVideoPrice        = 12.00
	geminiEmbedding2PreviewUsdPerImage       = 0.00012
	geminiEmbedding2PreviewUsdPerAudioSecond = 0.00016
	geminiEmbedding2PreviewUsdPerVideoFrame  = 0.00079
)

// geminiEmbedding2PreviewConfig returns the multimodal embedding pricing metadata Google publishes for Gemini embedding preview.
func geminiEmbedding2PreviewConfig() *adaptor.EmbeddingPricingConfig {
	return &adaptor.EmbeddingPricingConfig{
		TextTokenRatio:    geminiEmbedding2PreviewTextPrice * ratio.MilliTokensUsd,
		ImageTokenRatio:   geminiEmbedding2PreviewImagePrice * ratio.MilliTokensUsd,
		AudioTokenRatio:   geminiEmbedding2PreviewAudioPrice * ratio.MilliTokensUsd,
		VideoTokenRatio:   geminiEmbedding2PreviewVideoPrice * ratio.MilliTokensUsd,
		UsdPerImage:       geminiEmbedding2PreviewUsdPerImage,
		UsdPerAudioSecond: geminiEmbedding2PreviewUsdPerAudioSecond,
		UsdPerVideoFrame:  geminiEmbedding2PreviewUsdPerVideoFrame,
	}
}

// gemini3ProImageConfig encodes the multi-tier pricing Google published for Gemini 3 Pro Image Preview.
// 1K/2K renders cost $0.134 per image, while 4K outputs are billed at $0.24 per image.
func gemini3ProImageConfig() *adaptor.ImagePricingConfig {
	return &adaptor.ImagePricingConfig{
		PricePerImageUsd: gemini3ProImageBasePrice,
		DefaultSize:      "1024x1024",
		DefaultQuality:   "standard",
		MinImages:        1,
		SizeMultipliers: map[string]float64{
			"1024x1024": 1,
			"2048x2048": 1,
			"4096x4096": gemini3ProImage4KPrice / gemini3ProImageBasePrice,
		},
	}
}

// gemini31FlashImageConfig encodes the image-size tiered pricing Google published for Gemini 3.1 Flash Image Preview.
// 512/1K/2K/4K outputs are billed at $0.045/$0.067/$0.101/$0.151 per image.
func gemini31FlashImageConfig() *adaptor.ImagePricingConfig {
	return &adaptor.ImagePricingConfig{
		PricePerImageUsd: gemini31FlashImage1KPrice,
		DefaultSize:      "1024x1024",
		DefaultQuality:   "standard",
		MinImages:        1,
		SizeMultipliers: map[string]float64{
			"512x512":   gemini31FlashImage512Price / gemini31FlashImage1KPrice,
			"1024x1024": 1,
			"2048x2048": gemini31FlashImage2KPrice / gemini31FlashImage1KPrice,
			"4096x4096": gemini31FlashImage4KPrice / gemini31FlashImage1KPrice,
		},
	}
}

// Prices that several entries share. Sources: https://ai.google.dev/gemini-api/docs/pricing.
// Audio.PromptRatio is relative to the text input price of the entry, and Audio.CompletionRatio
// to its audio input price.
var (
	// gemini25ProTiers charges $2.50 in / $15.00 out / $0.25 cached beyond 200,000 input tokens.
	gemini25ProTiers = []adaptor.ModelRatioTier{
		{
			Ratio:               2.5 * ratio.MilliTokensUsd,
			CompletionRatio:     15.0 / 2.5,
			CachedInputRatio:    0.25 * ratio.MilliTokensUsd,
			InputTokenThreshold: 200001,
		},
	}
	gemini25FlashAudio = &adaptor.AudioPricingConfig{
		PromptRatio:     1.00 / 0.30,
		CompletionRatio: 0.30,
	}
	gemini25FlashLiteAudio = &adaptor.AudioPricingConfig{
		PromptRatio:     0.30 / 0.10,
		CompletionRatio: 0.10 / 0.30,
	}
	gemini3FlashAudio = &adaptor.AudioPricingConfig{
		PromptRatio:     1.00 / 0.50,
		CompletionRatio: 3.00 / 1.00,
	}
	// gemini31FlashLivePreviewAudio: text $0.75 in, audio $3.00 in / $12.00 out.
	gemini31FlashLivePreviewAudio = &adaptor.AudioPricingConfig{
		PromptRatio:     3.00 / 0.75,
		CompletionRatio: 12.00 / 3.00,
	}
	// gemini31FlashLiteAudio applies to both the preview snapshot and the GA tier: text $0.25
	// in, audio $0.50 in.
	gemini31FlashLiteAudio = &adaptor.AudioPricingConfig{
		PromptRatio:     0.50 / 0.25,
		CompletionRatio: 0.25 / 0.50,
	}
	// gemini25FlashNativeAudio covers all native-audio preview snapshots: text $0.50 in, audio
	// $3.00 in / $12.00 out.
	gemini25FlashNativeAudio = &adaptor.AudioPricingConfig{
		PromptRatio:     3.0 / 0.50,
		CompletionRatio: 12.0 / 3.0,
	}
	// geminiRoboticsER15Audio is documented as a Flash-tier billing surface in Google's pricing table.
	geminiRoboticsER15Audio = &adaptor.AudioPricingConfig{
		PromptRatio:     1.00 / 0.30,
		CompletionRatio: 0.30,
	}
	// geminiRoboticsER16Audio: $1.00 text in, $2.00 audio in, $5.00 out.
	geminiRoboticsER16Audio = &adaptor.AudioPricingConfig{
		PromptRatio:     2.00 / 1.00,
		CompletionRatio: 5.00 / 2.00,
	}
)

const (
	// geminiWebSearchUsdPerCall is the grounded web search price for Gemini 2.5 models: $35/1K queries.
	// Sources verified 2026-06-13:
	//   - https://ai.google.dev/gemini-api/docs/models
	//   - https://ai.google.dev/gemini-api/docs/pricing
	geminiWebSearchUsdPerCall = 35.0 / 1000.0
	// gemini3xWebSearchUsdPerCall is the grounded web search price for Gemini 3.x models: $14/1K queries.
	gemini3xWebSearchUsdPerCall = 14.0 / 1000.0
)

var (
	geminiToolingDefaults   = buildGeminiToolingDefaults(geminiWebSearchUsdPerCall, geminiMapsUsdPerCall)
	gemini3xToolingDefaults = buildGeminiToolingDefaults(gemini3xWebSearchUsdPerCall, gemini3xMapsUsdPerCall)
)

// buildGeminiToolingDefaults attaches channel-level grounding prices derived from Google
// documentation. Parameters: webSearchUsdPerCall and mapsUsdPerCall are the prices of one
// use. Returns: the tooling defaults.
func buildGeminiToolingDefaults(webSearchUsdPerCall, mapsUsdPerCall float64) adaptor.ChannelToolConfig {
	return adaptor.ChannelToolConfig{
		Pricing: map[string]adaptor.ToolPricingConfig{
			"web_search":            {UsdPerCall: webSearchUsdPerCall},
			"google_maps_grounding": {UsdPerCall: mapsUsdPerCall},
		},
	}
}

// GeminiToolingDefaults exposes the precomputed tooling defaults (Gemini 2.5 pricing) so callers
// can reuse them without rebuilding the configuration repeatedly.
func GeminiToolingDefaults() adaptor.ChannelToolConfig {
	return geminiToolingDefaults
}

// GeminiToolingDefaultsForModel returns the tooling defaults for the given model,
// selecting $14/1K queries for Gemini 3.x models and $35/1K queries for 2.5 and earlier.
func GeminiToolingDefaultsForModel(model string) adaptor.ChannelToolConfig {
	// The upstream offers search, but this gateway cannot send native search
	// tools for Nano Banana yet. Expose no pricing that could imply admission.
	if IsNativeNanoBananaModel(model) {
		return adaptor.ChannelToolConfig{}
	}
	if GeminiGroundsPerQuery(model) {
		return gemini3xToolingDefaults
	}
	return geminiToolingDefaults
}

const (
	// ModalityText is the text modality.
	ModalityText = "TEXT"
	// ModalityImage is the image modality.
	ModalityImage = "IMAGE"
)

var (
	geminiVersionPattern           = regexp.MustCompile(`^gemini-(\d+(?:\.\d+)?)(?:-|$)`)
	geminiResponseModalitiesCutoff = 2.5
)

// IsGeminiNanoBanana21Model matches this named upstream ID regardless of case.
// The same predicate is shared by native tool admission, image discovery, and
// Vertex global routing so a channel mapping cannot bypass model restrictions.
func IsGeminiNanoBanana21Model(model string) bool {
	return strings.EqualFold(model, GeminiNanoBanana21Model)
}

// IsNativeNanoBananaModel identifies the image models sharing the restricted
// native default-image wire contract (not OpenAI-compatible availability).
func IsNativeNanoBananaModel(model string) bool {
	return IsGeminiNanoBanana21Model(model) || IsGeminiNanoBanana3Model(model)
}

// IsGeminiNanoBanana3Model matches the native-only model ID.
func IsGeminiNanoBanana3Model(model string) bool {
	return strings.EqualFold(model, adaptor.GeminiNanoBanana3Model)
}

// GetModelModalities returns the modalities of the model.
func GetModelModalities(model string) []string {
	// The named Nano Banana model does not match the numeric Gemini version rule;
	// omitting IMAGE would turn image requests into text-only generation.
	if IsNativeNanoBananaModel(model) {
		return []string{ModalityText, ModalityImage}
	}
	normalized := strings.ToLower(model)
	if shouldOmitResponseModalities(normalized) {
		return nil
	}

	if IsGeminiImageGenerationModel(normalized) {
		return []string{ModalityText, ModalityImage}
	}

	return []string{ModalityText}
}

// IsGeminiImageGenerationModel checks both numeric Gemini image IDs and the
// named Nano Banana family. Parameters: model is the upstream ID. Returns: whether
// the model generates images and needs image-safe generation configuration.
func IsGeminiImageGenerationModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "-image") || IsNativeNanoBananaModel(model)
}

// shouldOmitResponseModalities reports whether the request should skip responseModalities.
func shouldOmitResponseModalities(model string) bool {
	if model == "aqa" || strings.HasPrefix(model, "gemma") || strings.HasPrefix(model, "text-embed") {
		return true
	}

	if GeminiVersionAtLeast(model, geminiResponseModalitiesCutoff) {
		return true
	}

	return false
}

// GeminiVersion returns the Gemini capability generation and whether it is known.
// Numbered IDs use their version prefix; verified named IDs can declare theirs explicitly.
func GeminiVersion(model string) (float64, bool) {
	if strings.EqualFold(model, GeminiHeliumModel) {
		return 4, true
	}
	if model == "" {
		return 0, false
	}

	matches := geminiVersionPattern.FindStringSubmatch(strings.ToLower(model))
	if len(matches) != 2 {
		return 0, false
	}

	version, err := strconv.ParseFloat(matches[1], 64)
	if err != nil {
		return 0, false
	}

	return version, true
}

// GeminiVersionAtLeast reports whether the Gemini model name encodes a version greater than or equal to minVersion.
func GeminiVersionAtLeast(model string, minVersion float64) bool {
	version, ok := GeminiVersion(model)
	if !ok {
		return false
	}
	return version >= minVersion
}
