package quota

import (
	"math"

	modelcfg "github.com/Laisky/one-api/model"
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
func resolveTokenPricing(input ComputeInput, resolvedModelCfg adaptor.ModelConfig, hasResolvedModelCfg bool) tokenPricing {
	pricingAdaptor := input.PricingAdaptor
	hasChannelModelRatioOverride := hasModelRatioFlatOverride(input.ModelName, input.ChannelModelRatio, input.ChannelModelConfigs)
	baseRatio := input.ModelRatio
	completionRatioResolved := resolveCompletionRatio(input.ModelName, resolvedModelCfg, hasResolvedModelCfg, input.ChannelCompletionRatio, input.ChannelModelConfigs, pricingAdaptor, input.RequestTime)

	if hasResolvedModelCfg {
		// Preserve legacy fallback behavior: when channel config omits base ratio/completion
		// (keeps zero values), continue using the resolved three-layer ratios as base values.
		if resolvedModelCfg.Ratio == 0 {
			resolvedModelCfg.Ratio = baseRatio
		}
		if resolvedModelCfg.CompletionRatio == 0 {
			resolvedModelCfg.CompletionRatio = completionRatioResolved
		}
	} else {
		// Build a minimal config from resolved base ratios if no config was found.
		resolvedModelCfg = adaptor.ModelConfig{
			Ratio:           baseRatio,
			CompletionRatio: completionRatioResolved,
		}
	}

	// Processing tier, speed and residency scale the whole tariff, including a
	// flat channel override, before the context tier is selected.
	rates, _ := resolveProcessingRates(input, resolvedModelCfg)
	resolvedModelCfg = rates.Apply(resolvedModelCfg)
	baseRatio *= rates.Token

	tierPromptTokens := promptTokensForTier(input.ModelName, input.Usage)
	eff := pricing.ResolveEffectivePricingForUsageFromConfig(tierPromptTokens, input.Usage.CompletionTokens, resolvedModelCfg)
	if hasResolvedModelCfg && hasChannelModelRatioOverride {
		eff = floorOmittedWritesAtFlatRatio(eff, baseRatio, input.ModelName, input.ChannelModelConfigs)
	}

	usedModelRatio := baseRatio
	usedCompletionRatio := completionRatioResolved

	if hasResolvedModelCfg {
		if !hasChannelModelRatioOverride {
			usedModelRatio = eff.InputRatio
		}
		baseComp := eff.OutputRatio
		completionBaseRatio := eff.InputRatio
		if hasChannelModelRatioOverride {
			completionBaseRatio = usedModelRatio
			baseComp = usedModelRatio * completionRatioResolved
			for _, tier := range resolvedModelCfg.Tiers {
				if !pricing.TierApplies(tierPromptTokens, input.Usage.CompletionTokens, tier) {
					continue
				}
				if tier.CompletionRatio != 0 {
					baseComp = usedModelRatio * tier.CompletionRatio
				}
			}
		}
		if completionBaseRatio != 0 {
			baseComp = baseComp / completionBaseRatio
		} else {
			baseComp = 1.0
		}
		usedCompletionRatio = baseComp
	} else if pricingAdaptor != nil {
		// Optimized check: only use effective pricing if the input model ratio matches the adaptor base.
		// This avoids extra GetDefaultModelPricing() map lookups when not needed.
		adaptorBase := pricingAdaptor.GetModelRatio(input.ModelName)
		if math.Abs(baseRatio-adaptorBase) < 1e-12 {
			usedModelRatio = eff.InputRatio
			baseComp := eff.OutputRatio
			if eff.InputRatio != 0 {
				baseComp = eff.OutputRatio / eff.InputRatio
			} else {
				baseComp = 1.0
			}
			usedCompletionRatio = baseComp
		}
	}

	return tokenPricing{effective: eff, input: usedModelRatio, completion: usedCompletionRatio,
		serviceTier: billedServiceTier(input, resolvedModelCfg), processing: rates.Token}
}

// floorOmittedWritesAtFlatRatio keeps a legacy flat ratio override from
// billing a cache write the channel entry omits below the override's input
// price. The pricing layer prices omitted writes against the entry's (or the
// provider's) input price, which a differing flat override replaces.
// Parameters: eff is the selected tariff, flatRatio the override input
// ratio, and modelName and configs locate the channel entry. Returns: eff
// with each omitted, priced write ratio raised to at least flatRatio; stated
// write prices and models without a channel entry are unchanged.
func floorOmittedWritesAtFlatRatio(eff pricing.EffectivePricing, flatRatio float64, modelName string, configs map[string]modelcfg.ModelConfigLocal) pricing.EffectivePricing {
	below := func(write float64) bool { return write > 0 && write < flatRatio }
	local, ok := configs[modelName]
	if !ok || (!below(eff.CacheWrite5mRatio) && !below(eff.CacheWrite1hRatio) && !below(eff.CacheWrite12hRatio)) {
		return eff
	}
	states5m, states1h, states12h := pricing.EntryStatesCacheWrites(local)
	if !states5m && eff.CacheWrite5mRatio > 0 {
		eff.CacheWrite5mRatio = max(eff.CacheWrite5mRatio, flatRatio)
	}
	if !states1h && eff.CacheWrite1hRatio > 0 {
		eff.CacheWrite1hRatio = max(eff.CacheWrite1hRatio, flatRatio)
	}
	if !states12h && eff.CacheWrite12hRatio > 0 {
		eff.CacheWrite12hRatio = max(eff.CacheWrite12hRatio, flatRatio)
	}
	return eff
}
