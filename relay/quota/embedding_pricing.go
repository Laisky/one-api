package quota

import (
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// EmbeddingUpperBoundReason labels an embedding charge whose receipt could not
// attribute some prompt tokens to a modality, so they were priced at the highest
// modality price the request could have incurred.
const EmbeddingUpperBoundReason = "embedding_unattributed_tokens_at_highest_modality_price"

// Embedding prompt plan line indexes. Line order is fixed and matches the
// historical settlement expression, so float evaluation stays bit-identical.
const (
	embeddingLineText = iota
	embeddingLineImage
	embeddingLineAudio
	embeddingLineVideo
	embeddingLineDocument
	// embeddingLineUnattributed holds prompt tokens no modality bucket claims.
	embeddingLineUnattributed
	embeddingLineCount
)

// EmbeddingTokenRatios holds the per-token input ratios an embedding block
// resolves to, before the group ratio is applied.
type EmbeddingTokenRatios struct {
	Text, Image, Audio, Video, Document float64
}

// ResolveEmbeddingTokenRatios resolves cfg to per-modality token ratios. The
// text ratio falls back to textFallback (the plain input ratio) when unset, and
// every other modality falls back to the text ratio. A nil cfg prices every
// modality at textFallback. It returns the resolved ratios.
func ResolveEmbeddingTokenRatios(cfg *adaptor.EmbeddingPricingConfig, textFallback float64) EmbeddingTokenRatios {
	text := textFallback
	if cfg != nil && cfg.TextTokenRatio != 0 {
		text = cfg.TextTokenRatio
	}
	ratios := EmbeddingTokenRatios{Text: text, Image: text, Audio: text, Video: text, Document: text}
	if cfg == nil {
		return ratios
	}
	ratios.Image = resolveEmbeddingTokenRatio(cfg.ImageTokenRatio, text)
	ratios.Audio = resolveEmbeddingTokenRatio(cfg.AudioTokenRatio, text)
	ratios.Video = resolveEmbeddingTokenRatio(cfg.VideoTokenRatio, text)
	ratios.Document = resolveEmbeddingTokenRatio(cfg.DocumentTokenRatio, text)
	return ratios
}

// Highest returns the largest token ratio among text and the modalities in
// present. Text always applies because every embedding request may carry it.
func (r EmbeddingTokenRatios) Highest(present relaymodel.EmbeddingInputModalities) float64 {
	_, highest := r.applicableRange(present)
	return highest
}

// applicableRange returns the lowest and highest possible token rates for the
// given non-text modalities and text, which every embedding request may carry.
func (r EmbeddingTokenRatios) applicableRange(present relaymodel.EmbeddingInputModalities) (lowest, highest float64) {
	lowest, highest = r.Text, r.Text
	for _, candidate := range [...]struct {
		modality relaymodel.EmbeddingInputModalities
		ratio    float64
	}{
		{relaymodel.EmbeddingInputImage, r.Image},
		{relaymodel.EmbeddingInputAudio, r.Audio},
		{relaymodel.EmbeddingInputVideo, r.Video},
		{relaymodel.EmbeddingInputDocument, r.Document},
	} {
		if present.Has(candidate.modality) {
			lowest = min(lowest, candidate.ratio)
			highest = max(highest, candidate.ratio)
		}
	}
	return lowest, highest
}

// EmbeddingPromptLine prices Tokens prompt tokens at Ratio (before the group ratio).
type EmbeddingPromptLine struct {
	Tokens int
	Ratio  float64
}

// EmbeddingUnitLine prices Units provider units (images, audio seconds, video
// frames or document pages) at UsdPerUnit (before the group ratio).
type EmbeddingUnitLine struct {
	Units      float64
	UsdPerUnit float64
}

// EmbeddingPromptPlan is the modality breakdown of one embedding prompt charge.
// Tokens lines are text, image, audio, video, document and unattributed, in
// that order; Units lines are image, audio, video and document unit fees.
// UpperBound reports that unattributed tokens were priced at the highest
// applicable modality price because the receipt could not attribute them.
type EmbeddingPromptPlan struct {
	Tokens     [embeddingLineCount]EmbeddingPromptLine
	Units      [4]EmbeddingUnitLine
	UpperBound bool
}

// PlanEmbeddingPrompt applies the single embedding modality pricing rule that
// admission and settlement share. Parameters: promptTokens is the non-cached
// prompt token count, details the receipt's modality breakdown (nil allowed),
// cfg the resolved embedding block, textFallback the plain input ratio used
// when the block sets no text price, and present the non-text modalities the
// request carried. Modality tokens are priced at their modality ratio, unit
// counts at their USD price when no token count of that modality exists, and
// prompt tokens no bucket claims at the document ratio, or at the highest
// applicable modality ratio when the request carried non-text inputs. A
// request with non-text inputs whose receipt has no breakdown prices every
// prompt token at the highest applicable ratio when that exceeds textFallback.
// It returns the plan and false when the plain flat input price applies instead.
func PlanEmbeddingPrompt(promptTokens int, details *relaymodel.UsagePromptTokensDetails, cfg *adaptor.EmbeddingPricingConfig, textFallback float64, present relaymodel.EmbeddingInputModalities) (EmbeddingPromptPlan, bool) {
	var plan EmbeddingPromptPlan
	if cfg == nil || !cfg.HasData() {
		return plan, false
	}
	ratios := ResolveEmbeddingTokenRatios(cfg, textFallback)
	if !hasEmbeddingModalityDetails(details) {
		if present == 0 || promptTokens <= 0 {
			return plan, false
		}
		highest := ratios.Highest(present)
		if highest <= textFallback {
			return plan, false
		}
		plan.Tokens[embeddingLineUnattributed] = EmbeddingPromptLine{Tokens: promptTokens, Ratio: highest}
		plan.UpperBound = true
		return plan, true
	}

	counted := max(details.TextTokens, 0) + max(details.ImageTokens, 0) +
		max(details.AudioTokens, 0) + max(details.VideoTokens, 0) + max(details.DocumentTokens, 0)
	remaining := max(promptTokens-counted, 0)
	remainingRatio := ratios.Document
	if present != 0 && remaining > 0 {
		lowest, highest := ratios.applicableRange(present)
		remainingRatio = highest
		plan.UpperBound = lowest != highest
	}
	plan.Tokens = [embeddingLineCount]EmbeddingPromptLine{
		{Tokens: max(details.TextTokens, 0), Ratio: ratios.Text},
		{Tokens: max(details.ImageTokens, 0), Ratio: ratios.Image},
		{Tokens: max(details.AudioTokens, 0), Ratio: ratios.Audio},
		{Tokens: max(details.VideoTokens, 0), Ratio: ratios.Video},
		{Tokens: max(details.DocumentTokens, 0), Ratio: ratios.Document},
		{Tokens: remaining, Ratio: remainingRatio},
	}
	if details.ImageTokens == 0 && details.ImageCount > 0 && cfg.UsdPerImage > 0 {
		plan.Units[0] = EmbeddingUnitLine{Units: float64(details.ImageCount), UsdPerUnit: cfg.UsdPerImage}
	}
	if details.AudioTokens == 0 && details.AudioSeconds > 0 && cfg.UsdPerAudioSecond > 0 {
		plan.Units[1] = EmbeddingUnitLine{Units: details.AudioSeconds, UsdPerUnit: cfg.UsdPerAudioSecond}
	}
	if details.VideoTokens == 0 && details.VideoFrames > 0 && cfg.UsdPerVideoFrame > 0 {
		plan.Units[2] = EmbeddingUnitLine{Units: float64(details.VideoFrames), UsdPerUnit: cfg.UsdPerVideoFrame}
	}
	if details.DocumentPages > 0 && cfg.UsdPerDocumentPage > 0 {
		plan.Units[3] = EmbeddingUnitLine{Units: float64(details.DocumentPages), UsdPerUnit: cfg.UsdPerDocumentPage}
	}
	return plan, true
}

// hasEmbeddingModalityDetails reports whether details carries any modality
// token or unit count; cache-only details are not a modality breakdown.
// Parameters: details may be nil. It returns true for a modality breakdown.
func hasEmbeddingModalityDetails(details *relaymodel.UsagePromptTokensDetails) bool {
	return details != nil && (details.TextTokens > 0 || details.ImageTokens > 0 || details.AudioTokens > 0 ||
		details.VideoTokens > 0 || details.DocumentTokens > 0 || details.ImageCount > 0 || details.AudioSeconds > 0 ||
		details.VideoFrames > 0 || details.DocumentPages > 0)
}

// computeEmbeddingPromptCost calculates modality-aware prompt billing for
// embedding models by evaluating PlanEmbeddingPrompt in quota units.
// Parameters: promptTokens is the non-cached prompt count, details the receipt
// breakdown, cfg the embedding block, groupRatio the group multiplier,
// fallbackTokenPrice the plain input price including the group ratio, and
// present the request's non-text modalities. It returns the cost, whether the
// cost is an upper bound for unattributed tokens, and false when the plain
// flat price applies.
func computeEmbeddingPromptCost(promptTokens int, details *relaymodel.UsagePromptTokensDetails, cfg *adaptor.EmbeddingPricingConfig, groupRatio float64, fallbackTokenPrice float64, present relaymodel.EmbeddingInputModalities) (float64, bool, bool) {
	textFallback := 0.0
	if groupRatio != 0 {
		textFallback = fallbackTokenPrice / groupRatio
	}
	plan, ok := PlanEmbeddingPrompt(promptTokens, details, cfg, textFallback, present)
	if !ok {
		return 0, false, false
	}
	// Keep the historical single-expression order so receipts that were already
	// priced by modality settle to the identical float result.
	t := plan.Tokens
	cost := float64(t[0].Tokens)*t[0].Ratio*groupRatio +
		float64(t[1].Tokens)*t[1].Ratio*groupRatio +
		float64(t[2].Tokens)*t[2].Ratio*groupRatio +
		float64(t[3].Tokens)*t[3].Ratio*groupRatio +
		float64(t[4].Tokens)*t[4].Ratio*groupRatio +
		float64(t[5].Tokens)*t[5].Ratio*groupRatio
	for _, unit := range plan.Units {
		if unit.Units > 0 {
			cost += unit.Units * unit.UsdPerUnit * billingratio.QuotaPerUsd * groupRatio
		}
	}
	return cost, plan.UpperBound && groupRatio != 0, true
}

// resolveEmbeddingTokenRatio returns fallback when the modality-specific embedding token ratio is unset.
// Parameters: value is the configured modality ratio and fallback the text ratio. It returns the ratio to use.
func resolveEmbeddingTokenRatio(value float64, fallback float64) float64 {
	if value != 0 {
		return value
	}
	return fallback
}
