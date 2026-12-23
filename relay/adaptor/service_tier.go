package adaptor

import (
	"math"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
)

// Canonical provider processing tiers. The empty string is the standard tier.
const (
	ServiceTierStandard  = ""
	ServiceTierPriority  = "priority"
	ServiceTierFlex      = "flex"
	ServiceTierUltrafast = "ultrafast"
	// InferenceSpeedFast is the tariff key of a provider's accelerated inference
	// speed. It is separate from ServiceTierPriority because a provider can report
	// a capacity-commitment tier named "priority" that does not change prices.
	InferenceSpeedFast = "speed:fast"
)

// ErrServiceTierUnpriced marks work in a processing tier the model's tariff does
// not price. Admission refuses it; settlement keeps the funded estimate.
var ErrServiceTierUnpriced = errors.New("service tier has no price for this model")

// ServiceTierPricing prices one provider processing tier relative to the
// model's standard tariff. Providers publish such tiers as one factor over every
// token rate, short and long context alike, so the factor multiplies input,
// output, cache reads and cache writes. Per-call tool prices are not affected.
type ServiceTierPricing struct {
	// Multiplier scales every standard token rate. It must be positive.
	Multiplier float64 `json:"multiplier"`
	// CachedInputMultiplier replaces Multiplier for cache reads when a provider
	// rounds that column differently. Zero means Multiplier.
	CachedInputMultiplier float64 `json:"cached_input_multiplier,omitempty"`
	// ContextCachedInputMultiplier replaces CachedInputMultiplier in context
	// tiers when the provider's rounding exception covers only the base context.
	// Zero means CachedInputMultiplier.
	ContextCachedInputMultiplier float64 `json:"context_cached_input_multiplier,omitempty"`
	// ContextTiersUnpriced reports that the provider publishes this processing
	// tier for the base context only. Work it still reports in a context tier is
	// charged at Multiplier as an estimate, never as fully priced usage.
	ContextTiersUnpriced bool `json:"context_tiers_unpriced,omitempty"`
	// ChangesAt (RFC 3339) and ChangedMultiplier announce a published future
	// price: from that instant ChangedMultiplier replaces Multiplier.
	ChangesAt         string  `json:"changes_at,omitempty"`
	ChangedMultiplier float64 `json:"changed_multiplier,omitempty"`
}

// ServiceTierRates is a resolved tier: factors over the standard token rates and
// over the standard cache-read rate.
type ServiceTierRates struct {
	Token, CachedInput float64
	// ContextCachedInput replaces CachedInput in context tiers; zero means
	// CachedInput.
	ContextCachedInput float64
}

// Scale returns r with every factor multiplied by factor, for a surcharge that
// covers the whole token tariff. Parameters: factor is the surcharge.
func (r ServiceTierRates) Scale(factor float64) ServiceTierRates {
	return ServiceTierRates{Token: r.Token * factor, CachedInput: r.CachedInput * factor, ContextCachedInput: r.ContextCachedInput * factor}
}

// StandardServiceTierRates returns the unscaled standard tariff. It takes no
// parameters.
func StandardServiceTierRates() ServiceTierRates { return ServiceTierRates{Token: 1, CachedInput: 1} }

// CanonicalServiceTier maps a requested or reported tier to its billing identity.
// "fast" and "priority" name the same tier, and "default", "standard",
// "standard_only" and absence name the standard one. Parameters: tier is the raw
// value. Returns: the canonical name; an unrecognized value is returned
// lower-cased so it can never be mistaken for the standard tier.
func CanonicalServiceTier(tier string) string {
	switch normalized := strings.ToLower(strings.TrimSpace(tier)); normalized {
	case "", "default", "standard", "standard_only":
		return ServiceTierStandard
	case "fast", "priority":
		return ServiceTierPriority
	default:
		return normalized
	}
}

// ResolveServiceTier returns the factors of tier under tiers at the given time.
// Parameters: tiers is the model's tier tariff, tier the raw requested or
// reported value and at the billing time. Returns: the factors, or
// ErrServiceTierUnpriced for a tier without a usable price.
func ResolveServiceTier(tiers map[string]ServiceTierPricing, tier string, at time.Time) (ServiceTierRates, error) {
	canonical := CanonicalServiceTier(tier)
	if canonical == ServiceTierStandard {
		return StandardServiceTierRates(), nil
	}
	entry, ok := tiers[canonical]
	if !ok {
		return ServiceTierRates{}, errors.Wrapf(ErrServiceTierUnpriced, "tier %q", canonical)
	}
	rates := ServiceTierRates{Token: entry.Multiplier, CachedInput: entry.CachedInputMultiplier, ContextCachedInput: entry.ContextCachedInputMultiplier}
	if entry.ChangesAt != "" {
		changesAt, err := time.Parse(time.RFC3339, entry.ChangesAt)
		if err != nil {
			return ServiceTierRates{}, errors.Wrapf(ErrServiceTierUnpriced, "tier %q has an invalid price change", canonical)
		}
		if !at.Before(changesAt) {
			rates = ServiceTierRates{Token: entry.ChangedMultiplier}
		}
	}
	if rates.CachedInput == 0 {
		rates.CachedInput = rates.Token
	}
	contextCached := rates.ContextCachedInput
	if contextCached == 0 {
		contextCached = rates.CachedInput
	}
	for _, factor := range []float64{rates.Token, rates.CachedInput, contextCached} {
		if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
			return ServiceTierRates{}, errors.Wrapf(ErrServiceTierUnpriced, "tier %q has no positive price", canonical)
		}
	}
	return rates, nil
}

// HighestServiceTier returns the costliest rates among tiers and the standard
// tariff, used when a receipt's actual tier is unknown. Parameters: tiers is the
// model's tier tariff and at the billing time. Returns: the factors, never below
// standard.
func HighestServiceTier(tiers map[string]ServiceTierPricing, at time.Time) ServiceTierRates {
	highest := StandardServiceTierRates()
	for name := range tiers {
		if name == InferenceSpeedFast {
			continue
		}
		if rates, err := ResolveServiceTier(tiers, name, at); err == nil {
			highest.Token = max(highest.Token, rates.Token)
			highest.CachedInput = max(highest.CachedInput, rates.CachedInput, rates.ContextCachedInput)
		}
	}
	return highest
}

// Apply returns cfg with every token rate, in all context tiers, scaled by r.
// Unset rates stay unset so their documented fallbacks keep applying to the
// scaled input rate. Parameters: cfg is the standard tariff. Returns: a copy
// that shares no mutable tier storage with cfg.
func (r ServiceTierRates) Apply(cfg ModelConfig) ModelConfig {
	contextCached := r.ContextCachedInput
	if contextCached == 0 {
		contextCached = r.CachedInput
	}
	if r.Token == 1 && r.CachedInput == 1 && contextCached == 1 {
		return cfg
	}
	cached := func(cachedRatio, inputRatio float64) float64 {
		if cachedRatio == 0 && r.CachedInput != r.Token {
			// An omitted cache-read rate means the input rate; keep the distinct
			// cache factor by stating it explicitly.
			return inputRatio * r.CachedInput
		}
		return cachedRatio * r.CachedInput
	}
	cfg.CachedInputRatio = cached(cfg.CachedInputRatio, cfg.Ratio)
	cfg.Ratio *= r.Token
	cfg.CacheWrite5mRatio *= r.Token
	cfg.CacheWrite1hRatio *= r.Token
	cfg.CacheWrite12hRatio *= r.Token
	tiers := make([]ModelRatioTier, len(cfg.Tiers))
	for i, tier := range cfg.Tiers {
		if tier.CachedInputRatio != 0 {
			tier.CachedInputRatio *= contextCached
		}
		tier.Ratio *= r.Token
		tier.CacheWrite5mRatio *= r.Token
		tier.CacheWrite1hRatio *= r.Token
		tier.CacheWrite12hRatio *= r.Token
		tiers[i] = tier
	}
	if len(tiers) > 0 {
		cfg.Tiers = tiers
	}
	return cfg
}
