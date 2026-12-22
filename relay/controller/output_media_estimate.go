package controller

import (
	"math"

	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

const (
	// maxOutputImageTokens is the largest token count published for one image in a
	// chat response: 3,780 for a 4K render (https://ai.google.dev/gemini-api/docs/pricing).
	// It prices an image whose size and tokens the receipt does not state.
	maxOutputImageTokens = 3_780
	// maxOutputVideoTokensPerSecond is the largest published token rate of generated
	// video: 5,792 per second for Gemini Omni (same source).
	maxOutputVideoTokensPerSecond = 5_792
	// maxPlausibleOutputTokens bounds an estimate made from a provider's own count.
	maxPlausibleOutputTokens = 1 << 40

	// outputImageTierUnknownReason labels images billed at the model's dearest
	// size and quality because its price table does not list the rendered one.
	outputImageTierUnknownReason = "output_image_tier_not_in_price_table"
	// outputImagePriceMissingReason labels images billed at the provider's dearest
	// price because the channel's image pricing block states no price.
	outputImagePriceMissingReason = "output_image_price_missing_in_channel"
	// outputImageTokensUnreportedReason labels images of a model without an image
	// price whose receipt does not count image tokens, billed as output tokens.
	outputImageTokensUnreportedReason = "output_image_tokens_not_reported"
	// outputImageUnpricedReason labels images that no price of the model covers.
	outputImageUnpricedReason = "output_image_unpriced_retained_reservation"
	// outputVideoTokensUnreportedReason labels video of a model without a video
	// price, billed as output tokens.
	outputVideoTokensUnreportedReason = "output_video_tokens_not_reported"
	// outputVideoUnpricedReason labels video that no price of the model covers.
	outputVideoUnpricedReason = "output_video_unpriced_retained_reservation"
)

// unpricedOutput is generated media of a model that has no price for it.
type unpricedOutput struct {
	// Media names the modality in logs.
	Media string
	// ReportedTokens is the receipt's token count for this modality. It is part of
	// the receipt's completion tokens. Zero means that the receipt states none.
	ReportedTokens int
	// PlausibleTokens is the largest token count this media can have.
	PlausibleTokens int
	// UnreportedReason and UnpricedReason label the two kinds of estimate.
	UnreportedReason, UnpricedReason string
}

// chargeUnpricedOutput bills media of a model that has no media price from the
// model's output token price. Parameters: usage is the receipt and is updated;
// output describes the media. The charge is added to usage.ToolsCost only for
// tokens that the receipt does not already contain.
func (ctx outputBillingContext) chargeUnpricedOutput(usage *relaymodel.Usage, output unpricedOutput) {
	generated := usage.CompletionTokens
	if details := usage.CompletionTokensDetails; details != nil {
		generated -= min(max(details.ReasoningTokens, 0), generated) // thinking is never media
	}
	shortfall := max(output.PlausibleTokens-max(generated, 0), 0)
	quota, priced := ctx.outputTokenQuota(usage, shortfall)
	lg := ctx.Logger.With(zap.String("model", ctx.ModelName), zap.String("media", output.Media),
		zap.Int("completion_tokens", usage.CompletionTokens), zap.Int("media_tokens", output.ReportedTokens))

	switch {
	case ctx.flatOrFree(priced):
		lg.Debug("output media is covered by the model's flat or free price")
	case !priced:
		lg.Warn("output media has no price; the reservation is retained")
		if usage.BillingEstimateReason == "" {
			usage.BillingEstimateReason = output.UnpricedReason
		}
	case output.ReportedTokens > 0 || shortfall == 0:
		// The media is not free: the receipt's completion tokens contain it, and
		// settlement charges them at the completion price. A second charge here
		// would bill the same tokens twice.
		lg.Debug("output media is billed as completion tokens")
	default:
		lg.Warn("output media has no price and no token receipt; charging its largest plausible tokens",
			zap.Int("estimated_tokens", shortfall), zap.Int64("quota", quota))
		if usage.PromptTokens == 0 && usage.CompletionTokens == 0 && usage.BillingEstimateReason == "" {
			// Without any receipt the reservation remains the lower bound.
			usage.BillingEstimateReason = output.UnreportedReason
		}
		ctx.completeOutputUsage(usage)
		usage.ToolsCost = saturatingQuotaAdd(usage.ToolsCost, quota)
		labelOutputEstimate(usage, output.UnreportedReason)
	}
}

// outputTokenQuota prices output tokens that a receipt does not contain, on top
// of those it does, with the tariff that settlement applies to the receipt.
// Parameters: usage is the receipt, which is not changed, and tokens the missing
// count. Returns: their quota, and whether the model has an output token price.
func (ctx outputBillingContext) outputTokenQuota(usage *relaymodel.Usage, tokens int) (int64, bool) {
	price := func(extra int) quotautil.ComputeResult {
		receipt := *usage
		receipt.CompletionTokens = max(receipt.CompletionTokens, 0) + extra
		// One unit keeps Compute's minimum charge of a request out of the difference.
		receipt.ToolsCost = 1
		receipt.UpstreamCostUSD, receipt.ImageTokensBilledSeparately, receipt.SettlementReceipts = 0, 0, nil
		return quotautil.Compute(quotautil.ComputeInput{
			Usage:     &receipt,
			ModelName: ctx.ModelName,
			ModelRatio: pricing.ResolveModelRatioAt(ctx.ModelName, ctx.ChannelModelConfigs, ctx.ChannelModelRatio,
				ctx.PricingAdaptor, ctx.RequestTime),
			ChannelModelRatio:      ctx.ChannelModelRatio,
			GroupRatio:             ctx.Billed.Group,
			ChannelModelConfigs:    ctx.ChannelModelConfigs,
			ChannelCompletionRatio: ctx.ChannelCompletionRatio,
			PricingAdaptor:         ctx.PricingAdaptor,
			RequestTime:            ctx.RequestTime,
			ServiceTier:            ctx.ServiceTier,
			ResidencyMultiplier:    ctx.Billed.Residency,
		})
	}
	with := price(tokens)
	return with.TotalQuota - price(0).TotalQuota, with.UsedModelRatio*with.UsedCompletionRatio > 0
}

// flatOrFree reports whether the model's media needs no charge of its own: a flat
// generation price covers the whole answer, or the provider or operator declared the
// model free. A zero token price alone does not: a model that is priced in another
// unit has a zero ratio because its tokens have no price. Parameters: tokenPriced
// reports whether the model has an output token price.
func (ctx outputBillingContext) flatOrFree(tokenPriced bool) bool {
	if _, applies, err := pricing.ResolveGenerationTariff(ctx.ModelName, ctx.ChannelModelConfigs, ctx.PricingAdaptor, ctx.RequestTime); applies && err == nil {
		return true
	}
	effective, _ := pricing.ResolveModelConfig(ctx.ModelName, ctx.ChannelModelConfigs, ctx.PricingAdaptor, ctx.RequestTime)
	if effective.PerCall != nil && effective.PerCall.UsdPerThousandCalls == 0 {
		return true // the documented way to make a model free
	}
	if tokenPriced {
		return false
	}
	provider, known := pricing.ResolveModelConfig(ctx.ModelName, nil, ctx.PricingAdaptor, ctx.RequestTime)
	return known && !pricedInOtherUnit(effective) && !pricedInOtherUnit(provider)
}

// pricedInOtherUnit reports whether cfg prices its model by anything but tokens.
// Parameters: cfg is a resolved configuration.
func pricedInOtherUnit(cfg adaptor.ModelConfig) bool {
	return cfg.PerCall != nil || cfg.PerPage != nil || cfg.Video.HasData() || cfg.Image.HasData() ||
		cfg.Audio.HasData() || cfg.Embedding.HasData()
}

// completeOutputUsage fills the prompt and total counts that a receipt with a media
// charge lacks. Parameters: usage is updated.
func (ctx outputBillingContext) completeOutputUsage(usage *relaymodel.Usage) {
	if usage.PromptTokens == 0 && ctx.PromptTokens > 0 {
		usage.PromptTokens = ctx.PromptTokens
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
}

// labelOutputEstimate records that a measured receipt includes media billed at its
// largest plausible price. Unlike BillingEstimateReason it does not raise the charge
// to the reservation, because the receipt's tokens are exact. Parameters: usage is
// updated and keeps an earlier reason; an empty reason changes nothing.
func labelOutputEstimate(usage *relaymodel.Usage, reason string) {
	if usage.BillingUpperBoundReason == "" {
		usage.BillingUpperBoundReason = reason
	}
}

// plausibleOutputTokens returns the largest token count of units of media.
// Parameters: units is a positive count or duration and perUnit its largest token
// rate. Returns: the rounded-up product, bounded so that a malformed count cannot
// overflow the charge.
func plausibleOutputTokens(units, perUnit float64) int {
	return int(math.Ceil(min(units*perUnit, maxPlausibleOutputTokens)))
}
