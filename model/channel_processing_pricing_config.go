package model

import (
	"math"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
)

// maxServiceTiersLocal and maxServiceTierNameLength bound operator-authored
// processing-tier maps.
const (
	maxServiceTiersLocal     = 16
	maxServiceTierNameLength = 64
)

// ServiceTierPricingLocal mirrors adaptor.ServiceTierPricing for channel JSON
// persistence: one provider processing tier priced as a multiple of the entry's
// standard token prices.
type ServiceTierPricingLocal struct {
	// Multiplier scales every standard token price. It must be positive.
	Multiplier float64 `json:"multiplier"`
	// CachedInputMultiplier replaces Multiplier for cache reads; zero means Multiplier.
	CachedInputMultiplier float64 `json:"cached_input_multiplier,omitempty"`
	// ContextCachedInputMultiplier replaces CachedInputMultiplier in context
	// tiers; zero means CachedInputMultiplier.
	ContextCachedInputMultiplier float64 `json:"context_cached_input_multiplier,omitempty"`
	// ContextTiersUnpriced marks a tier whose context-tier price is an estimate.
	ContextTiersUnpriced bool `json:"context_tiers_unpriced,omitempty"`
	// ChangesAt (RFC 3339) and ChangedMultiplier schedule a price change.
	ChangesAt         string  `json:"changes_at,omitempty"`
	ChangedMultiplier float64 `json:"changed_multiplier,omitempty"`
}

// normalizeServiceTierNameLocal returns the billing identity of a processing
// tier: lower case, with "fast" and "priority" naming one tier. It must agree
// with adaptor.CanonicalServiceTier. Parameters: name is the operator's key.
// Returns: the canonical key, or an error for a name that cannot carry its own
// price, such as the standard tier.
func normalizeServiceTierNameLocal(name string) (string, error) {
	canonical := strings.ToLower(strings.TrimSpace(name))
	switch canonical {
	case "":
		return "", errors.New("service tier name cannot be empty")
	case "default", "standard", "standard_only":
		return "", errors.Errorf("service tier %q is the standard price; set the entry's own ratios instead", canonical)
	case "auto":
		return "", errors.New("service tier \"auto\" is a request value, not a priced tier")
	case "fast":
		canonical = "priority"
	}
	if len(canonical) > maxServiceTierNameLength {
		return "", errors.Errorf("service tier name exceeds %d characters", maxServiceTierNameLength)
	}
	return canonical, nil
}

// validateServiceTierPricingLocal checks one tier's prices. Parameters: name is
// the tier for messages and tier its pricing. Returns: an error unless every
// stated multiplier is finite and positive and a scheduled change is complete.
func validateServiceTierPricingLocal(name string, tier ServiceTierPricingLocal) error {
	positive := func(value float64) bool { return value > 0 && !math.IsInf(value, 0) }
	if !positive(tier.Multiplier) {
		return errors.Errorf("service tier %q multiplier must be a positive number", name)
	}
	for _, optional := range []struct {
		field string
		value float64
	}{
		{"cached_input_multiplier", tier.CachedInputMultiplier},
		{"context_cached_input_multiplier", tier.ContextCachedInputMultiplier},
		{"changed_multiplier", tier.ChangedMultiplier},
	} {
		if optional.value != 0 && !positive(optional.value) {
			return errors.Errorf("service tier %q %s must be a positive number", name, optional.field)
		}
	}
	if (tier.ChangesAt != "") != (tier.ChangedMultiplier != 0) {
		return errors.Errorf("service tier %q needs both changes_at and changed_multiplier for a price change", name)
	}
	if tier.ChangesAt != "" {
		if _, err := time.Parse(time.RFC3339, tier.ChangesAt); err != nil {
			return errors.Wrapf(err, "service tier %q changes_at must be an RFC 3339 time", name)
		}
	}
	return nil
}

// normalizeServiceTiersLocal validates a processing-tier map and canonicalizes
// its names. Parameters: tiers is the operator's map. Returns: a new map, nil
// when tiers is empty, or an error for an invalid or repeated tier.
func normalizeServiceTiersLocal(tiers map[string]ServiceTierPricingLocal) (map[string]ServiceTierPricingLocal, error) {
	if len(tiers) == 0 {
		return nil, nil
	}
	if len(tiers) > maxServiceTiersLocal {
		return nil, errors.Errorf("at most %d service tiers can be priced", maxServiceTiersLocal)
	}
	normalized := make(map[string]ServiceTierPricingLocal, len(tiers))
	for raw, tier := range tiers {
		name, err := normalizeServiceTierNameLocal(raw)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		if _, repeated := normalized[name]; repeated {
			return nil, errors.Errorf("service tier %q is priced twice; \"fast\" and \"priority\" are the same tier", name)
		}
		tier.ChangesAt = strings.TrimSpace(tier.ChangesAt)
		if err := validateServiceTierPricingLocal(name, tier); err != nil {
			return nil, errors.WithStack(err)
		}
		normalized[name] = tier
	}
	return normalized, nil
}

// validateProcessingPricesLocal validates an entry's processing-tier multipliers
// and 12-hour cache-write prices. Parameters: cfg is a channel entry or window
// overlay and modelName the owning model. Returns: whether cfg states any of
// them in its base, or an error naming the invalid field.
func validateProcessingPricesLocal(cfg ModelConfigLocal, modelName string) (bool, error) {
	validWrite := func(value float64) bool { return value >= 0 && !math.IsInf(value, 0) }
	if !validWrite(cfg.CacheWrite12hRatio) {
		return false, errors.Errorf("cache_write_12h_ratio for model %s must be a positive number", modelName)
	}
	for _, tier := range cfg.Tiers {
		if !validWrite(tier.CacheWrite12hRatio) {
			return false, errors.Errorf("tier cache_write_12h_ratio for model %s must be a positive number", modelName)
		}
	}
	if _, err := normalizeServiceTiersLocal(cfg.ServiceTiers); err != nil {
		return false, errors.Wrapf(err, "service_tiers for model %s", modelName)
	}
	return cfg.CacheWrite12hRatio != 0 || len(cfg.ServiceTiers) > 0, nil
}
