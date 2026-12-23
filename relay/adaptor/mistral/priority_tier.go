package mistral

import (
	"slices"

	"github.com/Laisky/one-api/relay/adaptor"
)

// priorityTierMultiplier is what Mistral charges for priority processing over the list
// price of input, output and cached tokens alike. It publishes one factor and no list of
// models, because each account is entitled separately. Verified 2026-12-22:
// https://docs.mistral.ai/inference/priority-tier
const priorityTierMultiplier = 1.75

// withPriorityTier prices priority processing for every model of the Chat Completions
// API, the only one of this adaptor's endpoints that has a service_tier. Parameters:
// catalog is changed in place. Returns: catalog.
func withPriorityTier(catalog map[string]adaptor.ModelConfig) map[string]adaptor.ModelConfig {
	for name, cfg := range catalog {
		if slices.Contains(cfg.SupportedFeatures, "tools") { // see chatFeatures
			cfg.ServiceTiers = map[string]adaptor.ServiceTierPricing{adaptor.ServiceTierPriority: {Multiplier: priorityTierMultiplier}}
			catalog[name] = cfg
		}
	}
	return catalog
}
