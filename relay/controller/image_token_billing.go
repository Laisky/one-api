package controller

import (
	"math"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// gptImageTokenBucketPricing stores USD per 1M token prices for GPT Image
// models; the table lives in relay/pricing so the models display quotes the
// same bucket prices settlement charges.
type gptImageTokenBucketPricing = pricing.GPTImageTokenBucketPricing

// computeGptImageTokenQuota calculates quota for GPT image family models using five billing buckets:
// input text, cached input text, input image, cached input image, and output image tokens.
// Prices are expressed in USD per 1M tokens and multiplied by the groupRatio (quota multiplier) before returning quota units.
func computeGptImageTokenQuota(modelName string, usage *relaymodel.Usage, groupRatio float64) float64 {
	if usage == nil {
		return 0
	}
	prices, ok := pricing.GPTImageTokenBucketPrices(modelName)
	if !ok {
		return 0
	}
	if usesStrictGPTImageTokenBilling(modelName) {
		return computeStrictGPTImageTokenQuote(usage, prices, groupRatio).quota
	}

	var textIn, imageIn, cachedIn int
	if usage.PromptTokensDetails != nil {
		textIn = usage.PromptTokensDetails.TextTokens
		imageIn = usage.PromptTokensDetails.ImageTokens
		cachedIn = usage.PromptTokensDetails.CachedTokens
	}
	if textIn < 0 {
		textIn = 0
	}
	if imageIn < 0 {
		imageIn = 0
	}
	if cachedIn < 0 {
		cachedIn = 0
	}
	totalIn := textIn + imageIn
	if cachedIn > totalIn {
		cachedIn = totalIn
	}
	cachedText := 0
	cachedImage := 0
	if cachedIn > 0 && totalIn > 0 {
		cachedText = min(max(int(math.Round(float64(cachedIn)*(float64(textIn)/float64(totalIn)))), 0), cachedIn)
		cachedImage = cachedIn - cachedText
	}
	normalText := max(textIn-cachedText, 0)
	normalImage := max(imageIn-cachedImage, 0)
	outTokens := max(usage.CompletionTokens, 0)

	quota := 0.0
	quota += float64(normalText) * prices.InputTextUSD * billingratio.MilliTokensUsd
	quota += float64(cachedText) * prices.CachedInputTextUSD * billingratio.MilliTokensUsd
	quota += float64(normalImage) * prices.InputImageUSD * billingratio.MilliTokensUsd
	quota += float64(cachedImage) * prices.CachedInputImageUSD * billingratio.MilliTokensUsd
	quota += float64(outTokens) * prices.OutputImageUSD * billingratio.MilliTokensUsd

	if groupRatio > 0 {
		quota *= groupRatio
	}
	return quota
}

// strictGPTImageCatalogQuote prices a strict GPT Image receipt at the model's
// published bucket prices. Parameters: modelName selects the bucket table,
// usage is the provider receipt, and groupRatio scales quota. Returns: the
// strict quote, or a zero quote for unknown models or missing usage.
func strictGPTImageCatalogQuote(modelName string, usage *relaymodel.Usage, groupRatio float64) strictGPTImageQuote {
	prices, ok := pricing.GPTImageTokenBucketPrices(modelName)
	if !ok || usage == nil {
		return strictGPTImageQuote{}
	}
	return computeStrictGPTImageTokenQuote(usage, prices, groupRatio)
}

// computeImageUsageQuota routes to the correct usage-based cost function per model.
// Returns 0 when usage is missing or the model has no token pricing rule.
func computeImageUsageQuota(modelName string, usage *relaymodel.Usage, groupRatio float64) float64 {
	if usage == nil {
		return 0
	}
	// Basic reliability check: some providers may omit usage entirely
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && (usage.PromptTokensDetails == nil) {
		return 0
	}
	// The bucket table is the allowlist; keep dispatch in sync with every priced
	// alias and snapshot without maintaining a second model-name list.
	return computeGptImageTokenQuota(modelName, usage, groupRatio)
}

// imageQuotaSummary tracks the breakdown of image billing across fixed per-image components and token-based usage.
type imageQuotaSummary struct {
	BaseQuota       int64
	TokenQuota      int64
	TokenQuotaFloat float64
	TotalQuota      int64
	// EstimateReason is non-empty when TotalQuota is not an exact provider
	// price: a strict GPT Image upper bound or its configured fallback.
	EstimateReason string
}

// errImageQuotaOutOfRange reports an image charge that int64 quota cannot
// represent, so it can only be refused, never reserved or charged.
var errImageQuotaOutOfRange = errors.New("image charge exceeds the supported quota range; request fewer images")

// calculateImageBaseQuota derives the quota of count images at one per-image
// price. A positive imagePriceUsd is a USD render price scaled by the size or
// quality tier and the group ratio; otherwise the model ratio, already scaled
// by the group ratio, is charged per image. The per-image quota is rounded up
// once and multiplied by count with overflow checking, because count can be a
// client-controlled n that an unchecked product would wrap to a small, zero,
// or negative hold. Parameters: imagePriceUsd is the per-image USD price,
// ratio the group-scaled model ratio, imageCostRatio the tier multiplier,
// groupRatio the group multiplier, and count the billed image count.
// Returns: the quota (zero for a free or non-positive charge, or no images),
// or errImageQuotaOutOfRange when the per-image quota is not finite or the
// product does not fit in int64.
func calculateImageBaseQuota(imagePriceUsd, ratio, imageCostRatio, groupRatio float64, count int) (int64, error) {
	if count <= 0 {
		return 0, nil
	}
	perImageQuota := 0.0
	switch {
	case imagePriceUsd > 0:
		perImageQuota = math.Ceil(imagePriceUsd * billingratio.QuotaPerUsd * imageCostRatio * groupRatio)
	case ratio > 0:
		perImageQuota = math.Ceil(ratio * imageCostRatio)
	}
	return checkedImageQuotaProduct(perImageQuota, count)
}

// checkedImageQuotaProduct multiplies a rounded per-image quota by an image
// count without wrapping. Parameters: perImageQuota is the per-image quota,
// already rounded up, and count the image count. Returns: the product, zero
// when either factor is not positive, or errImageQuotaOutOfRange when
// perImageQuota is NaN or infinite or the product exceeds math.MaxInt64.
func checkedImageQuotaProduct(perImageQuota float64, count int) (int64, error) {
	if math.IsNaN(perImageQuota) || math.IsInf(perImageQuota, 0) {
		return 0, errors.WithStack(errImageQuotaOutOfRange)
	}
	if perImageQuota <= 0 || count <= 0 {
		return 0, nil
	}
	// float64(math.MaxInt64) rounds up to 2^63, the first value int64 cannot hold.
	if perImageQuota >= float64(math.MaxInt64) || int64(perImageQuota) > math.MaxInt64/int64(count) {
		return 0, errors.WithStack(errImageQuotaOutOfRange)
	}
	return int64(perImageQuota) * int64(count), nil
}

// finalizeImageQuota merges token usage data with the reserved base quota to produce the final billed amount.
// GPT Image 2.5/2.6 replace their reserve; older models retain additive render billing.
// Parameters: baseQuota is reserved quota, perImageBilling selects the legacy path,
// imageModel/actualModel identify pricing, usage contains provider counts, and groupRatio
// scales prices; configs optionally provides request-start channel pricing. Returns: the final charge and its token/reservation breakdown.
func finalizeImageQuota(baseQuota int64, perImageBilling bool, imageModel string, actualModel string, usage *relaymodel.Usage, groupRatio float64, configs ...adaptor.ModelConfig) imageQuotaSummary {
	summary := imageQuotaSummary{
		BaseQuota:  baseQuota,
		TotalQuota: baseQuota,
	}
	strict := usesStrictGPTImageTokenBilling(imageModel)
	// A trusted zero group multiplier makes all usage dimensions free.
	if groupRatio == 0 {
		return summary
	}
	if usage == nil {
		if strict {
			summary.EstimateReason = strictImageConfiguredFallbackReason
		}
		return summary
	}

	var tokenQuotaFloat float64
	upperBound := false
	switch {
	case strict && len(configs) > 0:
		quote := computeStrictGPTImageConfiguredQuote(usage, configs[0], groupRatio)
		tokenQuotaFloat, upperBound = quote.quota, quote.upperBound
	case strict:
		quote := strictGPTImageCatalogQuote(imageModel, usage, groupRatio)
		tokenQuotaFloat, upperBound = quote.quota, quote.upperBound
	default:
		tokenQuotaFloat = computeImageUsageQuota(imageModel, usage, groupRatio)
	}
	if tokenQuotaFloat < 0 {
		tokenQuotaFloat = 0
	}
	tokenQuota := int64(math.Ceil(tokenQuotaFloat))
	if tokenQuota < 0 {
		tokenQuota = 0
	}
	summary.TokenQuotaFloat = tokenQuotaFloat
	summary.TokenQuota = tokenQuota

	streamIncomplete := usage.BillingEstimateReason == imageStreamReceiptIncompleteReason
	if strict {
		// A complete receipt (input and output counted, buckets consistent)
		// settles its bucket price, flagged when the modality/cache split was
		// only bounded or several streamed receipts were summed. Anything less,
		// including an interrupted stream whose receipts may omit paid work,
		// settles the larger of the operator fallback and the receipt's own
		// ceiling, so it never charges less than the tokens it reports.
		if !streamIncomplete && usage.CompletionTokens > 0 && tokenQuota > 0 && strictGPTImageInputTokens(usage) > 0 {
			summary.TotalQuota = tokenQuota
			switch {
			case upperBound:
				summary.EstimateReason = strictImageModalityUpperBoundReason
			case usage.BillingEstimateReason == imageStreamReceiptsSummedReason:
				summary.EstimateReason = imageStreamReceiptsSummedReason
			}
			return summary
		}
		summary.TokenQuota, summary.TokenQuotaFloat = 0, 0
		summary.EstimateReason = strictImageConfiguredFallbackReason
		if prices, ok := strictGPTImagePrices(imageModel, usage, configs); ok {
			ceiling := strictGPTImageReceiptCeiling(usage, prices, groupRatio)
			if ceilingQuota := int64(math.Ceil(ceiling)); ceilingQuota > baseQuota {
				summary.TokenQuota, summary.TokenQuotaFloat, summary.TotalQuota = ceilingQuota, ceiling, ceilingQuota
				summary.EstimateReason = strictImageIncompleteReceiptReason
			}
		}
		return summary
	}

	if streamIncomplete {
		// The receipts of an interrupted stream may omit paid work: the charge
		// is flagged as an estimate and never settles below the hold.
		summary.EstimateReason = imageStreamReceiptIncompleteReason
	}

	if perImageBilling {
		if tokenQuota > 0 {
			summary.TotalQuota += tokenQuota
		}
		return summary
	}

	if tokenQuota > 0 {
		summary.TotalQuota = tokenQuota
		if streamIncomplete {
			summary.TotalQuota = max(tokenQuota, baseQuota)
		}
		return summary
	}

	fallbackFloat := computeLegacyImageTokenQuota(actualModel, usage, groupRatio)
	if fallbackFloat > 0 {
		fallbackQuota := int64(math.Ceil(fallbackFloat))
		if fallbackQuota < 0 {
			fallbackQuota = 0
		}
		summary.TokenQuotaFloat = fallbackFloat
		summary.TokenQuota = fallbackQuota
		summary.TotalQuota = baseQuota + fallbackQuota
	}

	return summary
}

// computeLegacyImageTokenQuota handles legacy token billing paths for image models lacking detailed bucket pricing.
func computeLegacyImageTokenQuota(modelName string, usage *relaymodel.Usage, groupRatio float64) float64 {
	if usage == nil || usage.PromptTokensDetails == nil {
		return 0
	}
	switch modelName {
	case "gpt-image-1", "gpt-image-1-mini":
		textTokens := usage.PromptTokensDetails.TextTokens
		if textTokens < 0 {
			textTokens = 0
		}
		imageTokens := usage.PromptTokensDetails.ImageTokens
		if imageTokens < 0 {
			imageTokens = 0
		}
		quota := float64(textTokens)*5*billingratio.MilliTokensUsd + float64(imageTokens)*10*billingratio.MilliTokensUsd
		if groupRatio > 0 {
			quota *= groupRatio
		}
		return quota
	case "chatgpt-image-latest", "gpt-image-1.5", "gpt-image-1.5-2025-12-16", "gpt-image-2", "gpt-image-2-2026-04-21":
		textTokens := usage.PromptTokensDetails.TextTokens
		if textTokens < 0 {
			textTokens = 0
		}
		imageTokens := usage.PromptTokensDetails.ImageTokens
		if imageTokens < 0 {
			imageTokens = 0
		}
		quota := float64(textTokens)*5*billingratio.MilliTokensUsd + float64(imageTokens)*8*billingratio.MilliTokensUsd
		if groupRatio > 0 {
			quota *= groupRatio
		}
		return quota
	default:
		return 0
	}
}
