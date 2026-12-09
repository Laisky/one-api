package vertexai

// UsesGeminiRealtimePricing identifies Vertex's Gemini-native usage contract.
// Parameters: none. Returns: true; prices come from the channel or Vertex tariffs.
func (a *Adaptor) UsesGeminiRealtimePricing() bool { return true }

// RequiresExplicitRealtimePricing prevents importing Developer API prices into
// Vertex sessions. Parameters: model is the configured ID. Returns: false only
// for models with a verified Vertex Live tariff (VertexLiveModelConfigs), which
// channel entries override field by field; any other ID needs operator prices.
func (a *Adaptor) RequiresExplicitRealtimePricing(model string) bool {
	return !hasVertexLiveTariff(model)
}
