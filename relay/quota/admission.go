package quota

import (
	"math"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// AdmissionOptions names the cache creation buckets permitted by the canonical request.
type AdmissionOptions struct {
	CacheWrite5m, CacheWrite1h, CacheWrite12h bool
	OutputCount                               int
	// IncludeFlatTariff opts a verified paid-write contract into the same
	// conservative quote even when a channel override has no context tiers.
	// Callers retain responsibility for qualifying the provider and model.
	IncludeFlatTariff bool
}

// FlatAdmissionPromptRate returns the conservative group-adjusted input rate
// for an ordinary flat token quote. normal is the already resolved group-adjusted
// normal rate, group scales the cache price, and cfg is the resolved tariff.
// Unknown cache composition cannot make a paid input cheaper to reserve.
// A free input/group and tier contracts retain their existing admission paths.
func FlatAdmissionPromptRate(normal, group float64, cfg adaptor.ModelConfig) float64 {
	if normal <= 0 || group <= 0 || len(cfg.Tiers) != 0 {
		return normal
	}
	return highestAdmissionInputRate(normal, group, cfg.CachedInputRatio)
}

// FlatAdmissionCacheWriteRate returns the group-adjusted input rate a flat quote
// must reserve for a request whose cache controls let the provider bill any part
// of the prompt as a cache write. Parameters: input carries the tariff context,
// rate is the rate of the quote without cache controls, and write5m and write1h
// name the permitted writes. Returns: rate raised to the costliest permitted
// write at standard processing, which callers scale for the requested processing
// like the rest of the quote, or rate itself without a write or for free input.
func FlatAdmissionCacheWriteRate(input ComputeInput, rate float64, write5m, write1h bool) float64 {
	if (!write5m && !write1h) || rate <= 0 || input.GroupRatio <= 0 {
		return rate
	}
	standard := input
	standard.ServiceTier, standard.ResidencyMultiplier = "", 0
	standard.Usage = &relaymodel.Usage{}
	if input.Usage != nil {
		standard.Usage.PromptTokens = input.Usage.PromptTokens
	}
	cfg, known := pricing.ResolveModelConfigRatioOnly(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	effective := resolveTokenPricing(standard, cfg, known).effective
	if write5m {
		rate = highestAdmissionInputRate(rate, input.GroupRatio, effective.CacheWrite5mRatio)
	}
	if write1h {
		rate = highestAdmissionInputRate(rate, input.GroupRatio, effective.CacheWrite1hRatio)
	}
	return rate
}

// highestAdmissionInputRate compares the normal rate with the configured raw
// cache bucket rates after group weighting. Zero inherits normal; a negative
// rate means the cache bucket is free.
func highestAdmissionInputRate(normal, group float64, cacheRates ...float64) float64 {
	highest := normal
	for _, rate := range cacheRates {
		if rate != 0 {
			highest = max(highest, max(rate, 0)*group)
		}
	}
	return highest
}

// EstimateTierAdmission prices the full estimated input once and every possible
// output tier through maxOutputTokens before paid dispatch. Parameters: input
// carries canonical prompt usage and request-time pricing; bufferTokens is the
// existing extra normal-input allowance. Returns: the conservative rounded quote,
// whether a resolved tier or opted-in flat contract applies, and an error for
// invalid arithmetic. Flat channel overrides retain their own tariff; opting in
// never restores provider pricing tiers suppressed by that override.
// Unknown cache composition uses the highest input bucket rate without discounts.
func EstimateTierAdmission(input ComputeInput, maxOutputTokens int, bufferTokens int64, options AdmissionOptions) (int64, bool, error) {
	input = input.withResidency()
	cfg, known := pricing.ResolveModelConfigRatioOnly(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	if !known || (len(cfg.Tiers) == 0 && !options.IncludeFlatTariff) {
		return 0, false, nil
	}
	if input.Usage == nil || input.Usage.PromptTokens < 0 || maxOutputTokens < 0 || bufferTokens < 0 {
		return 0, true, errors.New("invalid tier admission token estimate")
	}
	// An authoritative free group cannot consume quota at any output bound.
	if input.GroupRatio == 0 {
		return 0, true, nil
	}
	if maxOutputTokens == 0 {
		full, _ := pricing.ResolveModelConfig(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
		provider, _ := pricing.ResolveModelMetadata(input.ModelName, input.PricingAdaptor, input.RequestTime)
		// Channel MaxTokens may be a pricing/default estimate, not an enforced
		// upstream limit. A request without max_output_tokens is forwarded
		// unchanged, so its hold must at least cover the published provider
		// output bound as well as any local override. Do not silently price
		// provider-unbounded generation at a smaller channel estimate.
		maxOutputTokens = max(int(full.MaxOutputTokens), int(full.MaxTokens),
			int(provider.MaxOutputTokens), int(provider.MaxTokens))
		if maxOutputTokens <= 0 {
			return 0, true, errors.New("tiered request has no bounded output limit")
		}
	}
	count := options.OutputCount
	if count == 0 {
		count = 1
	}
	if count < 1 || maxOutputTokens > math.MaxInt/count {
		return 0, true, errors.New("tier admission output count exceeds integer range")
	}
	maxOutputTokens *= count
	options.CacheWrite5m = options.CacheWrite5m || input.Usage.CacheWrite5mTokens > 0
	options.CacheWrite1h = options.CacheWrite1h || input.Usage.CacheWrite1hTokens > 0
	options.CacheWrite12h = options.CacheWrite12h || input.Usage.CacheWrite12hTokens > 0
	prompt := promptTokensForTier(input.ModelName, input.Usage)
	counts := []int{0, maxOutputTokens}
	for _, tier := range cfg.Tiers {
		if tier.OutputTokenThreshold > 0 && tier.OutputTokenThreshold <= maxOutputTokens {
			counts = append(counts, tier.OutputTokenThreshold, tier.OutputTokenThreshold-1)
		}
	}
	highest := 0.0
	for _, output := range counts {
		candidate := input
		// The requested speed and location reprice every token, like the requested
		// service tier that input itself carries.
		candidate.Usage = &relaymodel.Usage{PromptTokens: prompt, CompletionTokens: output,
			Speed: input.Usage.Speed, InferenceGeo: input.Usage.InferenceGeo}
		rates := resolveTokenPricing(candidate, cfg, known)
		normal := rates.input * input.GroupRatio
		completion := normal * rates.completion
		cacheRates := []float64{rates.effective.CachedInputRatio}
		if options.CacheWrite5m {
			cacheRates = append(cacheRates, rates.effective.CacheWrite5mRatio)
		}
		if options.CacheWrite1h {
			cacheRates = append(cacheRates, rates.effective.CacheWrite1hRatio)
		}
		inputRate := highestAdmissionInputRate(normal, input.GroupRatio, cacheRates...)
		if options.CacheWrite12h {
			write, _ := cacheWrite12hPrice(rates.effective, normal, input.GroupRatio)
			inputRate = max(inputRate, write)
		}
		for _, rate := range []float64{normal, completion, inputRate} {
			if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
				return 0, true, errors.New("invalid tier admission ratio")
			}
		}
		audioCost := admissionAudioSurcharge(input, textTokenPrices{input: inputRate, cached: inputRate, output: completion, scale: input.GroupRatio * rates.processing}, output)
		cost := float64(prompt)*inputRate + audioCost + float64(output)*completion + float64(bufferTokens)*normal
		if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 || math.Ceil(cost) >= float64(math.MaxInt64) {
			return 0, true, errors.New("tier admission quote exceeds integer range")
		}
		highest = max(highest, cost)
	}
	return int64(math.Ceil(highest)), true, nil
}
