package openai

import (
	"maps"
	"slices"

	"github.com/Laisky/one-api/relay/adaptor"
)

// operatorTariffOnlyIDs lists the launch models, besides the approval-gated
// industryModelRatios, whose first-party tariff never enters the shared catalog: a
// channel type inheriting that catalog serves them only at an operator-configured price.
// Azure sells none of them either (2026-12-22): GPT-6.2 Cyber is Bedrock-only for select
// customers.
var operatorTariffOnlyIDs = []string{gpt63Astra, "gpt-6.2-cyber", "omni-moderation-csam-latest"}

// nativeOnlyModelIDs lists the older models whose bundled tariff is verified only for
// OpenAI's first-party API; they keep their historical shared fallback. Azure publishes
// GPT-6.2 availability, but its retrieved pricing table contains no numeric quote. Hosts
// inheriting OpenAI's catalog (Azure AI Foundry, the AIProxy library API) therefore
// neither advertise nor price these IDs. Reviewed 2026-11-22.
// Sources:
//   - https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/models-sold-directly-by-azure
//   - https://azure.microsoft.com/en-us/pricing/details/azure-openai/
//   - https://docs.aiproxy.io/dev/library
var nativeOnlyModelIDs = []string{"gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-cyber", "gpt-image-2.6-sunburst", "gpt-image-2.6-flare"}

// isSharedCatalogOperatorTariffModel reports whether modelName is priced only by the
// operator on channel types inheriting the shared catalog. Parameters: modelName is a
// requested or mapped model ID, matched ignoring case and surrounding whitespace.
func isSharedCatalogOperatorTariffModel(modelName string) bool {
	modelName = normalizedModelName(modelName)
	_, approvalGated := industryModelRatios[modelName]
	return approvalGated || slices.Contains(operatorTariffOnlyIDs, modelName)
}

// IsNativeOnlyModel reports whether only OpenAI's first-party API has a bundled tariff
// for a model, so an inheriting host needs an operator tariff. That includes GPT-Live,
// which runs only on /v1/live/sessions. Parameters: name is a requested or mapped model
// ID, matched ignoring case and surrounding whitespace.
func IsNativeOnlyModel(name string) bool {
	name = normalizedModelName(name)
	_, live := liveModelRatios[name]
	return live || isSharedCatalogOperatorTariffModel(name) || slices.Contains(nativeOnlyModelIDs, name)
}

// sharedModelRatios is the historical fallback catalog without the tariffs only an
// operator may set, and without GPT-Live, which a compatible channel can never route.
var sharedModelRatios = modelRatiosExcept(func(name string) bool {
	_, live := liveModelRatios[name]
	return live || isSharedCatalogOperatorTariffModel(name)
})

// sharedModelList is the discovery list for generic OpenAI-compatible channels.
var sharedModelList = adaptor.GetModelListFromPricing(sharedModelRatios)

// inheritedModelRatios is OpenAI's catalog as inherited by hosts that resell
// or redeploy OpenAI models without independent evidence for native-only IDs.
var inheritedModelRatios = modelRatiosExcept(IsNativeOnlyModel)

// inheritedModelList is the discovery list derived from inheritedModelRatios.
var inheritedModelList = adaptor.GetModelListFromPricing(inheritedModelRatios)

// InheritedModelRatios returns a private copy of OpenAI's catalog without
// native-only models. It takes no parameters and returns a map callers may
// mutate; OpenAI's own ModelRatios is never modified.
func InheritedModelRatios() map[string]adaptor.ModelConfig {
	return maps.Clone(inheritedModelRatios)
}

// InheritedModelList returns the discovery IDs matching InheritedModelRatios.
// It takes no parameters and returns a fresh slice callers may mutate.
func InheritedModelList() []string {
	return slices.Clone(inheritedModelList)
}

// modelRatiosExcept returns a copy of ModelRatios without the models that excluded
// reports. The configurations themselves are shared.
func modelRatiosExcept(excluded func(name string) bool) map[string]adaptor.ModelConfig {
	kept := maps.Clone(ModelRatios)
	maps.DeleteFunc(kept, func(name string, _ adaptor.ModelConfig) bool { return excluded(name) })
	return kept
}
