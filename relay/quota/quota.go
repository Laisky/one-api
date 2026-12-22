package quota

import (
	"math"
	"time"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// ComputeInput describes all parameters required to calculate quota consumption
// for a particular usage snapshot.
type ComputeInput struct {
	Usage                  *relaymodel.Usage
	ModelName              string
	ModelRatio             float64
	ChannelModelRatio      map[string]float64
	GroupRatio             float64
	ChannelModelConfigs    map[string]modelcfg.ModelConfigLocal
	ChannelCompletionRatio map[string]float64
	PricingAdaptor         adaptor.Adaptor
	RequestTime            time.Time
}

// ComputeResult captures the outcome of a quota calculation, including
// normalized ratios used and cached token details.
type ComputeResult struct {
	// ReportedCostFloor reports that the provider-reported cost exceeded the
	// catalog price and set TotalQuota (see adaptor.ReportedCostBillingPolicy).
	ReportedCostFloor bool
	// UnpricedUsage distinguishes a partial price from an authoritative zero.
	// Realtime and generation contracts set it when their tariff is unresolved.
	UnpricedUsage bool
	// UnpricedModality reports a native Live receipt with usage in a modality
	// its tariff cannot price; settlement keeps the funded estimate for it.
	UnpricedModality bool
	// BillingIssues marks unresolved Realtime receipts; never silently treat them as fully settled.
	BillingIssues []string
	// UpperBoundReason labels a charge that priced receipt tokens the provider
	// did not attribute to a modality at the highest applicable modality price.
	UpperBoundReason    string
	TotalQuota          int64
	PromptTokens        int
	CompletionTokens    int
	CachedPromptTokens  int
	UsedModelRatio      float64
	UsedCompletionRatio float64
}

// Compute calculates the quota required for the provided usage snapshot.
// It mirrors the logic used in controller helper functions so streaming
// billing and final reconciliation share the same pricing semantics.
func Compute(input ComputeInput) ComputeResult {
	result, _ := computeWithEmbeddingTariff(input)
	return result
}

// computeWithEmbeddingTariff returns the quota calculation and its exact
// selected embedding block. Admission uses that same block for its top-up and
// buffer rather than independently resolving a different tariff.
func computeWithEmbeddingTariff(input ComputeInput) (ComputeResult, *adaptor.EmbeddingPricingConfig) {
	usage := input.Usage
	if usage == nil {
		return ComputeResult{}, nil
	}

	if usage.Realtime != nil {
		return computeRealtime(input), nil
	}

	promptTokens := usage.PromptTokens
	completionTokens := usage.CompletionTokens

	pricingAdaptor := input.PricingAdaptor
	resolvedModelCfg, hasResolvedModelCfg := pricing.ResolveModelConfigRatioOnly(input.ModelName, input.ChannelModelConfigs, pricingAdaptor, input.RequestTime)
	if result, applies := computeGenerationQuota(input, resolvedModelCfg); applies {
		return result, nil
	}
	prices := resolveTokenPricing(input, resolvedModelCfg, hasResolvedModelCfg)
	eff := prices.effective
	usedModelRatio := prices.input
	usedCompletionRatio := prices.completion

	cachedPrompt := 0
	cachedPromptRaw := 0
	if usage.PromptTokensDetails != nil {
		cachedPromptRaw = max(usage.PromptTokensDetails.CachedTokens, 0)
	}
	nonCachedPrompt := max(promptTokens, 0)
	nonCachedCompletion := completionTokens
	// A separately charged image render replaces only the measured IMAGE
	// candidate-token portion of the output fee. Keep the raw completion
	// count unchanged in ComputeResult and public provider usage.
	if usage.ImageTokensBilledSeparately > 0 && nonCachedCompletion > 0 {
		nonCachedCompletion -= min(nonCachedCompletion, usage.ImageTokensBilledSeparately)
	}

	normalInputPrice := usedModelRatio * input.GroupRatio
	normalOutputPrice := usedModelRatio * usedCompletionRatio * input.GroupRatio

	cachedInputPrice := normalInputPrice
	if eff.CachedInputRatio < 0 {
		cachedInputPrice = 0
	} else if eff.CachedInputRatio > 0 {
		cachedInputPrice = eff.CachedInputRatio * input.GroupRatio
	}

	write5m := usage.CacheWrite5mTokens
	write1h := usage.CacheWrite1hTokens
	if write5m < 0 {
		write5m = 0
	}
	if write1h < 0 {
		write1h = 0
	}

	// Anthropic-semantics receipts report prompt tokens as uncached input only,
	// with cache reads and writes in separate buckets; those buckets must not be
	// clamped or subtracted from the prompt. The receipt's declared semantics
	// decide, shared with the Claude usage presentation (PromptIncludesCacheBuckets).
	promptExcludesCacheBuckets := !usage.PromptIncludesCacheBuckets(input.ModelName)
	if promptExcludesCacheBuckets {
		cachedPrompt = cachedPromptRaw
	} else {
		cachedPrompt = min(cachedPromptRaw, promptTokens)
		nonCachedPrompt = promptTokens - cachedPrompt
		if write5m+write1h > nonCachedPrompt {
			writeExcess := write5m + write1h - nonCachedPrompt
			if write1h >= writeExcess {
				write1h -= writeExcess
			} else {
				writeExcess -= write1h
				write1h = 0
				if write5m >= writeExcess {
					write5m -= writeExcess
				} else {
					write5m = 0
				}
			}
			nonCachedPrompt = 0
		} else {
			nonCachedPrompt -= write5m + write1h
		}
	}

	write5mPrice := normalInputPrice
	if eff.CacheWrite5mRatio < 0 {
		write5mPrice = 0
	} else if eff.CacheWrite5mRatio > 0 {
		write5mPrice = eff.CacheWrite5mRatio * input.GroupRatio
	}
	// A write in a tier without a published write price stays an unpriced
	// estimate, but never below the publisher's documented generic write rule.
	if multiplier, unpriced := unpricedCacheWriteInputMultiplier(input, resolvedModelCfg); unpriced {
		write5mPrice = max(write5mPrice, normalInputPrice*multiplier)
	}

	write1hPrice := normalInputPrice
	if eff.CacheWrite1hRatio < 0 {
		write1hPrice = 0
	} else if eff.CacheWrite1hRatio > 0 {
		write1hPrice = eff.CacheWrite1hRatio * input.GroupRatio
	}

	promptCost := float64(nonCachedPrompt) * normalInputPrice
	upperBoundReason := ""
	if hasResolvedModelCfg {
		// The applicable tier selects the embedding block (pricing.EffectivePricing.Embedding).
		if multimodalPromptCost, upperBound, ok := computeEmbeddingPromptCost(nonCachedPrompt, usage.PromptTokensDetails,
			eff.Embedding, input.GroupRatio, normalInputPrice, usage.EmbeddingMedia.Modalities()); ok {
			promptCost = multimodalPromptCost
			if upperBound {
				upperBoundReason = EmbeddingUpperBoundReason
			}
		}
	}

	audioSurcharge, audioUnpriced := nativeGoogleAudioSurcharge(usage, resolvedModelCfg, normalInputPrice, cachedInputPrice, cachedPrompt)
	cost := promptCost + audioSurcharge + float64(cachedPrompt)*cachedInputPrice +
		float64(nonCachedCompletion)*normalOutputPrice +
		float64(write5m)*write5mPrice + float64(write1h)*write1hPrice

	totalQuota := int64(math.Ceil(cost)) + usage.ToolsCost
	if (usedModelRatio*input.GroupRatio) != 0 && totalQuota <= 0 {
		totalQuota = 1
	}
	reportedCostFloor := false
	if floor, ok := reportedCostFloorQuota(input); ok && floor > totalQuota {
		totalQuota, reportedCostFloor = floor, true
	}
	// A duration-priced model has no token tariff; its zero ratio is never free.
	var billingIssues []string
	durationOnly := durationPricedTokenReceipt(input, usedModelRatio)
	if durationOnly {
		billingIssues = []string{durationTokenReceiptIssue}
	}

	return ComputeResult{
		ReportedCostFloor: reportedCostFloor,
		// Preserve unsupported provider-priced usage as an auditable estimate.
		// Native HTTP forbids 12h retention and unpriced service tiers at admission,
		// but an unexpected provider receipt must not be settled as Standard.
		UnpricedUsage: audioUnpriced || usage.CacheWrite12hTokens > 0 || durationOnly ||
			hasUnpricedOpenAIReceipt(input, resolvedModelCfg),
		BillingIssues:       billingIssues,
		UpperBoundReason:    upperBoundReason,
		TotalQuota:          totalQuota,
		PromptTokens:        promptTokens,
		CompletionTokens:    completionTokens,
		CachedPromptTokens:  cachedPrompt,
		UsedModelRatio:      usedModelRatio,
		UsedCompletionRatio: usedCompletionRatio,
	}, eff.Embedding
}

// hasModelRatioFlatOverride reports whether overrides contains a true legacy flat model-ratio override.
// Parameters: modelName names the model, overrides contains scalar ratios, and channelConfigs contains modern JSON configs.
// Returns: true when the scalar override should keep precedence over the config's windowed or tiered prices.
func hasModelRatioFlatOverride(modelName string, overrides map[string]float64, channelConfigs map[string]modelcfg.ModelConfigLocal) bool {
	if overrides == nil {
		return false
	}

	override, ok := overrides[modelName]
	if !ok {
		return false
	}
	local, hasConfig := channelConfigs[modelName]
	return !isConfigDerivedScalar(local, hasConfig, local.Ratio, override)
}

// isConfigDerivedScalar reports whether a scalar channel ratio is only the copy
// of a structured config's own base value: the channel ratio maps are derived
// from model_configs, so such a scalar must not suppress the config's schedule.
// Parameters: local is the channel config, hasConfig reports whether it exists,
// configValue is its base ratio or completion ratio, and override is the scalar.
// Returns: true when the config has time windows or tiers and the scalar equals
// its non-zero base value; a differing scalar stays a legacy flat override.
func isConfigDerivedScalar(local modelcfg.ModelConfigLocal, hasConfig bool, configValue, override float64) bool {
	return hasConfig && (len(local.TimeWindows) > 0 || len(local.Tiers) > 0) && configValue != 0 && configValue == override
}

// resolveCompletionRatio returns the effective completion ratio for modelName.
// Parameters: resolvedModelCfg is the already-loaded model config and hasResolvedModelCfg reports whether it exists.
// Returns: the completion ratio after applying channel overrides, config values, and fallback pricing lookup.
func resolveCompletionRatio(
	modelName string,
	resolvedModelCfg adaptor.ModelConfig,
	hasResolvedModelCfg bool,
	channelOverrides map[string]float64,
	channelConfigs map[string]modelcfg.ModelConfigLocal,
	provider adaptor.Adaptor,
	at time.Time,
) float64 {
	if override, ok := channelOverrides[modelName]; ok {
		local, hasConfig := channelConfigs[modelName]
		if !isConfigDerivedScalar(local, hasConfig, local.CompletionRatio, override) {
			return override
		}
	}
	if hasResolvedModelCfg && resolvedModelCfg.CompletionRatio != 0 {
		return resolvedModelCfg.CompletionRatio
	}
	return pricing.ResolveCompletionRatioAt(modelName, nil, channelOverrides, provider, at)
}
