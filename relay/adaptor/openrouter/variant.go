package openrouter

import (
	"slices"
	"strings"
)

// routingVariants are the endings that change how OpenRouter serves a model. "Context
// length, capabilities, supported parameters, and the base per-token price all come from
// the base model's entry", and the fee of a web search is separate. The other endings,
// such as ":free" and ":thinking", are models with their own prices.
// Source checked 2026-12-22: https://openrouter.ai/docs/guides/routing/model-variants
var routingVariants = []string{"online", "nitro", "floor", "exacto"}

// TariffModelName returns the listed model behind a name with routing variants, which
// may stand in any order. An endpoint that a variant selects may cost more than the
// listed price; settlement never charges less than the reported cost
// (BillsAtLeastReportedCost). Parameters: modelName is the name sent to OpenRouter.
// Returns: modelName when it is listed itself or the model is unknown.
func TariffModelName(modelName string) string {
	if _, listed := ModelRatios[modelName]; listed || !strings.Contains(modelName, ":") {
		return modelName
	}
	parts := strings.Split(modelName, ":")
	base := strings.Join(append(parts[:1:1], slices.DeleteFunc(parts[1:], func(part string) bool {
		return slices.Contains(routingVariants, part)
	})...), ":")
	if _, listed := ModelRatios[base]; !listed {
		return modelName
	}
	return base
}

// TariffModelName implements adaptor.TariffNamePolicy. Parameters: modelName is the name
// sent to OpenRouter. Returns: the listed name of its price.
func (a *Adaptor) TariffModelName(modelName string) string { return TariffModelName(modelName) }
