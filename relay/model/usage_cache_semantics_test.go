package model

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPromptIncludesCacheBucketsDeclaredSemantics pins how a receipt's
// declared PromptCache overrides the legacy model-name inference, while a
// receipt whose buckets exceed its prompt is never read as inclusive.
func TestPromptIncludesCacheBucketsDeclaredSemantics(t *testing.T) {
	t.Parallel()
	cached := func(n int) *UsagePromptTokensDetails { return &UsagePromptTokensDetails{CachedTokens: n} }
	for name, tc := range map[string]struct {
		usage     *Usage
		modelName string
		includes  bool
		total     int
	}{
		"nil_receipt":                    {usage: nil, modelName: "claude-sonnet-5-5", includes: true, total: 0},
		"legacy_claude_name":             {usage: &Usage{PromptTokens: 100, PromptTokensDetails: cached(40)}, modelName: "claude-sonnet-5-5", total: 140},
		"legacy_other_name":              {usage: &Usage{PromptTokens: 100, PromptTokensDetails: cached(40)}, modelName: "gpt-5.5", includes: true, total: 100},
		"legacy_buckets_exceed_prompt":   {usage: &Usage{PromptTokens: 10, PromptTokensDetails: cached(40)}, modelName: "gpt-5.5", total: 50},
		"excluded_other_name":            {usage: &Usage{PromptTokens: 100, PromptTokensDetails: cached(40), CacheWrite5mTokens: 7, PromptCache: PromptCacheExcluded}, modelName: "zai-org/GLM-4.6", total: 147},
		"excluded_without_cache":         {usage: &Usage{PromptTokens: 100, PromptCache: PromptCacheExcluded}, modelName: "deepseek-v4-pro", total: 100},
		"included_claude_name":           {usage: &Usage{PromptTokens: 100, PromptTokensDetails: cached(40), CacheWrite1hTokens: 9, PromptCache: PromptCacheIncluded}, modelName: "claude-sonnet-5-5", includes: true, total: 100},
		"included_but_buckets_too_large": {usage: &Usage{PromptTokens: 10, PromptTokensDetails: cached(40), PromptCache: PromptCacheIncluded}, modelName: "gpt-5.5", total: 50},
	} {
		require.Equal(t, tc.includes, tc.usage.PromptIncludesCacheBuckets(tc.modelName), name)
		require.Equal(t, tc.total, tc.usage.PromptTokensWithCache(tc.modelName), name)
	}
}

// TestResponseUsageAccumulatorDeclaresFoldedClaudeReceipt verifies the shared
// observer declares OpenAI semantics after folding Claude cache buckets into
// PromptTokens, and leaves receipts it did not fold undeclared.
func TestResponseUsageAccumulatorDeclaresFoldedClaudeReceipt(t *testing.T) {
	t.Parallel()
	folded := ParseResponseUsage([]byte(`{"type":"message","usage":{"input_tokens":10,"output_tokens":2,"cache_read_input_tokens":30}}`), 0, nil)
	require.Equal(t, 40, folded.PromptTokens)
	require.Equal(t, PromptCacheIncluded, folded.PromptCache)
	require.True(t, folded.PromptIncludesCacheBuckets("claude-sonnet-5-5"))

	chat := ParseResponseUsage([]byte(`{"object":"chat.completion","usage":{"prompt_tokens":40,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":30}}}`), 0, nil)
	require.Equal(t, PromptCacheUnspecified, chat.PromptCache, "Chat Completions usage keeps the legacy inference")
}
