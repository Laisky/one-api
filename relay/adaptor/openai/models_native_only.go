package openai

import (
	"maps"
	"strings"

	"github.com/Laisky/one-api/relay/adaptor"
)

// nativeOnlyModelIDs lists models whose bundled tariff is verified only for
// OpenAI's first-party API, reviewed 2026-11-22. Azure publishes GPT-6.2
// availability, but its retrieved pricing table contains no numeric quote.
// Hosts inheriting OpenAI's catalog (Azure AI Foundry, the AIProxy library API)
// therefore neither advertise nor price these IDs automatically: a
// deployment is billable only through an operator-configured channel tariff.
// Sources:
//   - https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/models-sold-directly-by-azure
//   - https://azure.microsoft.com/en-us/pricing/details/azure-openai/
//   - https://docs.aiproxy.io/dev/library
var nativeOnlyModelIDs = map[string]struct{}{
	gpt63Astra:               {},
	"gpt-6.2-astra":          {},
	"gpt-6.2-sol":            {},
	"gpt-6-cyber":            {},
	"gpt-6.2-cyber":          {}, // Bedrock-only for select customers; not on Azure (2026-12-21).
	"gpt-image-2.6-sunburst": {},
	"gpt-image-2.6-flare":    {},
	// GPT-Live runs only on OpenAI's first-party Live API (/v1/live/sessions);
	// Azure publishes no Live endpoint or tariff (2026-12-22).
	"gpt-live-1.2": {},
	"gpt-live-1.1": {},
	"gpt-live-1":   {},
	// Approval-gated configurations of OpenAI's own Responses and Moderations
	// APIs; Azure lists none of them (2026-12-22).
	"gpt-6.3-astra-healthcare":    {},
	"gpt-6.2-astra-healthcare":    {},
	"gpt-6.2-sol-healthcare":      {},
	"gpt-6-astra-healthcare":      {},
	"gpt-6.1-sol-healthcare":      {},
	"gpt-6.1-terra-healthcare":    {},
	"gpt-6-luna-healthcare":       {},
	"gpt-6.3-astra-law":           {},
	"gpt-6.2-astra-law":           {},
	"gpt-6-astra-law":             {},
	"gpt-6-rosalind":              {},
	"gpt-rosalind-research":       {},
	"gpt-rosalind-discovery":      {},
	"gpt-5.5-cyber-preview":       {},
	"omni-moderation-csam-latest": {},
}

// sharedCatalogOperatorTariffIDs lists launch models whose first-party tariff
// never enters the shared catalog: a channel type that inherits that catalog
// serves them only at an operator-configured price. Older native-only IDs such as
// gpt-6-cyber keep their historical shared fallback.
var sharedCatalogOperatorTariffIDs = map[string]struct{}{
	gpt63Astra:                    {},
	"gpt-6.2-cyber":               {},
	"gpt-6.3-astra-healthcare":    {},
	"gpt-6.2-astra-healthcare":    {},
	"gpt-6.2-sol-healthcare":      {},
	"gpt-6-astra-healthcare":      {},
	"gpt-6.1-sol-healthcare":      {},
	"gpt-6.1-terra-healthcare":    {},
	"gpt-6-luna-healthcare":       {},
	"gpt-6.3-astra-law":           {},
	"gpt-6.2-astra-law":           {},
	"gpt-6-astra-law":             {},
	"gpt-6-rosalind":              {},
	"gpt-rosalind-research":       {},
	"gpt-rosalind-discovery":      {},
	"gpt-5.5-cyber-preview":       {},
	"omni-moderation-csam-latest": {},
}

// isSharedCatalogOperatorTariffModel reports whether modelName is priced only by
// the operator on channel types inheriting the shared catalog. Parameters:
// modelName is a requested or mapped model ID, matched ignoring case and
// surrounding whitespace.
// Returns: true for the IDs in sharedCatalogOperatorTariffIDs.
func isSharedCatalogOperatorTariffModel(modelName string) bool {
	_, ok := sharedCatalogOperatorTariffIDs[normalizedModelName(modelName)]
	return ok
}

// sharedModelRatios preserves the historical fallback catalog without adding the
// first-party launch tariffs of sharedCatalogOperatorTariffIDs to channel types
// lacking a published price.
var sharedModelRatios = buildSharedModelRatios()

// sharedModelList is the discovery list for generic OpenAI-compatible channels.
var sharedModelList = adaptor.GetModelListFromPricing(sharedModelRatios)

// buildSharedModelRatios clones the shared catalog before removing tariffs
// qualified only for the native API on launch.
func buildSharedModelRatios() map[string]adaptor.ModelConfig {
	configs := maps.Clone(ModelRatios)
	for name := range sharedCatalogOperatorTariffIDs {
		delete(configs, name)
	}
	// GPT-Live is served only by the native OpenAI channel's /v1/live/sessions
	// WebSocket; generic OpenAI-compatible channels can never route it.
	for name := range liveModelRatios {
		delete(configs, name)
	}
	return configs
}

// inheritedModelRatios is OpenAI's catalog as inherited by hosts that resell
// or redeploy OpenAI models without independent evidence for native-only IDs.
var inheritedModelRatios = buildInheritedModelRatios()

// inheritedModelList is the discovery list derived from inheritedModelRatios.
var inheritedModelList = adaptor.GetModelListFromPricing(inheritedModelRatios)

// IsNativeOnlyModel reports whether name has a bundled tariff only for OpenAI's
// first-party API. Parameters: name is a requested or mapped model ID; matching
// ignores case and surrounding whitespace so a respelled deployment cannot
// escape the policy. Returns: true when an inheriting host needs an operator tariff.
func IsNativeOnlyModel(name string) bool {
	_, ok := nativeOnlyModelIDs[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// InheritedModelRatios returns a private copy of OpenAI's catalog without
// native-only models. It takes no parameters and returns a map callers may
// mutate; OpenAI's own ModelRatios is never modified.
func InheritedModelRatios() map[string]adaptor.ModelConfig {
	return maps.Clone(inheritedModelRatios)
}

// InheritedModelList returns the discovery IDs matching InheritedModelRatios.
// It takes no parameters and returns a fresh slice callers may mutate.
func InheritedModelList() []string {
	return append([]string(nil), inheritedModelList...)
}

// buildInheritedModelRatios filters native-only IDs out of ModelRatios. It
// takes no parameters and returns a new map sharing only immutable entries.
func buildInheritedModelRatios() map[string]adaptor.ModelConfig {
	inherited := make(map[string]adaptor.ModelConfig, len(ModelRatios))
	for name, cfg := range ModelRatios {
		if !IsNativeOnlyModel(name) {
			inherited[name] = cfg
		}
	}
	return inherited
}
