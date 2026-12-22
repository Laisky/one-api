package azure

import (
	"fmt"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
)

// foundryFastBase returns the standard model behind a fast-speed Claude
// deployment. Parameters: modelName is the billed model. Returns: the standard
// model and whether modelName is a fast-speed deployment model.
func foundryFastBase(modelName string) (string, bool) {
	base, ok := FoundryFastClaudeModels[modelName]
	return base, ok
}

// fastClaudeTariff derives the tariff of a fast-speed deployment from its
// standard model. Every token rate, cache reads and writes included, carries the
// fast factor, and a receipt that reports speed "fast" adds nothing further.
// Parameters: config is the standard model's catalog entry and base its name.
// Returns: a separate entry that shares no price with config.
func fastClaudeTariff(config adaptor.ModelConfig, base string) adaptor.ModelConfig {
	factor := anthropic.FastSpeedTariff()[adaptor.InferenceSpeedFast].Multiplier
	config.Ratio *= factor
	config.CachedInputRatio *= factor
	config.CacheWrite5mRatio *= factor
	config.CacheWrite1hRatio *= factor
	tiers := make([]adaptor.ModelRatioTier, 0, len(config.Tiers))
	for _, tier := range config.Tiers {
		tier.Ratio *= factor
		tier.CachedInputRatio *= factor
		tier.CacheWrite5mRatio *= factor
		tier.CacheWrite1hRatio *= factor
		tiers = append(tiers, tier)
	}
	if config.Tiers = nil; len(tiers) > 0 {
		config.Tiers = tiers
	}
	config.ServiceTiers = map[string]adaptor.ServiceTierPricing{adaptor.InferenceSpeedFast: {Multiplier: 1}}
	config.Description = fmt.Sprintf("Fast-speed deployment of %s on Microsoft Foundry, at 2x every standard token rate. Name the deployment after this model and omit the speed field. %s", base, config.Description)
	return config
}
