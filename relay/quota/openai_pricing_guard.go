package quota

import (
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/pricing"
)

// nativeOpenAIPricingProvider identifies native OpenAI tariff semantics without
// importing a concrete adaptor into quota. Its method takes no parameters and
// returns whether native pricing restrictions apply to the current channel.
type nativeOpenAIPricingProvider interface {
	UsesNativeOpenAIPricing() bool
}

// hasUnpricedOpenAIReceipt reports whether input includes usage outside its
// verified catalog tariff: a processing tier that OpenAI reports but the model's
// tariff does not price, an unreadable tier when the model's policy requires the
// raw receipt or no requested tier is known, or work billed by a generic rule
// because OpenAI publishes no price for it (usesEstimatedCatalogPrice).
// Parameters: input is the settlement input and cfg the resolved tariff. Hosted
// providers bill by their own tariff and are never flagged here.
func hasUnpricedOpenAIReceipt(input ComputeInput, cfg adaptor.ModelConfig) bool {
	policy, declared := adaptor.LookupModelBillingPolicy(input.ModelName)
	native := declared
	if input.PricingAdaptor != nil {
		// Model names alone do not identify a hosted provider's tariff. Keep
		// the conservative fallback when provider identity is unavailable.
		provider, ok := input.PricingAdaptor.(nativeOpenAIPricingProvider)
		native = ok && provider.UsesNativeOpenAIPricing()
	}
	if !native {
		return false
	}
	if tier := adaptor.CanonicalServiceTier(input.Usage.ServiceTier); tier != adaptor.ServiceTierStandard {
		if _, priced := cfg.ServiceTiers[tier]; !priced {
			return true
		}
	}
	if input.Usage.ServiceTierUnverified && (policy.CaptureRawUsageReceipt || strings.TrimSpace(input.ServiceTier) == "") {
		return true
	}
	return declared && usesEstimatedCatalogPrice(input, cfg, policy)
}

// usesEstimatedCatalogPrice reports whether the receipt contains work that the
// catalog prices by OpenAI's generic rule instead of a published price: cache
// writes or a long context, as policy declares. A price the operator states for
// the model on this channel is authoritative, not an estimate. Parameters: input
// is the settlement input, cfg the resolved tariff and policy the model's policy.
func usesEstimatedCatalogPrice(input ComputeInput, cfg adaptor.ModelConfig, policy adaptor.ModelBillingPolicy) bool {
	if input.ChannelModelRatio[input.ModelName] != 0 || input.ChannelModelConfigs[input.ModelName].Ratio != 0 {
		return false
	}
	usage := input.Usage
	if policy.CacheWritePriceEstimated && (usage.CacheWrite5mTokens > 0 || usage.CacheWrite12hTokens > 0) {
		return true
	}
	prompt := usage.PromptTokensWithCache(input.ModelName)
	return policy.LongContextPriceEstimated && slices.ContainsFunc(cfg.Tiers, func(tier adaptor.ModelRatioTier) bool {
		return pricing.TierApplies(prompt, usage.CompletionTokens, tier)
	})
}
