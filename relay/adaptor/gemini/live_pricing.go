package gemini

import "github.com/Laisky/one-api/relay/adaptor"

// UsesGeminiRealtimePricing identifies the native receipt modality contract.
// Parameters: none. Returns: true without inferring the protocol from a model ID.
func (a *Adaptor) UsesGeminiRealtimePricing() bool { return true }

// RequiresExplicitRealtimePricing distinguishes verified Developer API Live
// tariffs from operator-configured models. A Live-only model this catalog
// prices is billed at its published Developer API Live price (it has no other
// tariff to confuse it with); any other ID, including a REST model whose Live
// price may differ, needs an operator tariff. Parameters: model is the mapped
// ID. Returns: true when the operator must supply prices; this never checks
// upstream access.
func (a *Adaptor) RequiresExplicitRealtimePricing(model string) bool {
	_, catalogued := ModelRatios[model]
	return !(catalogued && adaptor.IsLiveOnlyGoogleModel(model))
}
