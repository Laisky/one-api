package anthropic

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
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

// longContextPricedModels lists the models whose prompts over 200,000 tokens cost more. The
// 1M-token window of these models was an opt-in beta, and later models include it at one
// price. Anthropic ended the beta on 2026-04-30 and refuses longer prompts since, so the
// price applies only where such a prompt is still served.
// Sources (verified 2026-12-22):
//   - https://claude.com/blog/1m-context (USD 6 input and 22.50 output per million tokens)
//   - https://platform.claude.com/docs/en/release-notes/overview (2026-02-05 and 2026-04-30)
var longContextPricedModels = []string{
	"claude-sonnet-4-0", "claude-sonnet-4-20250514", "claude-sonnet-4-5", "claude-sonnet-4-5-20250929",
}

// SonnetLongContextTiers returns the long-context price of Claude Sonnet 4 and 4.5: twice
// the input and cache rates and 1.5 times the output rate for the whole request.
// Parameters: threshold is the first prompt size, cache reads and writes included, that pays
// it. Returns: a fresh slice, for catalogs of platforms that publish the same price.
func SonnetLongContextTiers(threshold int) []adaptor.ModelRatioTier {
	return []adaptor.ModelRatioTier{{
		InputTokenThreshold: threshold,
		Ratio:               6 * ratio.MilliTokensUsd,
		CompletionRatio:     22.5 / 6,
		CachedInputRatio:    0.6 * ratio.MilliTokensUsd,
		CacheWrite5mRatio:   7.5 * ratio.MilliTokensUsd,
		CacheWrite1hRatio:   12 * ratio.MilliTokensUsd,
	}}
}

// FastSpeedTariff returns the published fast-inference price relative to the
// standard tariff. It takes no parameters and returns a fresh map, for catalogs
// of platforms that serve a model at fast speed.
func FastSpeedTariff() map[string]adaptor.ServiceTierPricing {
	return map[string]adaptor.ServiceTierPricing{adaptor.InferenceSpeedFast: {Multiplier: fastSpeedMultiplier}}
}

// withProcessingTariffs adds the first-party fast-speed, inference-location and
// long-context prices to catalog. Parameters: catalog holds the standard tariffs and is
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
	for _, name := range longContextPricedModels {
		config := catalog[name]
		// Exactly 200,000 tokens still use the standard price.
		config.Tiers = SonnetLongContextTiers(200_001)
		catalog[name] = config
	}
	return catalog
}
