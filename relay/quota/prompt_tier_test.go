package quota

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestPromptTokensForTier checks bucket conventions, declared semantics,
// invalid counts and overflow. It takes a test handle and returns nothing.
func TestPromptTokensForTier(t *testing.T) {
	t.Parallel()
	usage := &model.Usage{PromptTokens: 2, CompletionTokens: 999999,
		PromptTokensDetails: &model.UsagePromptTokensDetails{CachedTokens: 49999},
		CacheWrite5mTokens:  25000, CacheWrite1hTokens: 25000}
	require.Equal(t, 100001, promptTokensForTier("claude-haiku-5-5", usage))
	require.Equal(t, 100001, promptTokensForTier("us.anthropic.CLAUDE-haiku-5-5", usage))
	// Buckets beyond the prompt cannot be inclusive; Compute bills them on top,
	// so the tier must see the same full length.
	require.Equal(t, 100001, promptTokensForTier("other-model", usage))
	inclusive := &model.Usage{PromptTokens: 100001,
		PromptTokensDetails: &model.UsagePromptTokensDetails{CachedTokens: 49999},
		CacheWrite5mTokens:  25000, CacheWrite1hTokens: 25000}
	require.Equal(t, 100001, promptTokensForTier("other-model", inclusive), "do not double-count inclusive usage")
	inclusive.PromptCache = model.PromptCacheIncluded
	require.Equal(t, 100001, promptTokensForTier("claude-haiku-5-5", inclusive), "a declared inclusive receipt is not re-counted for a Claude name")
	excluded := &model.Usage{PromptTokens: 60000, PromptTokensDetails: &model.UsagePromptTokensDetails{CachedTokens: 40001},
		PromptCache: model.PromptCacheExcluded}
	require.Equal(t, 100001, promptTokensForTier("zai-org/GLM-4.6", excluded), "a declared exclusive receipt adds its buckets for any name")
	require.Zero(t, promptTokensForTier("claude-haiku-5-5", nil))
	usage.PromptTokens = math.MaxInt - 1
	require.Equal(t, math.MaxInt, promptTokensForTier("claude-haiku-5-5", usage))
	usage.PromptTokens = 1
	usage.PromptTokensDetails.CachedTokens = -100
	usage.CacheWrite5mTokens, usage.CacheWrite1hTokens = -200, -300
	require.Equal(t, 1, promptTokensForTier("claude-haiku-5-5", usage))
}
