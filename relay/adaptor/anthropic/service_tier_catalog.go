package anthropic

// PublishesServiceTiers implements adaptor.ServiceTierCatalogPolicy. The service_tier
// of a Claude Messages receipt names a capacity commitment, not a price, so a tier
// absent from the catalog never changes the charge. It takes no parameters and
// returns true.
func (a *Adaptor) PublishesServiceTiers() bool { return true }
