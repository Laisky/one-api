package quota

import (
	"github.com/Laisky/one-api/relay/pricing"
)

// ProcessingAdmissionFactor returns the factor by which a standard-tariff quote
// must be scaled to cover the processing the request asks for: its service tier,
// inference speed, inference location and the channel's residency surcharge.
// Admission paths that quote from scalar ratios instead of the full tariff
// multiply their quote by it and round up. Parameters: input is the admission
// input whose Usage carries the requested speed and location. Returns: the
// highest applicable token factor; a requested discount is kept only when every
// token category receives it.
func ProcessingAdmissionFactor(input ComputeInput) float64 {
	cfg, _ := pricing.ResolveModelConfigRatioOnly(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	// An unpriced modifier yields the costliest known factors, so admission
	// reserves at least what settlement can charge.
	rates, _ := resolveProcessingRates(input, cfg)
	return max(rates.Token, rates.CachedInput) * usableResidency(input.ResidencyMultiplier)
}
