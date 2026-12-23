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
	cfg, known := pricing.ResolveModelConfigRatioOnly(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	if result, applies := computeGenerationQuota(input, cfg); applies {
		return result, nil
	}
	prices := resolveTokenPricing(input, cfg, known)
	eff := prices.effective
	normalInputPrice := prices.input * input.GroupRatio
	normalOutputPrice := prices.input * prices.completion * input.GroupRatio
	cachedInputPrice := bucketPrice(eff.CachedInputRatio, input.GroupRatio, normalInputPrice)
	write5mPrice := bucketPrice(eff.CacheWrite5mRatio, input.GroupRatio, normalInputPrice)
	write1hPrice := bucketPrice(eff.CacheWrite1hRatio, input.GroupRatio, normalInputPrice)
	write12hPrice := cacheWrite12hPrice(eff, normalInputPrice, input.GroupRatio)

	promptTokens := max(usage.PromptTokens, 0)
	cachedPrompt := 0
	if usage.PromptTokensDetails != nil {
		cachedPrompt = max(usage.PromptTokensDetails.CachedTokens, 0)
	}
	result := ComputeResult{
		PromptTokens:         usage.PromptTokens,
		CompletionTokens:     usage.CompletionTokens,
		CachedPromptTokens:   cachedPrompt,
		UsedModelRatio:       prices.input,
		UsedCompletionRatio:  prices.completion,
		ServiceTier:          prices.serviceTier,
		ProcessingMultiplier: prices.processing,
	}
	write5m, write1h, write12h := max(usage.CacheWrite5mTokens, 0), max(usage.CacheWrite1hTokens, 0), max(usage.CacheWrite12hTokens, 0)

	// Anthropic-semantics receipts report prompt tokens as uncached input only,
	// with cache reads and writes in separate buckets; those buckets must not be
	// clamped or subtracted from the prompt. The receipt's declared semantics
	// decide, shared with the Claude usage presentation (PromptIncludesCacheBuckets).
	uncachedPrompt, pricedPrompt := promptTokens, promptTokens+cachedPrompt
	if usage.PromptIncludesCacheBuckets(input.ModelName) {
		var contradictory bool
		uncachedPrompt, contradictory = fitCacheBuckets(promptTokens, cacheBucket{&write12h, write12hPrice},
			cacheBucket{&write1h, write1hPrice}, cacheBucket{&write5m, write5mPrice}, cacheBucket{&cachedPrompt, cachedInputPrice})
		if contradictory && normalInputPrice > 0 {
			result.UpperBoundReason = ContradictoryCacheBucketsReason
		}
		pricedPrompt, result.CachedPromptTokens = promptTokens, cachedPrompt
	}

	promptCost := float64(uncachedPrompt) * normalInputPrice
	// The applicable tier selects the embedding block (pricing.EffectivePricing.Embedding).
	// The block's own prices are standard ones, unlike the scaled token rates.
	if embeddingCost, upperBound, ok := computeEmbeddingPromptCost(uncachedPrompt, usage.PromptTokensDetails,
		eff.Embedding, input.GroupRatio*prices.processing, normalInputPrice, usage.EmbeddingMedia.Modalities()); ok {
		promptCost = embeddingCost
		if upperBound {
			result.UpperBoundReason = EmbeddingUpperBoundReason
		}
	}
	if result.UpperBoundReason == "" && normalInputPrice > 0 && serviceTierUnconfirmed(input, cfg) {
		result.UpperBoundReason = serviceTierUpperBoundReason
	}
	audioSurcharge, audioReason := audioTokenSurcharge(input,
		textTokenPrices{input: normalInputPrice, cached: cachedInputPrice, output: normalOutputPrice, scale: input.GroupRatio * prices.processing},
		pricedPrompt, cachedPrompt, eff.Embedding != nil)
	if audioReason != "" {
		result.UpperBoundReason = joinReasons(result.UpperBoundReason, audioReason)
	}

	// A separately charged image render replaces only the measured IMAGE
	// candidate-token portion of the output fee. The reported completion count
	// stays unchanged.
	billedCompletion := usage.CompletionTokens
	if usage.ImageTokensBilledSeparately > 0 && billedCompletion > 0 {
		billedCompletion -= min(billedCompletion, usage.ImageTokensBilledSeparately)
	}
	cost := promptCost + audioSurcharge + float64(cachedPrompt)*cachedInputPrice +
		float64(billedCompletion)*normalOutputPrice +
		float64(write5m)*write5mPrice + float64(write1h)*write1hPrice + float64(write12h)*write12hPrice
	result.TotalQuota = int64(math.Ceil(cost)) + usage.ToolsCost
	if normalInputPrice != 0 && result.TotalQuota <= 0 {
		result.TotalQuota = 1
	}
	if floor, ok := reportedCostFloorQuota(input); ok && floor > result.TotalQuota {
		result.TotalQuota, result.ReportedCostFloor = floor, true
	}

	// Preserve unsupported provider-priced usage as an auditable estimate.
	// Admission forbids 12h retention and service tiers without a price, but
	// an unexpected provider receipt must not be settled as Standard.
	result.UnpricedUsage = (write12h > 0 && eff.CacheWrite12hRatio == 0) ||
		hasUnpricedOpenAIReceipt(input, cfg) || hasUnpricedProcessing(input, cfg)
	if durationPricedTokenReceipt(input, prices.input) {
		// A duration-priced model has no token tariff; its zero ratio is never free.
		result.UnpricedUsage, result.BillingIssues = true, []string{durationTokenReceiptIssue}
	}
	return result, eff.Embedding
}

// bucketPrice returns the price of one token of a cache bucket. Parameters: ratio
// is the bucket's stated ratio, group the group ratio and normal the price of a
// fresh input token, which applies when no ratio is stated. A negative ratio
// states that the bucket is free.
func bucketPrice(ratio, group, normal float64) float64 {
	if ratio == 0 {
		return normal
	}
	return max(ratio, 0) * group
}

// unpricedCacheWrite12hInputMultiplier estimates a 12-hour cache write of a model
// without a published price at OpenAI's documented generic rule, 2.5 times the
// uncached input rate.
const unpricedCacheWrite12hInputMultiplier = 2.5

// cacheWrite12hPrice returns the group-adjusted price per token of a 12-hour
// cache write, an estimate when the tariff states none. Parameters: eff is the
// selected tariff, normalInput the group-adjusted input price and group the
// group ratio.
func cacheWrite12hPrice(eff pricing.EffectivePricing, normalInput, group float64) float64 {
	return bucketPrice(eff.CacheWrite12hRatio, group, normalInput*unpricedCacheWrite12hInputMultiplier)
}

// flatRatioOverride reports whether the channel sets a legacy flat input ratio
// for a model, which keeps precedence over the windowed or tiered prices of its
// structured config. Parameters: modelName is the billed model.
func (input ComputeInput) flatRatioOverride(modelName string) bool {
	override, ok := input.ChannelModelRatio[modelName]
	local, configured := input.ChannelModelConfigs[modelName]
	return ok && !isConfigDerivedScalar(local, configured, local.Ratio, override)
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

// resolveCompletionRatio returns the completion ratio of the billed model: a flat
// channel override, the resolved config's value, or the fallback pricing lookup.
// Parameters: input is the settlement input and cfg the resolved configuration,
// zero when no layer lists the model.
func resolveCompletionRatio(input ComputeInput, cfg adaptor.ModelConfig) float64 {
	if override, ok := input.ChannelCompletionRatio[input.ModelName]; ok {
		local, configured := input.ChannelModelConfigs[input.ModelName]
		if !isConfigDerivedScalar(local, configured, local.CompletionRatio, override) {
			return override
		}
	}
	if cfg.CompletionRatio != 0 {
		return cfg.CompletionRatio
	}
	return pricing.ResolveCompletionRatioAt(input.ModelName, nil, input.ChannelCompletionRatio, input.PricingAdaptor, input.RequestTime)
}
