package controller

import (
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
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
	return pricing.StrictGPTImageBucketPrices(strictGPTImageInputTokens(usage), completion, cfg)
}
