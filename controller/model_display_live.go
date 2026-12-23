package controller

import (
	"math"
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/quota"
)

// applyLiveDisplayPrices publishes the native text schedule with provenance
// rather than substituting generic REST defaults. Parameters: actual is the
// mapped model, override its channel entry, at the time of a real quote or
// nil for a preview, view the selected preview overlay, and out the tariff
// display being updated. Returns: none; unpriceable previews are marked.
func (dc modelDisplayContext) applyLiveDisplayPrices(actual string, override *model.ModelConfigLocal, at *time.Time, view modelDisplayView, out *ModelDisplayTariff) {
	var configs map[string]model.ModelConfigLocal
	if override != nil {
		configs = map[string]model.ModelConfigLocal{actual: *override}
	}
	prices, err := quota.ResolveLiveDisplaySchedule(actual, configs, dc.adaptor, at, view.overlay, view.mergesChannel())
	if err != nil {
		markLivePricingUnavailable(out)
		return
	}
	input, output, basis := prices.TextPrices(0, 0)
	if math.IsInf(output, 0) || math.IsNaN(output) {
		markLivePricingUnavailable(out)
		return
	}
	out.LivePricingUnavailable = false
	out.InputPrice, out.OutputPrice = dc.convert(input), dc.convert(output)
	out.CachedInputPrice = out.InputPrice
	out.CacheWrite5mPrice, out.CacheWrite1hPrice, out.CacheWrite12hPrice = 0, 0, 0
	out.TextOutputUpperBoundBasis = basis
	out.Tiers = nil
	for _, tier := range prices.Authored.Tiers {
		input, output, basis = prices.TextPrices(tier.InputTokenThreshold, tier.OutputTokenThreshold)
		if math.IsInf(output, 0) || math.IsNaN(output) {
			markLivePricingUnavailable(out)
			return
		}
		out.Tiers = append(out.Tiers, ModelDisplayTier{
			InputPrice: dc.convert(input), OutputPrice: dc.convert(output), CachedInputPrice: dc.convert(input),
			InputTokenThreshold: tier.InputTokenThreshold, OutputTokenThreshold: tier.OutputTokenThreshold,
			TextOutputUpperBoundBasis: basis,
		})
	}
}

// markLivePricingUnavailable hides misleading numerical text prices for an
// unsupported preview. Parameters: out is its tariff display. Returns: none.
func markLivePricingUnavailable(out *ModelDisplayTariff) {
	out.InputPrice, out.OutputPrice, out.CachedInputPrice = 0, 0, 0
	out.CacheWrite5mPrice, out.CacheWrite1hPrice, out.CacheWrite12hPrice = 0, 0, 0
	out.TextOutputUpperBoundBasis, out.Tiers = "", nil
	out.LivePricingUnavailable = true
}
