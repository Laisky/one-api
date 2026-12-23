package controller

import (
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// validateOutputMediaTariff refuses, before any reservation or provider call, a chat
// request that asks for images or video from a model without any price for them. A
// model with an output token price is admitted, because settlement can charge its
// media as tokens. Parameters: c supplies the channel's prices, meta the mapped model
// and modalities the request's output modalities. Returns: a 503 configuration error,
// so that another channel can serve the request, or nil.
func validateOutputMediaTariff(c *gin.Context, meta *metalib.Meta, modalities []string) *relaymodel.ErrorWithStatusCode {
	var image, video bool
	for _, modality := range modalities {
		image = image || strings.EqualFold(strings.TrimSpace(modality), "image")
		video = video || strings.EqualFold(strings.TrimSpace(modality), "video")
	}
	if !image && !video {
		return nil
	}
	ctx, ok := outputBillingContextFromRequest(c, meta)
	if !ok || ctx.Billed.Ratio <= 0 {
		return nil
	}
	_, tokenPriced := ctx.outputTokenQuota(&relaymodel.Usage{}, 1)
	if tokenPriced || ctx.flatOrFree(tokenPriced) {
		return nil
	}
	if _, priced := ctx.outputImageTariff(meta); image && !priced {
		return openai.ErrorWrapper(errors.Errorf("model %s has no price for generated images; configure one in the channel model_configs", ctx.ModelName),
			"image_pricing_unavailable", http.StatusServiceUnavailable)
	}
	if video && ctx.outputVideoTariff() == nil {
		return openai.ErrorWrapper(errors.Errorf("model %s has no price for generated video; configure one in the channel model_configs", ctx.ModelName),
			"video_pricing_unavailable", http.StatusServiceUnavailable)
	}
	return nil
}

// outputVideoTariff returns the per-second price of generated video: the channel's, or
// the provider's when the channel's block states no price, or nil without either.
func (ctx outputBillingContext) outputVideoTariff() *adaptor.VideoPricingConfig {
	for _, configs := range []map[string]model.ModelConfigLocal{ctx.ChannelModelConfigs, nil} {
		cfg, _ := pricing.ResolveModelConfig(ctx.ModelName, configs, ctx.PricingAdaptor, ctx.RequestTime)
		if cfg.Video != nil && cfg.Video.PerSecondUsd > 0 {
			return cfg.Video
		}
	}
	return nil
}
