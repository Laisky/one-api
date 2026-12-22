package anthropic

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

const (
	// fastSpeedMultiplier is the published factor of fast inference over every
	// standard token rate, cache reads and writes included.
	// https://platform.claude.com/docs/en/about-claude/pricing#fast-mode-pricing
	fastSpeedMultiplier = 2
	// usInferenceMultiplier is the published factor of US-only inference over
	// every token rate; it stacks with the fast-speed factor.
	// https://platform.claude.com/docs/en/build-with-claude/data-residency
	usInferenceMultiplier = 1.1
)

// fastSpeedModels lists the models the first-party Claude API serves at fast
// speed (verified 2026-12-22). Opus 4.6 accepts the control but runs at standard
// speed, and Opus 5.6 rejects it here although Vertex AI serves it.
// https://platform.claude.com/docs/en/build-with-claude/fast-mode#feature-availability
var fastSpeedModels = []string{"claude-opus-5", "claude-opus-5-5", "claude-fable-5-2", "claude-mythos-5-2"}

// geoPricedModels lists the models that accept inference_geo, which are the
// Claude 4.6 and later ones. Earlier models reject the control.
var geoPricedModels = []string{
	"claude-opus-4-6", "claude-opus-4-7", "claude-opus-4-8", "claude-opus-5", "claude-opus-5-5", "claude-opus-5-6",
	"claude-sonnet-4-6", "claude-sonnet-5", "claude-sonnet-5-5", "claude-sonnet-5-6", "claude-haiku-5-5",
	"claude-fable-5", "claude-fable-5-1", "claude-fable-5-2", "claude-mythos-5", "claude-mythos-5-1", "claude-mythos-5-2",
}

// FastSpeedTariff returns the published fast-inference price relative to the
// standard tariff. It takes no parameters and returns a fresh map, for catalogs
// of platforms that serve a model at fast speed.
func FastSpeedTariff() map[string]adaptor.ServiceTierPricing {
	return map[string]adaptor.ServiceTierPricing{adaptor.InferenceSpeedFast: {Multiplier: fastSpeedMultiplier}}
}

// withProcessingTariffs adds the first-party fast-speed and inference-location
// prices to catalog. Parameters: catalog holds the standard tariffs and is
// modified in place. Returns: catalog.
func withProcessingTariffs(catalog map[string]adaptor.ModelConfig) map[string]adaptor.ModelConfig {
	for _, name := range fastSpeedModels {
		config := catalog[name]
		config.ServiceTiers = FastSpeedTariff()
		catalog[name] = config
	}
	for _, name := range geoPricedModels {
		config := catalog[name]
		config.GeoMultipliers = map[string]float64{"us": usInferenceMultiplier}
		catalog[name] = config
	}
	return catalog
}
