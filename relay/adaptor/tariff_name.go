package adaptor

// TariffNamePolicy is implemented by a provider whose model names may carry a suffix
// that selects how a request is served and not what its tokens cost.
type TariffNamePolicy interface {
	// TariffModelName returns the name under which the provider publishes the price of
	// modelName, which is modelName itself when nothing is known about it.
	TariffModelName(modelName string) string
}

// TariffModelName returns the published name of a model. Parameters: provider is the
// pricing adaptor, which may be nil, and modelName is the mapped model. Returns:
// modelName unless the provider declares another name for its price.
func TariffModelName(provider Adaptor, modelName string) string {
	if policy, ok := provider.(TariffNamePolicy); ok {
		return policy.TariffModelName(modelName)
	}
	return modelName
}
