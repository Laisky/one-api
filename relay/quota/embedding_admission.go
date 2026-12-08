package quota

import (
	"math"

	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// Per-item admission token allowances for non-text embedding inputs. The
// gateway never downloads or decodes media at admission, so each item reserves
// the largest per-item cost a supported provider publishes (researched
// 2026-11-24); settlement then charges the provider's receipt.
const (
	// EmbeddingImageTokenAllowance covers Cohere embed-v4 (pixels/784*4 with a
	// 2,458,624 px cap: <= 12,544, AWS Bedrock embed-v4 docs), jina-clip-v2
	// (4,000 per 512x512 tile: 16,000 at 720x720), jina-embeddings-v4 (~7,680),
	// Doubao vision (min(px/784, 1,312)), Voyage multimodal (<= 2 MP / 560 px
	// = 3,572), Alibaba tongyi-embedding-vision (<= 1,026) and Gemini (258).
	EmbeddingImageTokenAllowance = 16384
	// EmbeddingVideoTokenAllowance covers Doubao vision's default per-video
	// ceiling (10K-80K tokens), Voyage (<= 32,000 per input), Gemini (<= 8,192
	// per input) and jina-embeddings-v5-omni (32 frames, ~6,272).
	EmbeddingVideoTokenAllowance = 81920
	// EmbeddingAudioTokenAllowance covers Gemini (25 tokens/s, <= 8,192 per
	// input) and jina-embeddings-v5-omni (750 tokens per 30 s, 32,768 context).
	EmbeddingAudioTokenAllowance = 32768
	// EmbeddingDocumentTokenAllowance covers Gemini PDFs (<= 6 pages x 258 plus
	// OCR text, <= 8,192 per input) and Jina PDFs (image tokens in 32,768 context).
	EmbeddingDocumentTokenAllowance = 32768
	// MaxEmbeddingMediaItems bounds the non-text items admitted per request;
	// no supported provider accepts more than a few thousand inputs.
	MaxEmbeddingMediaItems = 4096
)

// Per-item unit allowances, used only when a block prices a modality per unit
// (embedding receipts that report unit counts instead of tokens).
const (
	// embeddingImageUnitAllowance: one image is one billed image.
	embeddingImageUnitAllowance = 1
	// embeddingAudioSecondAllowance covers Gemini's 180 s per-input audio cap with margin.
	embeddingAudioSecondAllowance = 600
	// embeddingVideoFrameAllowance covers Doubao's 640-frame sampling cap (Gemini: <= 32/120 frames).
	embeddingVideoFrameAllowance = 640
	// embeddingDocumentPageAllowance covers Gemini's 6-page PDF cap with margin.
	embeddingDocumentPageAllowance = 100
)

// maxEmbeddingTokenAllowance is the largest per-item token allowance; an
// unclassified item reserves it at the highest modality price.
const maxEmbeddingTokenAllowance = EmbeddingVideoTokenAllowance

// EmbeddingAdmissionUsage builds the admission usage of an embedding request:
// textTokens counted text tokens plus a bounded allowance per non-text item.
// Known items are attributed to their modality bucket; unclassified items stay
// unattributed, so the shared rule prices them at the highest modality price.
// Parameters: textTokens is the counted text, media the non-text items (nil
// allowed). It returns a text-only usage when media is empty, identical to the
// historical admission usage.
func EmbeddingAdmissionUsage(textTokens int, media *relaymodel.EmbeddingMediaItems) *relaymodel.Usage {
	textTokens = max(textTokens, 0)
	if media.Empty() {
		return &relaymodel.Usage{PromptTokens: textTokens, TotalTokens: textTokens}
	}
	items := *media
	details := &relaymodel.UsagePromptTokensDetails{
		TextTokens:     textTokens,
		ImageTokens:    max(items.Images, 0) * EmbeddingImageTokenAllowance,
		AudioTokens:    max(items.Audios, 0) * EmbeddingAudioTokenAllowance,
		VideoTokens:    max(items.Videos, 0) * EmbeddingVideoTokenAllowance,
		DocumentTokens: max(items.Documents, 0) * EmbeddingDocumentTokenAllowance,
	}
	prompt := textTokens + details.ImageTokens + details.AudioTokens + details.VideoTokens +
		details.DocumentTokens + max(items.Unknown, 0)*maxEmbeddingTokenAllowance
	return &relaymodel.Usage{PromptTokens: prompt, TotalTokens: prompt, PromptTokensDetails: details, EmbeddingMedia: &items}
}

// EstimateEmbeddingAdmission returns the reservation for an embedding request.
// input.Usage is the admission usage (EmbeddingAdmissionUsage or a measured
// provider count); bufferTokens is the configured pre-consumed buffer. The hold
// is the settlement rule's price of that usage, plus a top-up wherever the
// block prices a modality per unit above its token allowance, plus the buffer
// at the highest applicable modality ratio. A request without non-text items
// reserves exactly the historical Compute price plus the buffer at the plain
// model ratio. It returns the quota to reserve.
func EstimateEmbeddingAdmission(input ComputeInput, bufferTokens int64) int64 {
	result := Compute(input)
	if input.Usage == nil || input.Usage.EmbeddingMedia.Empty() {
		return result.TotalQuota + int64(float64(bufferTokens)*input.ModelRatio*input.GroupRatio)
	}
	media := input.Usage.EmbeddingMedia
	var block *adaptor.EmbeddingPricingConfig
	if cfg, ok := pricing.ResolveModelConfigRatioOnly(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime); ok &&
		cfg.Embedding != nil && cfg.Embedding.HasData() {
		block = cfg.Embedding
	}
	ratios := ResolveEmbeddingTokenRatios(block, result.UsedModelRatio)
	bufferRatio := max(input.ModelRatio, ratios.Highest(media.Modalities()))
	buffer := int64(float64(bufferTokens) * bufferRatio * input.GroupRatio)
	return saturatingAdd(saturatingAdd(result.TotalQuota, embeddingUnitTopUp(input.Usage.PromptTokensDetails, media, block, ratios, input.GroupRatio)), buffer)
}

// embeddingUnitTopUp returns the extra quota needed where block prices a
// modality per unit above what its admission tokens already reserve: a
// receipt may report unit counts instead of tokens, and settlement then
// charges the unit price. Provider-measured items are settled from their
// measured tokens, so they need no top-up. Parameters: details holds the admission tokens per
// modality, media the item counts, block the embedding block (nil allowed),
// ratios its resolved token ratios and groupRatio the group multiplier.
// It returns the rounded-up top-up, or 0 when no unit price applies.
func embeddingUnitTopUp(details *relaymodel.UsagePromptTokensDetails, media *relaymodel.EmbeddingMediaItems,
	block *adaptor.EmbeddingPricingConfig, ratios EmbeddingTokenRatios, groupRatio float64) int64 {
	if block == nil || media.Empty() || media.Measured {
		return 0
	}
	if details == nil {
		details = &relaymodel.UsagePromptTokensDetails{}
	}
	usdPerQuota := billingratio.QuotaPerUsd * groupRatio
	topUp := 0.0
	add := func(items int, unitsPerItem float64, usdPerUnit float64, tokens int, ratio float64) {
		if items <= 0 || usdPerUnit <= 0 {
			return
		}
		unitQuota := float64(items) * unitsPerItem * usdPerUnit * usdPerQuota
		topUp += max(unitQuota-float64(max(tokens, 0))*ratio*groupRatio, 0)
	}
	add(media.Images, embeddingImageUnitAllowance, block.UsdPerImage, details.ImageTokens, ratios.Image)
	add(media.Audios, embeddingAudioSecondAllowance, block.UsdPerAudioSecond, details.AudioTokens, ratios.Audio)
	add(media.Videos, embeddingVideoFrameAllowance, block.UsdPerVideoFrame, details.VideoTokens, ratios.Video)
	add(media.Documents, embeddingDocumentPageAllowance, block.UsdPerDocumentPage, details.DocumentTokens, ratios.Document)
	// An unclassified item may be billed per unit of any modality.
	unknownUnitUsd := max(embeddingImageUnitAllowance*block.UsdPerImage, embeddingAudioSecondAllowance*block.UsdPerAudioSecond,
		embeddingVideoFrameAllowance*block.UsdPerVideoFrame, embeddingDocumentPageAllowance*block.UsdPerDocumentPage)
	add(media.Unknown, 1, unknownUnitUsd, 0, 0)
	if topUp <= 0 || math.IsNaN(topUp) {
		return 0
	}
	if topUp >= math.MaxInt64/2 {
		return math.MaxInt64 / 2
	}
	return int64(math.Ceil(topUp))
}

// saturatingAdd adds two nonnegative quota amounts. Parameters: a and b are
// the amounts. It returns a+b, clamped to math.MaxInt64 instead of wrapping.
func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}
