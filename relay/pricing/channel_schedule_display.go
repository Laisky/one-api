package pricing

import (
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// ResolveChannelSchedule returns the unwindowed schedule billing resolves for a
// channel entry (resolveChannelEntry without the window step): the provider's
// write rule for omitted cache-write prices and, for an entry without a base
// ratio, the inherited tiers, windows and embedding block. Parameters: entry
// is the converted channel entry with its own windows, modelName the mapped
// model and provider the pricing adaptor. Returns: the resolved schedule.
func ResolveChannelSchedule(entry adaptor.ModelConfig, modelName string, provider adaptor.Adaptor) adaptor.ModelConfig {
	return resolveChannelEntry(entry, modelName, provider, time.Time{}, withoutTimeWindow)
}

// ResolveProviderLayerConfig returns the unwindowed configuration billing
// prices a model from when the channel has no entry for it: the provider's
// default entry, else the global catalog's, unless the provider requires an
// operator tariff for the model. Parameters: modelName is the mapped model and
// provider the pricing adaptor (nil allowed). Returns: a clone of the
// configuration and whether billing would use one.
func ResolveProviderLayerConfig(modelName string, provider adaptor.Adaptor) (adaptor.ModelConfig, bool) {
	if !providerTariffEligible(provider, modelName) {
		return adaptor.ModelConfig{}, false
	}
	return resolveProviderModelConfig(modelName, provider, time.Time{}, withoutTimeWindow)
}

// ResolveUnwindowedModelConfig returns the configuration before active-window
// selection, with the same precedence and inheritance as ResolveModelConfig.
// Parameters: name, configs and provider select the tariff. Returns: the
// unwindowed configuration and whether the model is known.
func ResolveUnwindowedModelConfig(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) (adaptor.ModelConfig, bool) {
	return resolveModelConfig(name, configs, provider, time.Time{}, withoutTimeWindow)
}
