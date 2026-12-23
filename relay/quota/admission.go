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
	permitted := AdmissionOptions{CacheWrite5m: write5m, CacheWrite1h: write1h}
	return highestAdmissionInputRate(rate, input.GroupRatio, permitted.writeRatios(effective)...)
}

// writeRatios returns the raw ratios of the permitted 5-minute and 1-hour cache
// writes. Parameters: eff is the selected tariff.
func (options AdmissionOptions) writeRatios(eff pricing.EffectivePricing) []float64 {
	var ratios []float64
	if options.CacheWrite5m {
		ratios = append(ratios, eff.CacheWrite5mRatio)
	}
	if options.CacheWrite1h {
		ratios = append(ratios, eff.CacheWrite1hRatio)
	}
	return ratios
}

// highestAdmissionInputRate compares the normal rate with the configured raw
// cache bucket ratios after group weighting (see bucketPrice).
func highestAdmissionInputRate(normal, group float64, cacheRatios ...float64) float64 {
	highest := normal
	for _, ratio := range cacheRatios {
		highest = max(highest, bucketPrice(ratio, group, normal))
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
	maxOutputTokens, err := AdmittedOutputTokens(input, maxOutputTokens, options.OutputCount)
	if err != nil {
		return 0, true, errors.WithStack(err)
	}
	options.CacheWrite5m = options.CacheWrite5m || input.Usage.CacheWrite5mTokens > 0
	options.CacheWrite1h = options.CacheWrite1h || input.Usage.CacheWrite1hTokens > 0
	options.CacheWrite12h = options.CacheWrite12h || input.Usage.CacheWrite12hTokens > 0
	outputs := []int{0, maxOutputTokens}
	for _, tier := range cfg.Tiers {
		if tier.OutputTokenThreshold > 0 && tier.OutputTokenThreshold <= maxOutputTokens {
			outputs = append(outputs, tier.OutputTokenThreshold, tier.OutputTokenThreshold-1)
		}
	}
	highest := 0.0
	for _, output := range outputs {
		cost, err := admissionCost(input, cfg, output, bufferTokens, options)
		if err != nil {
			return 0, true, errors.WithStack(err)
		}
		highest = max(highest, cost)
	}
	return int64(math.Ceil(highest)), true, nil
}

// AdmittedOutputTokens bounds the output of a whole request. Parameters: input
// identifies the model, limit is the request's own limit per answer (0 for none)
// and count its number of answers (0 for one). Returns: the bound, or an error when
// nothing bounds the output or the product overflows. Channel MaxTokens may be a
// pricing estimate, not an enforced upstream limit, so a request without a limit
// covers the provider's published output bound as well as a local override.
func AdmittedOutputTokens(input ComputeInput, limit, count int) (int, error) {
	if limit == 0 {
		full, _ := pricing.ResolveModelConfig(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
		provider, _ := pricing.ResolveModelMetadata(input.ModelName, input.PricingAdaptor, input.RequestTime)
		limit = max(int(full.MaxOutputTokens), int(full.MaxTokens), int(provider.MaxOutputTokens), int(provider.MaxTokens))
		if limit <= 0 {
			return 0, errors.New("tiered request has no bounded output limit")
		}
	}
	if count == 0 {
		count = 1
	}
	if count < 1 || limit > math.MaxInt/count {
		return 0, errors.New("tier admission output count exceeds integer range")
	}
	return limit * count, nil
}

// admissionCost prices an estimate with one possible output length. Parameters:
// input carries the prompt estimate, cfg is the resolved tariff, output the output
// tokens, bufferTokens extra ordinary input and options the permitted cache writes.
// Returns: the unrounded quota, or an error for invalid arithmetic.
func admissionCost(input ComputeInput, cfg adaptor.ModelConfig, output int, bufferTokens int64, options AdmissionOptions) (float64, error) {
	prompt := input.Usage.PromptTokensWithCache(input.ModelName)
	candidate := input
	// The requested speed and location reprice every token, like the requested
	// service tier that input itself carries.
	candidate.Usage = &relaymodel.Usage{PromptTokens: prompt, CompletionTokens: output,
		Speed: input.Usage.Speed, InferenceGeo: input.Usage.InferenceGeo}
	rates := resolveTokenPricing(candidate, cfg, true)
	normal := rates.input * input.GroupRatio
	completion := normal * rates.completion
	inputRate := highestAdmissionInputRate(normal, input.GroupRatio, append(options.writeRatios(rates.effective), rates.effective.CachedInputRatio)...)
	if options.CacheWrite12h {
		inputRate = max(inputRate, cacheWrite12hPrice(rates.effective, normal, input.GroupRatio))
	}
	for _, rate := range []float64{normal, completion, inputRate} {
		if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
			return 0, errors.New("invalid tier admission ratio")
		}
	}
	audioCost := admissionAudioSurcharge(input, textTokenPrices{input: inputRate, cached: inputRate, output: completion, scale: input.GroupRatio * rates.processing}, output)
	cost := float64(prompt)*inputRate + audioCost + float64(output)*completion + float64(bufferTokens)*normal
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 || math.Ceil(cost) >= float64(math.MaxInt64) {
		return 0, errors.New("tier admission quote exceeds integer range")
	}
	return cost, nil
}
