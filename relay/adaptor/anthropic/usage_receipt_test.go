package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestReceiptMapsCacheBuckets verifies that all five token categories are distinct.
func TestReceiptMapsCacheBuckets(t *testing.T) {
	t.Parallel()
	receipt := &httpUsageReceipt{}
	require.NoError(t, receipt.apply(json.RawMessage(`{"input_tokens":21,"output_tokens":50,"cache_read_input_tokens":180000,"cache_creation_input_tokens":8000,"cache_creation":{"ephemeral_5m_input_tokens":8000}}`)))
	usage := receipt.snapshot()
	require.NotNil(t, usage)
	require.Equal(t, 21, usage.PromptTokens)
	require.Equal(t, 50, usage.CompletionTokens)
	require.Equal(t, 71, usage.TotalTokens)
	require.NotNil(t, usage.PromptTokensDetails)
	require.Equal(t, 180000, usage.PromptTokensDetails.CachedTokens)
	require.Equal(t, 8000, usage.CacheWrite5mTokens)
	require.Zero(t, usage.CacheWrite1hTokens)
}

// TestReceiptLegacyCacheCreationFallback preserves legacy receipts
// that report only a cache-write total instead of the TTL split.
func TestReceiptLegacyCacheCreationFallback(t *testing.T) {
	t.Parallel()
	receipt := &httpUsageReceipt{}
	require.NoError(t, receipt.apply(json.RawMessage(`{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":1234,"cache_creation_input_tokens":4321}`)))
	usage := receipt.snapshot()
	require.Equal(t, 1234, usage.PromptTokensDetails.CachedTokens)
	require.Equal(t, 4321, usage.CacheWrite5mTokens)
	require.Zero(t, usage.CacheWrite1hTokens)
}

// TestCumulativeReceiptsReplaceCounters uses actual wire receipts,
// rather than lossy typed event metadata, to verify omitted fields persist and
// cumulative output updates replace rather than add to the initial count.
func TestCumulativeReceiptsReplaceCounters(t *testing.T) {
	t.Parallel()
	receipt := &httpUsageReceipt{}
	require.NoError(t, receipt.apply(json.RawMessage(`{"input_tokens":21,"output_tokens":1,"cache_read_input_tokens":180000,"cache_creation":{"ephemeral_5m_input_tokens":8000}}`)))
	for _, raw := range []string{`{"output_tokens":3}`, `{"output_tokens":50}`, `{"output_tokens":50}`} {
		require.NoError(t, receipt.apply(json.RawMessage(raw)))
	}
	usage := receipt.snapshot()
	require.Equal(t, 21, usage.PromptTokens)
	require.Equal(t, 50, usage.CompletionTokens)
	require.Equal(t, 180000, usage.PromptTokensDetails.CachedTokens)
	require.Equal(t, 8000, usage.CacheWrite5mTokens)
	require.Zero(t, usage.CacheWrite1hTokens)
}

// TestReceiptMissingZeroAndInvalid validates presence semantics and
// verifies that invalid counter updates cannot corrupt billable prior usage.
func TestReceiptMissingZeroAndInvalid(t *testing.T) {
	t.Parallel()
	receipt := &httpUsageReceipt{}
	require.Nil(t, receipt.snapshot())
	require.NoError(t, receipt.apply(nil))
	require.NoError(t, receipt.apply(json.RawMessage(`{}`)))
	require.Nil(t, receipt.snapshot())
	require.NoError(t, receipt.apply(json.RawMessage(`{"input_tokens":0,"output_tokens":0}`)))
	require.NotNil(t, receipt.snapshot())
	require.Zero(t, receipt.snapshot().TotalTokens)
	require.NoError(t, receipt.apply(json.RawMessage(`{"input_tokens":7,"output_tokens":4}`)))
	before := receipt.snapshot()
	for _, raw := range []string{`{"output_tokens":-1}`, `{"output_tokens":1.5}`, `{"output_tokens":"3"}`, `{"output_tokens":9223372036854775807}`, `[]`} {
		require.Error(t, receipt.apply(json.RawMessage(raw)), raw)
		require.Equal(t, before, receipt.snapshot())
	}
	require.NoError(t, receipt.apply(json.RawMessage(`{"output_tokens":0}`)))
	require.Equal(t, 7, receipt.snapshot().PromptTokens)
	require.Zero(t, receipt.snapshot().CompletionTokens)
}

// TestReceiptDeclaresAnthropicSemantics verifies that a receipt
// declares that input_tokens excludes the cache buckets, so billing reads it
// as Anthropic usage even under a model id without "claude", such as an
// application inference profile ARN.
func TestReceiptDeclaresAnthropicSemantics(t *testing.T) {
	t.Parallel()
	receipt := &httpUsageReceipt{}
	require.NoError(t, receipt.apply(json.RawMessage(`{"input_tokens":500,"output_tokens":10,"cache_read_input_tokens":300,"cache_creation_input_tokens":100}`)))
	usage := receipt.snapshot()
	require.NotNil(t, usage)
	require.Equal(t, model.PromptCacheExcluded, usage.PromptCache)
	const profile = "arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/a1b2c3"
	require.False(t, usage.PromptIncludesCacheBuckets(profile))
	require.Equal(t, 900, usage.PromptTokensWithCache(profile))
}

// TestReceiptKeepsRootCacheWritesAboveIterations verifies that iterations which state fewer
// cache writes than the root counter of the same snapshot do not lower the charge.
func TestReceiptKeepsRootCacheWritesAboveIterations(t *testing.T) {
	t.Parallel()
	receipt := &httpUsageReceipt{}
	require.NoError(t, receipt.apply(json.RawMessage(`{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":300,
		"iterations":[{"type":"message","input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_1h_input_tokens":100}}]}`)))
	usage := receipt.snapshot()
	require.Equal(t, 300, usage.CacheWrite5mTokens)
	require.Zero(t, usage.CacheWrite1hTokens)
}
