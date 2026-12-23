package adaptor

import "strings"

// ModelRouterPolicy is implemented by a provider with request names of its own that stand
// for a choice among several models. The provider then bills the model it chose.
type ModelRouterPolicy interface {
	// IsModelRouter reports whether modelName can be answered by more than one model.
	IsModelRouter(modelName string) bool
}

// IsModelRouter reports whether a request name leaves the choice of the model to the
// provider: "auto" of any publisher, a deployment of Microsoft's model-router, or a name
// that the provider itself declares. Parameters: provider is the pricing adaptor and may
// be nil, and modelName is the mapped model.
func IsModelRouter(provider Adaptor, modelName string) bool {
	if isRouterName(modelName) {
		return true
	}
	policy, ok := provider.(ModelRouterPolicy)
	return ok && policy.IsModelRouter(modelName)
}

// UnpricedModelRouter reports whether a router name has no price that could bill it: the
// name says nothing about the models behind it, and the provider does not report what
// each request cost. Only an operator price admits it. Parameters are those of
// IsModelRouter.
func UnpricedModelRouter(provider Adaptor, modelName string) bool {
	return isRouterName(modelName) && !BillsAtLeastReportedCost(provider)
}

// isRouterName reports whether modelName is a router on every provider that knows it.
func isRouterName(modelName string) bool {
	name := strings.ToLower(strings.TrimSpace(modelName))
	name = name[strings.LastIndexByte(name, '/')+1:]
	return name == "auto" || name == "model-router" || strings.HasPrefix(name, "model-router-") || strings.HasPrefix(name, "auto-model-")
}
