package model

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUndatedModelName covers the suffixes providers add to a model name.
func TestUndatedModelName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"claude-opus-4-5-20251101": "claude-opus-4-5", "claude-haiku-4-5@20251001": "claude-haiku-4-5",
		" Claude-Opus-5-6 ": "claude-opus-5-6", "claude-3-7-sonnet-latest": "claude-3-7-sonnet",
		"claude-opus-5-6-fast": "claude-opus-5-6-fast", "claude-opus-4-8": "claude-opus-4-8", "20251101": "20251101", "": "",
	} {
		require.Equal(t, want, UndatedModelName(name), name)
	}
	require.True(t, SameProviderModel("claude-opus-4-5@20251101", "Claude-Opus-4-5"))
	require.False(t, SameProviderModel("claude-opus-5-5", "claude-opus-5-6"))
}

// TestCostlierProcessing proves a later report never lowers a known surcharge.
func TestCostlierProcessing(t *testing.T) {
	t.Parallel()
	value := func(s string) *string { return &s }
	require.Equal(t, "fast", CostlierProcessing("fast", nil))
	require.Equal(t, "fast", CostlierProcessing("fast", value("standard")))
	require.Equal(t, "us", CostlierProcessing("us", value("global")))
	require.Equal(t, "us", CostlierProcessing("us", value("")))
	require.Equal(t, "fast", CostlierProcessing("standard", value("fast")))
	require.Equal(t, "us", CostlierProcessing("", value("us")))
	require.Equal(t, "standard", CostlierProcessing("", value("standard")))
}

// TestMergeUsageReceipts covers two rounds of one request at equal and different
// processing. The merge must keep every token and never move one to a cheaper
// tariff.
func TestMergeUsageReceipts(t *testing.T) {
	t.Parallel()
	round := func(prompt int, speed, geo string) *Usage {
		return &Usage{PromptCache: PromptCacheExcluded, PromptTokens: prompt, CompletionTokens: 1, CacheWrite5mTokens: 2, CacheWrite1hTokens: 3,
			PromptTokensDetails: &UsagePromptTokensDetails{CachedTokens: 4}, Speed: speed, InferenceGeo: geo, ServiceTier: "standard"}
	}
	receipt := func(prompt int, speed, geo string) UsageReceipt {
		return UsageReceipt{PromptTokens: prompt, CompletionTokens: 1, CacheWrite5mTokens: 2, CacheWrite1hTokens: 3, CachedTokens: 4, Speed: speed, InferenceGeo: geo}
	}

	speed, geo, receipts, err := MergeUsageReceipts(round(10, "fast", "us"), round(20, "FAST", "us"))
	require.NoError(t, err)
	require.Equal(t, [2]string{"fast", "us"}, [2]string{speed, geo})
	require.Empty(t, receipts, "one tariff needs no separate receipts")

	speed, geo, receipts, err = MergeUsageReceipts(round(10, "fast", "us"), round(20, "standard", "us"))
	require.NoError(t, err)
	require.Equal(t, [2]string{}, [2]string{speed, geo})
	require.Equal(t, []UsageReceipt{receipt(10, "fast", "us"), receipt(20, "standard", "us")}, receipts)

	// A third round joins the part that shares its tariff.
	merged := &Usage{PromptTokens: 30, SettlementReceipts: receipts}
	_, _, receipts, err = MergeUsageReceipts(merged, round(5, "", "us"))
	require.NoError(t, err)
	require.Len(t, receipts, 2)
	require.Equal(t, 25, receipts[1].PromptTokens)
	require.Equal(t, 20, merged.SettlementReceipts[1].PromptTokens, "inputs are not modified")

	// A part that ran on another model stays separate even as the only one.
	_, _, receipts, err = MergeUsageReceipts(&Usage{SettlementReceipts: []UsageReceipt{{Model: "claude-opus-5-6", PromptTokens: 1}}}, nil)
	require.NoError(t, err)
	require.Equal(t, []UsageReceipt{{Model: "claude-opus-5-6", PromptTokens: 1}}, receipts)

	// Prompts that already include their cache buckets are not counted twice.
	included := &Usage{PromptCache: PromptCacheIncluded, PromptTokens: 100, CompletionTokens: 1, CacheWrite5mTokens: 2, CacheWrite1hTokens: 3,
		PromptTokensDetails: &UsagePromptTokensDetails{CachedTokens: 4}}
	require.Equal(t, []UsageReceipt{receipt(91, "", "")}, included.UsageReceipts())

	speed, geo, receipts, err = MergeUsageReceipts(&Usage{Speed: "fast"}, &Usage{InferenceGeo: "us"})
	require.NoError(t, err)
	require.Equal(t, [2]string{"fast", "us"}, [2]string{speed, geo})
	require.Empty(t, receipts)

	_, _, _, err = MergeUsageReceipts(&Usage{PromptTokens: math.MaxInt}, &Usage{PromptTokens: 1})
	require.ErrorContains(t, err, "overflows")
}
