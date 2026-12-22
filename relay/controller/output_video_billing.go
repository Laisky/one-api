package controller

import (
	"math"
	"strings"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	applog "github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// getOutputVideoSeconds reads the output video duration from Gin context.
// Parameters: c is the Gin context for the current request.
// Returns: the positive duration in seconds, or 0 when absent.
func getOutputVideoSeconds(c *gin.Context) float64 {
	if c == nil {
		return 0
	}
	raw, ok := c.Get(ctxkey.OutputVideoSeconds)
	if !ok {
		return 0
	}
	switch v := raw.(type) {
	case float64:
		if v > 0 {
			return v
		}
	case float32:
		if v > 0 {
			return float64(v)
		}
	case int:
		if v > 0 {
			return float64(v)
		}
	case int64:
		if v > 0 {
			return float64(v)
		}
	}
	return 0
}

// getOutputVideoResolution reads the output video resolution string from Gin context.
// Parameters: c is the Gin context for the current request.
// Returns: the resolution string, or empty when absent.
func getOutputVideoResolution(c *gin.Context) string {
	if c == nil {
		return ""
	}
	raw, ok := c.Get(ctxkey.OutputVideoResolution)
	if !ok {
		return ""
	}
	if value, ok := raw.(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

// applyOutputVideoCharges adds per-second quota usage for video outputs.
// Parameters: c is the Gin context for the request; usagePtr points to the usage struct to update;
// meta carries model identity and pricing context.
// Returns: nothing; the usage.ToolsCost field is augmented when applicable. Video
// without an exact price is charged at the highest known one and labeled as an
// estimate (usage.BillingUpperBoundReason or usage.BillingEstimateReason).
func applyOutputVideoCharges(c *gin.Context, usagePtr **relaymodel.Usage, meta *metalib.Meta) {
	if c == nil || meta == nil || usagePtr == nil {
		return
	}

	seconds := getOutputVideoSeconds(c)
	if seconds <= 0 {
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

	if billingCtx.GroupRatio <= 0 {
		billingCtx.Logger.Debug("output video billing skipped for a free group",
			zap.String("model", billingCtx.ModelName), zap.Float64("seconds", seconds))
		return
	}

	videoPricing := billingCtx.outputVideoTariff()
	if videoPricing == nil {
		billingCtx.chargeUnpricedOutput(usage, unpricedOutput{
			Media:            "video",
			PlausibleTokens:  plausibleOutputTokens(seconds, maxOutputVideoTokensPerSecond),
			UnreportedReason: outputVideoTokensUnreportedReason,
			UnpricedReason:   outputVideoUnpricedReason,
		})
		return
	}

	resolution := getOutputVideoResolution(c)
	multiplier := videoPricing.ResolveMultiplier(resolution)
	costUsd := videoPricing.PerSecondUsd * multiplier.Value * seconds
	groupRatio := billingCtx.GroupRatio
	charge := math.Ceil(costUsd * ratio.QuotaPerUsd * groupRatio)
	if math.IsNaN(charge) || charge >= math.MaxInt64 {
		// The provider's own duration cannot reach this range in a real response;
		// a charge that cannot be represented is not posted.
		billingCtx.Logger.Warn("output video billing skipped: charge is not representable",
			zap.String("model", billingCtx.ModelName), zap.Float64("seconds", seconds))
		return
	}

	billingCtx.completeOutputUsage(usage)
	usage.ToolsCost = saturatingQuotaAdd(usage.ToolsCost, int64(charge))
	labelOutputEstimate(usage, multiplier.EstimateReason)

	fields := append(applog.UntrustedIdentifierFields("resolution", resolution),
		zap.String("model", billingCtx.ModelName),
		zap.Float64("seconds", seconds),
		zap.Float64("per_second_usd", videoPricing.PerSecondUsd),
		zap.Float64("multiplier", multiplier.Value),
		zap.Int64("video_quota", int64(charge)),
		zap.Float64("group_ratio", groupRatio),
		zap.Float64("quota_per_usd", ratio.QuotaPerUsd),
	)
	if multiplier.EstimateReason != "" {
		billingCtx.Logger.Warn("output video charged at the model's highest resolution price",
			append(fields, zap.String("billing_estimate_reason", multiplier.EstimateReason))...)
		return
	}
	billingCtx.Logger.Debug("output video billing applied", fields...)
}

// outputVideoTariff resolves the per-second price of generated video: the channel's,
// or the provider's when the channel's block states no price. It takes no parameters.
// Returns: a block with a positive per-second price, or nil when there is none.
func (ctx outputBillingContext) outputVideoTariff() *adaptor.VideoPricingConfig {
	for _, configs := range []map[string]model.ModelConfigLocal{ctx.ChannelModelConfigs, nil} {
		cfg, _ := pricing.ResolveModelConfig(ctx.ModelName, configs, ctx.PricingAdaptor, ctx.RequestTime)
		if cfg.Video != nil && cfg.Video.PerSecondUsd > 0 {
			return cfg.Video
		}
	}
	return nil
}
