package openai

import (
	"strings"
	"time"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
)

// init publishes OpenAI's tier prices as the reference for providers that publish
// none, to layers that cannot import this package. It takes no parameters and
// returns nothing.
func init() {
	adaptor.SetReferenceServiceTierLookup(referenceServiceTier)
}

// PublishesServiceTiers implements adaptor.ServiceTierCatalogPolicy for OpenAI's own
// tariff, whose unexpected receipts keep the funded estimate instead (see
// relay/quota). An Azure deployment can run a tier by default that the catalog does
// not list, and the other channel types are third parties. It takes no parameters.
func (a *Adaptor) PublishesServiceTiers() bool { return a.UsesNativeOpenAIPricing() }

// RefusesUnpricedServiceTiers reports whether a tier without a price is refused on
// channelType: OpenAI and Azure publish every tier they sell, so such a request can
// only fail or cost an unknown amount. Parameters: channelType identifies the upstream.
func RefusesUnpricedServiceTiers(channelType int) bool {
	return channelType == channeltype.OpenAI || channelType == channeltype.Azure
}

// referenceServiceTier estimates what a third-party provider charges for a processing
// tier it publishes no price for: OpenAI's multiple for the same model, else the
// highest multiple OpenAI sells that tier at. A discount is never assumed, because
// the provider may not grant it. Parameters: modelName is the billed model, which may
// carry a vendor prefix, tier is any spelling of the tier and at the billing time.
// Returns: one factor for every token category, and false for a tier OpenAI does not
// sell under that name.
func referenceServiceTier(modelName, tier string, at time.Time) (adaptor.ServiceTierPricing, bool) {
	name := normalizedModelName(modelName)
	if prefix := strings.LastIndexByte(name, '/'); prefix >= 0 {
		name = name[prefix+1:]
	}
	factor, found := publishedServiceTierFactor(nativeServiceTiers[name], tier, at)
	if !found {
		for _, sold := range nativeServiceTiers {
			candidate, ok := publishedServiceTierFactor(sold, tier, at)
			factor, found = max(factor, candidate), found || ok
		}
	}
	return adaptor.ServiceTierPricing{Multiplier: max(factor, 1)}, found
}

// publishedServiceTierFactor returns the highest factor sold charges any token
// category in tier. Parameters: sold is one model's tier tariff, tier the raw name and
// at the billing time. Returns: the factor, and false when the tier is standard or
// not sold.
func publishedServiceTierFactor(sold serviceTiers, tier string, at time.Time) (float64, bool) {
	if adaptor.CanonicalServiceTier(tier) == adaptor.ServiceTierStandard {
		return 0, false
	}
	rates, err := adaptor.ResolveServiceTier(sold, tier, at)
	if err != nil {
		return 0, false // not sold for this model, which the caller handles
	}
	return max(rates.Token, rates.CachedInput, rates.ContextCachedInput), true
}
