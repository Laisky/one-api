package controller

import (
	"cmp"
	"maps"
	"slices"
	"time"

	adaptorpkg "github.com/Laisky/one-api/relay/adaptor"
)

// ServiceTierDisplay is the price list of one provider processing tier, such as
// faster or deferred processing. Prices are USD per million tokens and already
// include the tier's multiplier, so they are what billing charges now.
type ServiceTierDisplay struct {
	Tier               string             `json:"tier"`                            // Canonical tier name; "speed:fast" is an inference speed
	Multiplier         float64            `json:"multiplier"`                      // Factor over the standard token prices in effect now
	InputPrice         float64            `json:"input_price"`                     // Price per 1M input tokens
	CachedInputPrice   float64            `json:"cached_input_price"`              // Price per 1M cached input tokens
	CacheWrite5mPrice  float64            `json:"cache_write_5m_price,omitempty"`  // Price per 1M tokens for 5-minute cache write
	CacheWrite1hPrice  float64            `json:"cache_write_1h_price,omitempty"`  // Price per 1M tokens for 1-hour cache write
	CacheWrite12hPrice float64            `json:"cache_write_12h_price,omitempty"` // Price per 1M tokens for 12-hour cache write
	OutputPrice        float64            `json:"output_price"`                    // Price per 1M output tokens
	Tiers              []ModelDisplayTier `json:"tiers,omitempty"`                 // Volume tiers of this processing tier
	// ContextTiersUnpriced reports that the provider publishes no price for this
	// processing tier above the first volume threshold; those rows are estimates.
	ContextTiersUnpriced bool `json:"context_tiers_unpriced,omitempty"`
	// ChangesAt (RFC 3339) and ChangedMultiplier announce a published future price.
	ChangesAt         string  `json:"changes_at,omitempty"`
	ChangedMultiplier float64 `json:"changed_multiplier,omitempty"`
}

// buildServiceTierDisplays prices every processing tier of a token tariff with
// billing's own scaling (adaptor.ServiceTierRates.Apply). Parameters: standard is
// the resolved standard tariff in billing order, now the display time and
// convertRatioToPrice converts ratios to USD per million tokens. Returns: the
// tiers sorted by descending multiplier, without tiers billing could not price.
func buildServiceTierDisplays(standard adaptorpkg.ModelConfig, now time.Time, convertRatioToPrice func(float64) float64) []ServiceTierDisplay {
	if standard.Ratio <= 0 || len(standard.ServiceTiers) == 0 {
		return nil
	}
	displays := make([]ServiceTierDisplay, 0, len(standard.ServiceTiers))
	for name, pricing := range standard.ServiceTiers {
		rates, err := adaptorpkg.ResolveServiceTier(standard.ServiceTiers, name, now)
		if err != nil {
			continue // billing refuses requests for this tier, so no price applies
		}
		scaled := rates.Apply(standard)
		input := convertRatioToPrice(scaled.Ratio)
		display := ServiceTierDisplay{
			Tier: name, Multiplier: rates.Token, InputPrice: input, CachedInputPrice: input,
			CacheWrite5mPrice:  convertRatioToPrice(scaled.CacheWrite5mRatio),
			CacheWrite1hPrice:  convertRatioToPrice(scaled.CacheWrite1hRatio),
			CacheWrite12hPrice: convertRatioToPrice(scaled.CacheWrite12hRatio),
			OutputPrice:        input * scaled.CompletionRatio,
			Tiers:              buildDisplayTiers(scaled, convertRatioToPrice),
			// The note only matters for a tariff that has context tiers.
			ContextTiersUnpriced: pricing.ContextTiersUnpriced && len(scaled.Tiers) > 0,
		}
		if scaled.CachedInputRatio != 0 {
			display.CachedInputPrice = convertRatioToPrice(scaled.CachedInputRatio)
		}
		if change, err := time.Parse(time.RFC3339, pricing.ChangesAt); err == nil && now.Before(change) {
			display.ChangesAt, display.ChangedMultiplier = pricing.ChangesAt, pricing.ChangedMultiplier
		}
		displays = append(displays, display)
	}
	slices.SortFunc(displays, func(a, b ServiceTierDisplay) int {
		return cmp.Or(cmp.Compare(b.Multiplier, a.Multiplier), cmp.Compare(a.Tier, b.Tier))
	})
	return displays
}

// displayGeoMultipliers returns the location factors a caller can select per
// request, for display beside prices that do not include them. Parameters: cfg is
// the resolved token tariff. Returns: a copy, or nil when none is published.
func displayGeoMultipliers(cfg adaptorpkg.ModelConfig) map[string]float64 {
	if len(cfg.GeoMultipliers) == 0 {
		return nil
	}
	return maps.Clone(cfg.GeoMultipliers)
}
