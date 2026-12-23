package controller

import (
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// resolveStrictGPTImageUsageConfig captures effective pricing at request start.
// The resolution is shared with the models display
// (pricing.ResolveStrictGPTImageTokenTariff). Parameters: name selects the
// model, configs/ratios contain channel overrides, provider supplies defaults,
// and at anchors time windows. Returns: a private configuration with
// unspecified fields inherited and explicit overrides retained.
func resolveStrictGPTImageUsageConfig(name string, configs map[string]model.ModelConfigLocal, ratios map[string]float64, provider adaptor.Adaptor, at time.Time) adaptor.ModelConfig {
	return pricing.ResolveStrictGPTImageTokenTariff(name, configs, ratios, provider, at)
}

// strictGPTImageConfiguredPrices converts request-start channel pricing into
// the five strict bucket prices for the tier the receipt reaches. Parameters:
// usage selects the tier and cfg is the resolved configuration. Returns: USD
// per million tokens for each bucket.
func strictGPTImageConfiguredPrices(usage *relaymodel.Usage, cfg adaptor.ModelConfig) gptImageTokenBucketPricing {
	completion := 0
	if usage != nil {
		completion = usage.CompletionTokens
	}
	effective := pricing.ResolveEffectivePricingForUsageFromConfig(strictGPTImageInputTokens(usage), completion, cfg)
	imageRatio := 8.0 / 5.0
	if cfg.Image != nil && cfg.Image.PromptRatio != 0 {
		imageRatio = cfg.Image.PromptRatio
	}
	cached := effective.CachedInputRatio
	if cached == 0 {
		cached = effective.InputRatio
	} else if cached < 0 {
		cached = 0
	}
	return gptImageTokenBucketPricing{
		InputTextUSD:        effective.InputRatio / billingratio.MilliTokensUsd,
		CachedInputTextUSD:  cached / billingratio.MilliTokensUsd,
		InputImageUSD:       effective.InputRatio * imageRatio / billingratio.MilliTokensUsd,
		CachedInputImageUSD: cached * imageRatio / billingratio.MilliTokensUsd,
		OutputImageUSD:      effective.OutputRatio / billingratio.MilliTokensUsd,
	}
}
