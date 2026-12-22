package model

import "math"

// PromptCacheSemantics declares how a usage receipt's PromptTokens relates to
// its cache buckets: the cache-read count (PromptTokensDetails.CachedTokens)
// and the cache-write counts (CacheWrite5mTokens, CacheWrite1hTokens).
type PromptCacheSemantics uint8

const (
	// PromptCacheUnspecified means the producer could not tell. Readers infer
	// the semantics as before this field existed: Anthropic semantics for a
	// model named "claude", or when a cache bucket exceeds PromptTokens, and
	// OpenAI semantics otherwise. It stays the fallback for receipts from
	// relays whose wire format does not fix the semantics, such as Chat
	// Completions usage from a third-party OpenAI-compatible gateway.
	PromptCacheUnspecified PromptCacheSemantics = iota
	// PromptCacheIncluded means PromptTokens already counts the cache buckets,
	// as OpenAI Chat prompt_tokens, Responses input_tokens, Gemini
	// promptTokenCount, and receipts normalized by ResponseUsageAccumulator do.
	PromptCacheIncluded
	// PromptCacheExcluded means PromptTokens is the uncached input only and the
	// cache buckets are separate, as Anthropic Messages input_tokens is on the
	// Anthropic API, Bedrock, Vertex AI, Azure Foundry, and Messages-compatible
	// providers, whatever the model is called.
	PromptCacheExcluded
)

// PromptIncludesCacheBuckets reports whether u.PromptTokens already counts the
// cache-read and cache-write buckets (OpenAI semantics). It is the one reading
// that billing (quota.Compute), tier selection, and the Claude usage
// presentation share, so presented and billed prompt totals agree.
//
// A declared PromptCache decides; PromptCacheIncluded yields to Anthropic
// semantics only when a bucket exceeds PromptTokens, which no including
// receipt can report, so an inconsistent receipt is never under-billed. An
// unspecified receipt keeps the legacy inference described on
// PromptCacheUnspecified. Parameters: modelName is the model the usage is
// billed under. Returns: true for OpenAI semantics, and true for a nil receipt.
func (u *Usage) PromptIncludesCacheBuckets(modelName string) bool {
	if u == nil {
		return true
	}
	if u.PromptCache == PromptCacheExcluded {
		return false
	}
	cached := 0
	if u.PromptTokensDetails != nil {
		cached = max(u.PromptTokensDetails.CachedTokens, 0)
	}
	writes := max(u.CacheWrite5mTokens, 0) + max(u.CacheWrite1hTokens, 0) + max(u.CacheWrite12hTokens, 0)
	if cached > u.PromptTokens || writes > u.PromptTokens {
		return false
	}
	if u.PromptCache == PromptCacheIncluded {
		return true
	}
	return !containsClaudeASCIIFold(modelName)
}

// PromptTokensWithCache returns the full input length of the request: the
// prompt plus the cache buckets when PromptIncludesCacheBuckets reports
// Anthropic semantics, and PromptTokens otherwise. It saturates at math.MaxInt
// so an overflow never selects a cheaper price tier. Parameters: modelName is
// the billed model. Returns: the total prompt tokens, 0 for a nil receipt.
func (u *Usage) PromptTokensWithCache(modelName string) int {
	if u == nil {
		return 0
	}
	total := max(u.PromptTokens, 0)
	if u.PromptIncludesCacheBuckets(modelName) {
		return total
	}
	cached := 0
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
	}
	for _, count := range []int{cached, u.CacheWrite5mTokens, u.CacheWrite1hTokens, u.CacheWrite12hTokens} {
		count = max(count, 0)
		if count > math.MaxInt-total {
			return math.MaxInt
		}
		total += count
	}
	return total
}

// containsClaudeASCIIFold reports whether modelName contains "claude" under
// ASCII case folding, the legacy model-name inference for receipts whose
// producer declared no PromptCache. Parameters: modelName is the billed model.
// Returns: true for Claude-named models.
func containsClaudeASCIIFold(modelName string) bool {
	const token = "claude"
	for start := 0; start+len(token) <= len(modelName); start++ {
		matched := true
		for offset := range len(token) {
			b := modelName[start+offset]
			if 'A' <= b && b <= 'Z' {
				b += 'a' - 'A'
			}
			if b != token[offset] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
