package quota

import (
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// promptTokensForTier returns the full input length used to select a tariff:
// relaymodel.Usage.PromptTokensWithCache, which adds the cache reads and writes
// to an Anthropic-semantics receipt and keeps an OpenAI-semantics receipt's
// PromptTokens, under the same reading quota.Compute bills with. Saturation
// prevents integer overflow from selecting a cheaper tier. This does not change
// the token buckets charged. Parameters: modelName is the billed model and
// usage the receipt. Returns: the total prompt tokens.
func promptTokensForTier(modelName string, usage *relaymodel.Usage) int {
	return usage.PromptTokensWithCache(modelName)
}
