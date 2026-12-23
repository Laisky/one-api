package adaptor

import (
	"sync/atomic"
	"time"
)

// ServiceTierCatalogPolicy is implemented by adaptors whose catalog states every
// processing tier that changes a price. A tier missing from it is not sold, or its
// name does not affect the charge (for example a capacity commitment), so settlement
// must not assume another provider's price for it.
type ServiceTierCatalogPolicy interface {
	// PublishesServiceTiers reports whether the catalog is complete. It takes no
	// parameters.
	PublishesServiceTiers() bool
}

// PublishesServiceTiers reports whether provider's catalog prices every processing
// tier it sells. Parameters: provider is the pricing adaptor and may be nil.
// Returns: false for nil and for adaptors without ServiceTierCatalogPolicy, whose
// unlisted tiers cost an unknown amount.
func PublishesServiceTiers(provider Adaptor) bool {
	policy, ok := provider.(ServiceTierCatalogPolicy)
	return ok && policy.PublishesServiceTiers()
}

// ReferenceServiceTierLookup estimates the price of a processing tier at a provider
// that publishes none. Parameters: modelName is the billed model, tier the canonical
// tier and at the billing time. Returns: the price, never below the standard tariff,
// and false for a name that identifies no published processing tier.
type ReferenceServiceTierLookup func(modelName, tier string, at time.Time) (ServiceTierPricing, bool)

// referenceServiceTierLookup holds the lookup installed by the publisher package,
// which relay/quota cannot import (see modelBillingPolicyLookup).
var referenceServiceTierLookup atomic.Pointer[ReferenceServiceTierLookup]

// SetReferenceServiceTierLookup installs the lookup ReferenceServiceTier consults.
// Parameter lookup replaces any earlier one and must not be nil. It returns nothing.
func SetReferenceServiceTierLookup(lookup ReferenceServiceTierLookup) {
	referenceServiceTierLookup.Store(&lookup)
}

// ReferenceServiceTier returns the published price that estimates tier at a provider
// that states none of its own. Parameters and returns are those of
// ReferenceServiceTierLookup; without an installed lookup it returns false.
func ReferenceServiceTier(modelName, tier string, at time.Time) (ServiceTierPricing, bool) {
	lookup := referenceServiceTierLookup.Load()
	if lookup == nil {
		return ServiceTierPricing{}, false
	}
	return (*lookup)(modelName, tier, at)
}
