package quota

import (
	"cmp"
	"math"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/pricing"
)

// tokenPricing holds the effective tariff and scalar precedence shared by admission and settlement.
type tokenPricing struct {
	effective         pricing.EffectivePricing
	input, completion float64
	// serviceTier and processing are the charged tier and its combined factor.
	serviceTier string
	processing  float64
}

// resolveTokenPricing selects usage tiers while retaining channel scalar overrides
// and fallback ratios. Parameters: input carries usage and pricing context, cfg is
// the resolved request-time configuration and known reports its presence.
// Returns: the normal and cache rates used by both quotes and durable settlement.
func resolveTokenPricing(input ComputeInput, cfg adaptor.ModelConfig, known bool) tokenPricing {
	// A config without a base ratio or completion keeps its other prices and takes
	// the resolved scalar ratios as base values.
	completion := resolveCompletionRatio(input, cfg)
	cfg.Ratio = cmp.Or(cfg.Ratio, input.ModelRatio)
	cfg.CompletionRatio = cmp.Or(cfg.CompletionRatio, completion)

	// Processing tier, speed and residency scale the whole tariff, including a
	// flat channel override, before the context tier is selected.
	rates, _ := resolveProcessingRates(input, cfg)
	cfg = rates.Apply(cfg)
	promptTokens := input.Usage.PromptTokensWithCache(input.ModelName)
	prices := tokenPricing{
		effective:   pricing.ResolveEffectivePricingForUsageFromConfig(promptTokens, input.Usage.CompletionTokens, cfg),
		input:       input.ModelRatio * rates.Token,
		completion:  completion,
		serviceTier: billedServiceTier(input, cfg),
		processing:  rates.Token,
	}
	switch {
	case known && input.flatRatioOverride(input.ModelName):
		prices.effective = floorOmittedWritesAtFlatRatio(prices.effective, prices.input, input)
		for _, tier := range cfg.Tiers {
			if tier.CompletionRatio != 0 && pricing.TierApplies(promptTokens, input.Usage.CompletionTokens, tier) {
				completion = tier.CompletionRatio
			}
		}
		prices.completion = completionOf(prices.input, prices.input*completion)
	case known, input.PricingAdaptor != nil && math.Abs(prices.input-input.PricingAdaptor.GetModelRatio(input.ModelName)) < 1e-12:
		prices.input = prices.effective.InputRatio
		prices.completion = completionOf(prices.effective.InputRatio, prices.effective.OutputRatio)
	}
	return prices
}

// completionOf returns the output price relative to the input price, 1 for free
// input. Parameters: input and output are the ratios.
func completionOf(input, output float64) float64 {
	if input == 0 {
		return 1
	}
	return output / input
}

// floorOmittedWritesAtFlatRatio keeps a legacy flat ratio override from
// billing a cache write the channel entry omits below the override's input
// price. The pricing layer prices omitted writes against the entry's (or the
// provider's) input price, which a differing flat override replaces.
// Parameters: eff is the selected tariff, flatRatio the override input ratio and
// input locates the channel entry. Returns: eff with each omitted, priced write
// ratio raised to at least flatRatio; stated write prices and models without a
// channel entry are unchanged.
func floorOmittedWritesAtFlatRatio(eff pricing.EffectivePricing, flatRatio float64, input ComputeInput) pricing.EffectivePricing {
	local, ok := input.ChannelModelConfigs[input.ModelName]
	if !ok {
		return eff
	}
	raise := func(write *float64, stated bool) {
		if !stated && *write > 0 {
			*write = max(*write, flatRatio)
		}
	}
	states5m, states1h, states12h := pricing.EntryStatesCacheWrites(local)
	raise(&eff.CacheWrite5mRatio, states5m)
	raise(&eff.CacheWrite1hRatio, states1h)
	raise(&eff.CacheWrite12hRatio, states12h)
	return eff
}
