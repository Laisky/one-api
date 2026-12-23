package geminiOpenaiCompatible

import (
	"regexp"
	"strings"
)

// Prices of Grounding with Google Maps for each Gemini generation, $25 per 1,000
// grounded prompts up to Gemini 2.5 and $14 per 1,000 queries since Gemini 3. Source,
// read 2026-12-22: https://ai.google.dev/gemini-api/docs/pricing#pricing-for-tools
const (
	geminiMapsUsdPerCall   = 25.0 / 1000.0
	gemini3xMapsUsdPerCall = 14.0 / 1000.0
)

// gemini2Pattern matches model names of the Gemini 2 generation, including the spelling
// of its Live models on Vertex AI, such as gemini-live-2.5-flash-native-audio.
var gemini2Pattern = regexp.MustCompile(`^gemini-(?:live-)?2(?:\.\d+)?(?:-|$)`)

// GeminiGroundsPerPrompt reports the unit of Google's grounding prices for a model.
// Parameters: model is the provider's model name. Returns: true when a grounded prompt
// costs one use whatever it searches, as in Gemini 2; false when each search query is
// charged, as since Gemini 3, and for unknown models, because that is never cheaper.
func GeminiGroundsPerPrompt(model string) bool {
	return gemini2Pattern.MatchString(strings.ToLower(model))
}

// GeminiGroundsPerQuery reports whether a model is known to have the grounding prices of
// Gemini 3 and later. Parameters: model is the provider's model name. Returns: false for
// unknown models, which keep the dearer prices of Gemini 2.
func GeminiGroundsPerQuery(model string) bool {
	return GeminiVersionAtLeast(model, 3.0) ||
		strings.HasPrefix(strings.ToLower(model), "gemini-live-") && !GeminiGroundsPerPrompt(model)
}
