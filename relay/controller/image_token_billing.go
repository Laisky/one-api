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

// computeImageUsageQuota prices a GPT Image receipt by its five token buckets: text input,
// image input, their cached parts and image output. Cache reads are split over text and
// image in proportion to their tokens. Parameters: modelName is the priced model, usage the
// receipt and groupRatio the price factor. Returns: quota units, zero for a model without
// bucket prices.
func computeImageUsageQuota(modelName string, usage *relaymodel.Usage, groupRatio float64) float64 {
	prices, known := pricing.GPTImageTokenBucketPrices(modelName)
	if !known || usage == nil {
		return 0
	}
	var textIn, imageIn, cached int
	if details := usage.PromptTokensDetails; details != nil {
		textIn, imageIn = max(details.TextTokens, 0), max(details.ImageTokens, 0)
		cached = max(min(details.CachedTokens, textIn+imageIn), 0)
	}
	cachedText := 0
	if cached > 0 {
		cachedText = min(int(math.Round(float64(cached)*(float64(textIn)/float64(textIn+imageIn)))), cached)
	}
	cachedImage := cached - cachedText

	quota := 0.0
	quota += float64(textIn-cachedText) * prices.InputTextUSD * billingratio.MilliTokensUsd
	quota += float64(cachedText) * prices.CachedInputTextUSD * billingratio.MilliTokensUsd
	quota += float64(imageIn-cachedImage) * prices.InputImageUSD * billingratio.MilliTokensUsd
	quota += float64(cachedImage) * prices.CachedInputImageUSD * billingratio.MilliTokensUsd
	quota += float64(max(usage.CompletionTokens, 0)) * prices.OutputImageUSD * billingratio.MilliTokensUsd
	if groupRatio > 0 {
		quota *= groupRatio
	}
	return quota
}

// imageQuotaSummary is the charge of an image request: the price of its images, which is
// also the reservation, the price of the receipt's tokens, and what both make together.
type imageQuotaSummary struct {
	BaseQuota  int64
	TokenQuota int64
	TotalQuota int64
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

// finalizeImageQuota derives the charge from the provider's receipt. GPT Image 2.5/2.6
// tokens replace the reservation (settleStrictImageReceipt); tokens of other models are
// added to a price per image, or replace a price that comes from the model ratio.
// Parameters: baseQuota is the reservation, perImageBilling reports a price per image,
// imageModel is the priced model, usage the receipt or nil, groupRatio the price factor and
// tariff the token prices of a strict model at request start. Returns: the charge.
func finalizeImageQuota(baseQuota int64, perImageBilling bool, imageModel string, usage *relaymodel.Usage, groupRatio float64, tariff adaptor.ModelConfig) imageQuotaSummary {
	summary := imageQuotaSummary{BaseQuota: baseQuota, TotalQuota: baseQuota}
	strict := usesStrictGPTImageTokenBilling(imageModel)
	if usage == nil {
		if strict {
			summary.EstimateReason = strictImageConfiguredFallbackReason
		}
		return summary
	}
	if groupRatio == 0 {
		return summary // a free group pays for no usage dimension
	}
	if strict {
		summary.settleStrictReceipt(usage, groupRatio, tariff)
		return summary
	}

	// A conversion that overflows is negative and charges no tokens.
	summary.TokenQuota = max(int64(math.Ceil(computeImageUsageQuota(imageModel, usage, groupRatio))), 0)
	incomplete := usage.BillingEstimateReason == imageStreamReceiptIncompleteReason
	switch {
	case perImageBilling:
		summary.TotalQuota += summary.TokenQuota
	case incomplete:
		summary.TotalQuota = max(summary.TokenQuota, baseQuota)
	case summary.TokenQuota > 0:
		summary.TotalQuota = summary.TokenQuota
	}
	if incomplete {
		// The receipts of an interrupted stream may omit paid work: the charge
		// is flagged as an estimate and never settles below the hold.
		summary.EstimateReason = imageStreamReceiptIncompleteReason
	}
	return summary
}

// settleStrictReceipt sets the charge of a GPT Image 2.5/2.6 receipt. A complete receipt
// (input and output counted, buckets consistent) settles its bucket price, flagged when the
// modality or cache split was only bounded or several streamed receipts were summed.
// Anything less, including an interrupted stream whose receipts may omit paid work, settles
// the larger of the reservation and the receipt's own ceiling, so it never charges less than
// the tokens it reports. Parameters: usage is the receipt, group the price factor and
// tariff the token prices at request start. It returns nothing.
func (s *imageQuotaSummary) settleStrictReceipt(usage *relaymodel.Usage, group float64, tariff adaptor.ModelConfig) {
	prices := strictGPTImageConfiguredPrices(usage, tariff)
	quote := computeStrictGPTImageTokenQuote(usage, prices, group)
	complete := usage.BillingEstimateReason != imageStreamReceiptIncompleteReason && usage.CompletionTokens > 0 && strictGPTImageInputTokens(usage) > 0
	if complete && quote.quota > 0 {
		s.TokenQuota = int64(math.Ceil(quote.quota))
		s.TotalQuota = s.TokenQuota
		switch {
		case quote.upperBound:
			s.EstimateReason = strictImageModalityUpperBoundReason
		case usage.BillingEstimateReason == imageStreamReceiptsSummedReason:
			s.EstimateReason = imageStreamReceiptsSummedReason
		}
		return
	}
	s.EstimateReason = strictImageConfiguredFallbackReason
	if ceiling := int64(math.Ceil(strictGPTImageReceiptCeiling(usage, prices, group))); ceiling > s.BaseQuota {
		s.TokenQuota, s.TotalQuota, s.EstimateReason = ceiling, ceiling, strictImageIncompleteReceiptReason
	}
}
