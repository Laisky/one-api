package controller

import (
	"strings"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/billing/ratio"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// outputBillingContext is what pricing generated media needs beside the receipt: the
// attempt's price sources without a usage, and the price factor. A media charge uses
// Billed.Ratio, while quota.Compute combines the parts of ComputeInput itself.
type outputBillingContext struct {
	quotautil.ComputeInput
	Billed       billedGroup
	PromptTokens int
	Logger       glog.Logger
}

// outputBillingContextFromRequest collects the prices of an attempt's generated media.
// Parameters: c holds the channel and meta identifies the attempt. Returns: the context,
// and false when the channel has no pricing adaptor.
func outputBillingContextFromRequest(c *gin.Context, meta *metalib.Meta) (outputBillingContext, bool) {
	lg := gmw.GetLogger(c)
	input, billed := priceSources(c, meta, meta.ActualModelName)
	if input.PricingAdaptor == nil {
		lg.Warn("output media was not charged: the channel has no pricing adaptor",
			zap.String("model", meta.ActualModelName),
			zap.Int("channel_type", meta.ChannelType),
			zap.Int("api_type", meta.APIType),
		)
		return outputBillingContext{}, false
	}
	input.ServiceTier = meta.ServiceTier // prices a receipt without a tier
	return outputBillingContext{ComputeInput: input, Billed: billed, PromptTokens: meta.PromptTokens, Logger: lg}, true
}

// applyOutputImageCharges adds per-image quota usage for chat/response outputs that include images.
// Parameters: c is the Gin context for the request; usagePtr points to the usage struct to update;
// meta carries model identity and pricing context.
// Returns: nothing; the usage.ToolsCost field is augmented when applicable. Images
// without an exact price are charged at the highest known one and labeled as an
// estimate (usage.BillingUpperBoundReason or usage.BillingEstimateReason).
func applyOutputImageCharges(c *gin.Context, usagePtr **relaymodel.Usage, meta *metalib.Meta) {
	if c == nil || meta == nil || usagePtr == nil {
		return
	}

	imageCount := c.GetInt(ctxkey.OutputImageCount)
	if imageCount <= 0 {
		return
	}

	billingCtx, ok := outputBillingContextFromRequest(c, meta)
	if !ok {
		return
	}
	usage := *usagePtr
	if usage == nil {
		usage = &relaymodel.Usage{}
		*usagePtr = usage
	}

	if billingCtx.Billed.Ratio <= 0 {
		billingCtx.Logger.Debug("output image billing skipped for a free group",
			zap.String("model", billingCtx.ModelName), zap.Int("image_count", imageCount))
		return
	}

	tariff, priced := billingCtx.outputImageTariff(meta)
	if !priced {
		billingCtx.chargeUnpricedImages(usage, imageCount)
		return
	}

	groupRatio := billingCtx.Billed.Ratio
	// The fixed-size wire should yield 1120 image tokens for each observed
	// image. An inconsistent provider receipt must not underprice the excess.
	if isNativeNanoImageBilling(meta) && geminiOpenaiCompatible.IsGeminiNanoBanana3Model(meta.ActualModelName) && usage.CandidateImageTokens > 0 {
		equivalentCount := usage.CandidateImageTokens / 1120
		if usage.CandidateImageTokens%1120 != 0 {
			equivalentCount++
		}
		if equivalentCount > imageCount {
			imageCount = equivalentCount
			labelOutputEstimate(usage, "native_nano3_image_receipt_exceeds_fixed_size")
		}
	}
	imageQuota, err := calculateImageBaseQuota(tariff.UnitUsd, 0, tariff.Tier, groupRatio, imageCount)
	if err != nil {
		// The provider's own image count cannot reach this range in a real
		// response; a charge that cannot be represented is not posted.
		billingCtx.Logger.Warn("output image billing skipped: charge is not representable",
			zap.String("model", billingCtx.ModelName),
			zap.Int("image_count", imageCount),
			zap.Error(err))
		return
	}

	billingCtx.completeOutputUsage(usage)
	usage.ToolsCost += imageQuota
	labelOutputEstimate(usage, tariff.EstimateReason)
	// Image candidate tokens are already part of Gemini's completion-token
	// receipt. Exclude the measured portion from token pricing only after the
	// separate per-image fee was actually admitted and applied. Preserve the
	// original upstream usage counts for API clients, logs, and metrics.
	if !c.GetBool(ctxkey.GeminiOutputIncomplete) && usage.CandidateImageTokens > 0 && usage.CompletionTokens > 0 {
		usage.ImageTokensBilledSeparately = min(usage.CandidateImageTokens, usage.CompletionTokens)
	}

	fields := []zap.Field{
		zap.String("model", billingCtx.ModelName),
		zap.Int("image_count", imageCount),
		zap.String("size", tariff.Size),
		zap.String("quality", tariff.Quality),
		zap.Float64("unit_usd", tariff.UnitUsd*tariff.Tier),
		zap.Float64("image_tier", tariff.Tier),
		zap.Int64("image_quota", imageQuota),
		zap.Float64("group_ratio", groupRatio),
		zap.Float64("quota_per_usd", ratio.QuotaPerUsd),
	}
	if tariff.EstimateReason != "" {
		billingCtx.Logger.Warn("output images charged at the model's highest image price",
			append(fields, zap.String("billing_estimate_reason", tariff.EstimateReason))...)
		return
	}
	billingCtx.Logger.Debug("output image billing applied", fields...)
}

// outputImageTariff is the price of one image in a chat or Responses answer.
type outputImageTariff struct {
	// UnitUsd is the base price and Tier the factor of the size and quality.
	UnitUsd, Tier float64
	Size, Quality string
	// EstimateReason is set when Tier or UnitUsd is the highest known price
	// instead of the price of the rendered image.
	EstimateReason string
}

// outputImageTariff resolves the price of a generated image. Parameters: meta
// identifies the transport, which decides the rendered default. Returns: the price of
// the default size and quality when the model's table lists it, otherwise the model's
// highest image price as an estimate, and false when the model has no image price.
func (ctx outputBillingContext) outputImageTariff(meta *metalib.Meta) (outputImageTariff, bool) {
	cfg, _ := pricing.ResolveImagePricing(ctx.ModelName, ctx.ChannelModelConfigs, ctx.PricingAdaptor, ctx.RequestTime)
	if cfg == nil {
		return outputImageTariff{}, false
	}
	if cfg.PricePerImageUsd <= 0 {
		if unit := highestMegapixelPriceUsd(cfg); unit > 0 {
			return outputImageTariff{UnitUsd: unit, Tier: 1, EstimateReason: outputImageTierUnknownReason}, true
		}
		// A channel block of multipliers without a price replaces the provider's
		// block. The provider's price is then the only known one.
		provider, _ := pricing.ResolveImagePricing(ctx.ModelName, nil, ctx.PricingAdaptor, ctx.RequestTime)
		if provider == nil {
			return outputImageTariff{}, false
		}
		tariff := outputImageTariff{UnitUsd: provider.PricePerImageUsd, Tier: max(highestImageTier(provider), highestImageTier(cfg)),
			EstimateReason: outputImagePriceMissingReason}
		if tariff.UnitUsd <= 0 {
			tariff.UnitUsd, tariff.Tier = highestMegapixelPriceUsd(provider), 1
		}
		return tariff, tariff.UnitUsd > 0
	}

	tariff := outputImageTariff{UnitUsd: cfg.PricePerImageUsd, Size: cfg.DefaultSize, Quality: cfg.DefaultQuality}
	// Native Nano chat does not send imageConfig.imageSize; the provider default is 1K.
	// Keep channel pricing overrides for that tier and preserve other providers' defaults.
	if isNativeNanoImageBilling(meta) {
		tariff.Size, tariff.Quality = "1024x1024", "standard"
	}
	if tariff.Size == "" {
		tariff.Size = "1024x1024"
	}
	if tariff.Quality == "" {
		tariff.Quality = "standard"
	}
	if override, ok := getChannelImageTierOverride(ctx.ChannelModelRatio, ctx.ModelName, tariff.Size, tariff.Quality); ok {
		tariff.Tier = override
		return tariff, true
	}
	tier, err := getImageCostRatio(&relaymodel.ImageRequest{Model: ctx.ModelName, Size: tariff.Size, Quality: tariff.Quality}, cfg)
	if err != nil {
		ctx.Logger.Debug("output image tier is not in the price table",
			zap.String("model", ctx.ModelName), zap.Error(errors.Wrap(err, "resolve image tier")))
		tier = highestImageTier(cfg)
		for key, value := range ctx.ChannelModelRatio {
			if strings.HasPrefix(key, "$image-tier:"+ctx.ModelName+"|") {
				tier = max(tier, value)
			}
		}
		tariff.EstimateReason = outputImageTierUnknownReason
	}
	tariff.Tier = tier
	return tariff, true
}

// highestMegapixelPriceUsd returns the price of one image of 4096x4096, the largest
// size of the image APIs, for a model priced by megapixel. Parameters: cfg is an image
// price block. Returns: USD, or 0 without a valid megapixel price.
func highestMegapixelPriceUsd(cfg *adaptor.ImagePricingConfig) float64 {
	if cfg.Megapixel == nil {
		return 0
	}
	quote, err := pricing.QuoteImageMegapixels(cfg.Megapixel, 4096, 4096, nil)
	if err != nil {
		return 0 // an invalid tariff is no price; the caller charges tokens instead
	}
	return quote.UnitUsd
}

// highestImageTier returns the largest size and quality factor of cfg, at least 1.
// Parameters: cfg is an image price block.
func highestImageTier(cfg *adaptor.ImagePricingConfig) float64 {
	highest := func(table map[string]float64) float64 {
		value := 1.0
		for _, factor := range table {
			value = max(value, factor)
		}
		return value
	}
	if len(cfg.QualitySizeMultipliers) == 0 {
		return highest(cfg.SizeMultipliers) * highest(cfg.QualityMultipliers)
	}
	tier := 1.0
	for _, sizes := range cfg.QualitySizeMultipliers {
		tier = max(tier, highest(sizes))
	}
	return tier
}
