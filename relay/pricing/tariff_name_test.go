package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// aliasMockAdaptor is a provider that prices "alias" as "listed".
type aliasMockAdaptor struct{ MockAdaptor }

// TariffModelName implements adaptor.TariffNamePolicy. Parameters: modelName is the
// requested name. Returns: "listed" for "alias", else modelName.
func (m *aliasMockAdaptor) TariffModelName(modelName string) string {
	if modelName == "alias" {
		return "listed"
	}
	return modelName
}

// TestEveryResolverUsesTheTariffName proves that each resolver, called on its own, prices
// a name that the provider declares as another name of a listed model: from the provider,
// from a channel entry of the listed model, and from an entry of the name itself.
func TestEveryResolverUsesTheTariffName(t *testing.T) {
	at := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	entry := func(scale float64) adaptor.ModelConfig {
		return adaptor.ModelConfig{
			Ratio: scale, CompletionRatio: 3, MaxOutputTokens: 4096,
			Audio: &adaptor.AudioPricingConfig{PromptRatio: 2 * scale, CompletionRatio: 3},
			Image: &adaptor.ImagePricingConfig{PricePerImageUsd: scale / 10},
			Video: &adaptor.VideoPricingConfig{PerSecondUsd: scale / 5},
		}
	}
	listed := entry(4)
	listed.TimeWindows = []adaptor.TimeWindow{{Name: "night", Ranges: []adaptor.ClockRange{{Start: "01:00", End: "02:00"}}, Overlay: adaptor.ModelConfig{Ratio: 8}}}
	provider := &aliasMockAdaptor{MockAdaptor{pricing: map[string]adaptor.ModelConfig{"listed": listed}}}
	channel := map[string]model.ModelConfigLocal{"listed": {Ratio: 7, CompletionRatio: 2,
		Audio: &model.AudioPricingLocal{PromptRatio: 5, CompletionRatio: 2},
		Image: &model.ImagePricingLocal{PricePerImageUsd: 0.9},
		Video: &model.VideoPricingLocal{PerSecondUsd: 0.7}}}
	own := map[string]model.ModelConfigLocal{"alias": channel["listed"]}
	ratioOnly := map[string]model.ModelConfigLocal{"listed": {Ratio: 7}}

	resolvers := map[string]func(name string, configs map[string]model.ModelConfigLocal) (any, bool){
		"ResolveModelConfig": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			return ResolveModelConfig(name, configs, provider, at)
		},
		"ResolveModelConfigRatioOnly": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			return ResolveModelConfigRatioOnly(name, configs, provider, at)
		},
		"ResolveAudioPricing": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			return ResolveAudioPricing(name, configs, provider, at)
		},
		"ResolveImagePricing": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			return ResolveImagePricing(name, configs, provider, at)
		},
		"ResolveVideoTariff": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			tariff := ResolveVideoTariff(name, configs, provider, at)
			return tariff, tariff.PerSecond != nil
		},
		"ResolveTariff": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			tariff := ResolveTariff(TariffQuery{Model: name, Configs: configs, Provider: provider})
			return tariff, tariff.Image != nil
		},
		"AudioRatioOverride": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			return AudioRatioOverride(name, configs, provider), true
		},
		"ResolveModelRatioAt": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			return ResolveModelRatioAt(name, configs, nil, provider, at), true
		},
		"ResolveCompletionRatioAt": func(name string, configs map[string]model.ModelConfigLocal) (any, bool) {
			return ResolveCompletionRatioAt(name, configs, nil, provider, at), true
		},
	}
	for label, resolve := range resolvers {
		t.Run(label, func(t *testing.T) {
			check := func(configs, listedConfigs map[string]model.ModelConfigLocal) any {
				want, known := resolve("listed", listedConfigs)
				require.True(t, known)
				got, known := resolve("alias", configs)
				require.True(t, known)
				require.Equal(t, want, got)
				return got
			}
			fromProvider := check(nil, nil)
			fromChannel := check(channel, channel)
			fromRatio := check(ratioOnly, ratioOnly)
			require.True(t, !assert.ObjectsAreEqual(fromProvider, fromChannel) || !assert.ObjectsAreEqual(fromProvider, fromRatio))
			check(own, channel)
		})
	}

	metadata, known := ResolveModelMetadata("alias", provider, at)
	require.True(t, known)
	require.EqualValues(t, 4096, metadata.MaxOutputTokens)
}
