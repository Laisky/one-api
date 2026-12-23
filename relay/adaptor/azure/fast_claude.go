package azure

import (
	"fmt"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
)

// fastClaudeTariff derives the tariff of a fast-speed deployment from its
// standard model. Every token rate, cache reads and writes included, carries the
// fast factor, and a receipt that reports speed "fast" adds nothing further.
// Parameters: config is the standard model's catalog entry and base its name.
// Returns: a separate entry that shares no price with config.
func fastClaudeTariff(config adaptor.ModelConfig, base string) adaptor.ModelConfig {
	factor := anthropic.FastSpeedTariff()[adaptor.InferenceSpeedFast].Multiplier
	config = config.Clone()
	config.Ratio *= factor
	config.CachedInputRatio *= factor
	config.CacheWrite5mRatio *= factor
	config.CacheWrite1hRatio *= factor
	for i := range config.Tiers {
		tier := &config.Tiers[i]
		tier.Ratio *= factor
		tier.CachedInputRatio *= factor
		tier.CacheWrite5mRatio *= factor
		tier.CacheWrite1hRatio *= factor
	}
	config.ServiceTiers = map[string]adaptor.ServiceTierPricing{adaptor.InferenceSpeedFast: {Multiplier: 1}}
	config.Description = fmt.Sprintf("Fast-speed deployment of %s on Microsoft Foundry, at 2x every standard token rate. Name the deployment after this model and omit the speed field. %s", base, config.Description)
	return config
}
