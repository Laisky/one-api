package quota

import (
	"math"
	"strings"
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
	// ServiceTier is the processing tier to price when Usage reports none:
	// the requested tier at admission, or a session's tier at settlement.
	ServiceTier string
	// ResidencyMultiplier scales every price for a regional processing surcharge
	// the channel or request selects. Zero means no surcharge.
	ResidencyMultiplier float64
	// ModelResidency returns the surcharge factor of another model that a receipt
	// names, such as a session's transcription model. Nil applies
	// ResidencyMultiplier to every receipt.
	ModelResidency func(modelName string) float64
	// RequestAudio is the audio the request exchanged. Receipt tokens without a
	// modality can then be audio and pay its price.
	RequestAudio relaymodel.RequestAudio

	// residency is the surcharge already folded into GroupRatio, zero before
	// withResidency, and configuredGroup is the group ratio without it.
	residency, configuredGroup float64
	// part marks one receipt of a request. The provider-reported cost then bounds the
	// sum of all receipts, not each of them.
	part bool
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
	// FallbackPriced reports a Realtime receipt without a price of its own that was
	// charged at the rates of the session's model. Admission treats such usage as
	// unpriced; settlement charges it.
	FallbackPriced bool
	// BillingIssues marks unresolved Realtime receipts; never silently treat them as fully settled.
	BillingIssues []string
	// UpperBoundReason labels a charge that priced receipt tokens the provider
	// did not attribute to a modality at the highest applicable modality price, or
	// a processing tier at a price the provider does not confirm.
	UpperBoundReason string
	// ServedModel is the model named in the provider's answer whose price was charged
	// instead of the requested model's, empty otherwise.
	ServedModel string
	// ServiceTier is the processing tier whose price was charged, empty for the
	// standard one; ProcessingMultiplier is the factor that tier, inference speed
	// and location applied to the standard token rates.
	ServiceTier          string
	ProcessingMultiplier float64
	TotalQuota           int64
	PromptTokens         int
	CompletionTokens     int
	CachedPromptTokens   int
	UsedModelRatio       float64
	UsedCompletionRatio  float64
}

// Compute calculates the quota required for the provided usage snapshot.
// It mirrors the logic used in controller helper functions so streaming
// billing and final reconciliation share the same pricing semantics.
func Compute(input ComputeInput) ComputeResult {
	input.ModelName = pricing.TariffModelName(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor)
	nested := input.residency != 0
	input = input.withResidency()
	result, ok := computeUsageReceipts(input)
	if !ok {
		result, _ = computeWithEmbeddingTariff(input)
		result = input.priceAnsweringModels(result)
	}
	if nested {
		return result
	}
	return input.surcharged(result)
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
	if usage.PromptTokensDetails != nil {
		cachedPrompt = max(usage.PromptTokensDetails.CachedTokens, 0)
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

	write5m := max(usage.CacheWrite5mTokens, 0)
	write1h := max(usage.CacheWrite1hTokens, 0)
	write12h := max(usage.CacheWrite12hTokens, 0)

	write5mPrice := normalInputPrice
	if eff.CacheWrite5mRatio < 0 {
		write5mPrice = 0
	} else if eff.CacheWrite5mRatio > 0 {
		write5mPrice = eff.CacheWrite5mRatio * input.GroupRatio
	}

	write1hPrice := normalInputPrice
	if eff.CacheWrite1hRatio < 0 {
		write1hPrice = 0
	} else if eff.CacheWrite1hRatio > 0 {
		write1hPrice = eff.CacheWrite1hRatio * input.GroupRatio
	}

	write12hPrice, write12hUnpriced := cacheWrite12hPrice(eff, normalInputPrice, input.GroupRatio)

	// Anthropic-semantics receipts report prompt tokens as uncached input only,
	// with cache reads and writes in separate buckets; those buckets must not be
	// clamped or subtracted from the prompt. The receipt's declared semantics
	// decide, shared with the Claude usage presentation (PromptIncludesCacheBuckets).
	upperBoundReason := ""
	promptExcludesCacheBuckets := !usage.PromptIncludesCacheBuckets(input.ModelName)
	if !promptExcludesCacheBuckets {
		var contradictory bool
		nonCachedPrompt, contradictory = fitCacheBuckets(promptTokens, cacheBucket{&write12h, write12hPrice},
			cacheBucket{&write1h, write1hPrice}, cacheBucket{&write5m, write5mPrice}, cacheBucket{&cachedPrompt, cachedInputPrice})
		if contradictory && normalInputPrice > 0 {
			upperBoundReason = ContradictoryCacheBucketsReason
		}
	}

	promptCost := float64(nonCachedPrompt) * normalInputPrice
	embeddingPriced := false
	if hasResolvedModelCfg {
		// The applicable tier selects the embedding block (pricing.EffectivePricing.Embedding).
		// The block's own prices are standard ones, unlike the scaled token rates.
		if multimodalPromptCost, upperBound, ok := computeEmbeddingPromptCost(nonCachedPrompt, usage.PromptTokensDetails,
			eff.Embedding, input.GroupRatio*prices.processing, normalInputPrice, usage.EmbeddingMedia.Modalities()); ok {
			promptCost, embeddingPriced = multimodalPromptCost, true
			if upperBound {
				upperBoundReason = EmbeddingUpperBoundReason
			}
		}
	}

	if upperBoundReason == "" && normalInputPrice > 0 && serviceTierUnconfirmed(input, resolvedModelCfg) {
		upperBoundReason = serviceTierUpperBoundReason
	}

	pricedPrompt := max(promptTokens, 0)
	if promptExcludesCacheBuckets {
		pricedPrompt += cachedPrompt
	}
	audioSurcharge, audioReason := audioTokenSurcharge(input,
		textTokenPrices{input: normalInputPrice, cached: cachedInputPrice, output: normalOutputPrice, scale: input.GroupRatio * prices.processing},
		pricedPrompt, cachedPrompt, embeddingPriced || eff.Embedding != nil)
	if audioReason != "" {
		upperBoundReason = strings.TrimPrefix(upperBoundReason+";"+audioReason, ";")
	}
	cost := promptCost + audioSurcharge + float64(cachedPrompt)*cachedInputPrice +
		float64(nonCachedCompletion)*normalOutputPrice +
		float64(write5m)*write5mPrice + float64(write1h)*write1hPrice + float64(write12h)*write12hPrice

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
		// Admission forbids 12h retention and service tiers without a price, but
		// an unexpected provider receipt must not be settled as Standard.
		UnpricedUsage: (write12h > 0 && write12hUnpriced) || durationOnly ||
			hasUnpricedOpenAIReceipt(input, resolvedModelCfg) || hasUnpricedProcessing(input, resolvedModelCfg),
		BillingIssues:       billingIssues,
		UpperBoundReason:    upperBoundReason,
		TotalQuota:          totalQuota,
		PromptTokens:        promptTokens,
		CompletionTokens:    completionTokens,
		CachedPromptTokens:  cachedPrompt,
		UsedModelRatio:      usedModelRatio,
		UsedCompletionRatio: usedCompletionRatio,
		ServiceTier:         prices.serviceTier, ProcessingMultiplier: prices.processing,
	}, eff.Embedding
}

// unpricedCacheWrite12hInputMultiplier estimates a 12-hour cache write of a model
// without a published price at OpenAI's documented generic rule, 2.5 times the
// uncached input rate.
const unpricedCacheWrite12hInputMultiplier = 2.5

// cacheWrite12hPrice returns the group-adjusted price per token of a 12-hour
// cache write. Parameters: eff is the selected tariff, normalInput the
// group-adjusted input price and group the group ratio. Returns: the price and
// whether it is only an estimate because the tariff states none.
func cacheWrite12hPrice(eff pricing.EffectivePricing, normalInput, group float64) (float64, bool) {
	switch {
	case eff.CacheWrite12hRatio < 0:
		return 0, false
	case eff.CacheWrite12hRatio > 0:
		return eff.CacheWrite12hRatio * group, false
	default:
		return normalInput * unpricedCacheWrite12hInputMultiplier, true
	}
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
