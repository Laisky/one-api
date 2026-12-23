package openai

import "strings"

// IsModelsOnlySupportedByChatCompletionAPI determines if a model only supports ChatCompletion API
// and should not be converted to Response API format. Parameter actualModel is the mapped model
// name. Returns: true for the search models of Chat Completions and for the audio models, gpt-audio
// itself included: their model pages list v1/responses as not supported
// (https://developers.openai.com/api/docs/models/gpt-audio).
func IsModelsOnlySupportedByChatCompletionAPI(actualModel string) bool {
	switch {
	case strings.Contains(actualModel, "gpt") && strings.Contains(actualModel, "-search-"),
		strings.Contains(actualModel, "gpt") && strings.Contains(actualModel, "-audio"):
		return true
	default:
		return false
	}
}
