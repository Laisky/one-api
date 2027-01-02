package openrouter_test

import (
	"testing"

	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/stretchr/testify/require"
)

// TestOpenRouterQualifiedTierTariffs checks the complete currently listed set
// of formerly tiered prices, including prices on each strict boundary. Values
// follow the public model API and endpoint cards; for Sol the standard global
// endpoints are $5/$30, not the regional listing's $5.50/$33. Google premiums
// are storage-only, so explicit cache writes include the corresponding input.
func TestOpenRouterQualifiedTierTariffs(t *testing.T) {
	a := &openrouter.Adaptor{}
	previous := map[string][5]float64{}
	counts := map[string]int{}
	for _, tc := range []struct {
		id        string
		threshold int
		prices    [5]float64
	}{
		{"anthropic/claude-haiku-5.5", 0, [5]float64{0.1, 0.5, 0.01, 0.125, 0.2}},
		{"anthropic/claude-haiku-5.5", 100001, [5]float64{0.5, 2.5, 0.05, 0.625, 1}},
		{"anthropic/claude-sonnet-4.5", 0, [5]float64{3, 15, 0.3, 3.75, 6}},
		{"bytedance-seed/seed-2.0-lite", 0, [5]float64{0.25, 2, 0, 0, 0}},
		{"bytedance-seed/seed-2.0-lite", 128001, [5]float64{0.5, 4, 0, 0, 0}},
		{"bytedance-seed/seed-2.0-mini", 0, [5]float64{0.1, 0.4, 0, 0, 0}},
		{"bytedance-seed/seed-2.0-mini", 128001, [5]float64{0.2, 0.8, 0, 0, 0}},
		{"google/gemini-3.1-pro-preview", 0, [5]float64{2, 12, 0.2, 2.375, 0}},
		{"google/gemini-3.1-pro-preview", 200001, [5]float64{4, 18, 0.4, 4.375, 0}},
		{"google/gemini-3.1-pro-preview-customtools", 0, [5]float64{2, 12, 0.2, 2.375, 0}},
		{"google/gemini-3.1-pro-preview-customtools", 200001, [5]float64{4, 18, 0.4, 4.375, 0}},
		{"openai/gpt-5.4", 0, [5]float64{2.5, 15, 0.25, 0, 0}},
		{"openai/gpt-5.4", 272001, [5]float64{5, 22.5, 0.5, 0, 0}},
		{"openai/gpt-5.4-pro", 0, [5]float64{30, 180, 0, 0, 0}},
		{"openai/gpt-5.4-pro", 272001, [5]float64{60, 270, 0, 0, 0}},
		{"openai/gpt-5.5", 0, [5]float64{5, 30, 0.5, 0, 0}},
		{"openai/gpt-5.5", 272001, [5]float64{10, 45, 1, 0, 0}},
		{"openai/gpt-5.5-pro", 0, [5]float64{30, 180, 0, 0, 0}},
		{"openai/gpt-5.5-pro", 272001, [5]float64{60, 270, 0, 0, 0}},
		{"openai/gpt-5.6-cyber", 0, [5]float64{12.5, 75, 1.25, 15.625, 0}},
		{"openai/gpt-5.6-cyber", 272001, [5]float64{25, 112.5, 2.5, 31.25, 0}},
		{"openai/gpt-5.6-luna", 0, [5]float64{0.2, 1.2, 0.02, 0.25, 0}},
		{"openai/gpt-5.6-luna", 272001, [5]float64{0.4, 1.8, 0.04, 0.5, 0}},
		{"openai/gpt-5.6-luna-pro", 0, [5]float64{0.2, 1.2, 0.02, 0.25, 0}},
		{"openai/gpt-5.6-luna-pro", 272001, [5]float64{0.4, 1.8, 0.04, 0.5, 0}},
		{"openai/gpt-5.6-sol", 0, [5]float64{5, 30, 0.5, 6.25, 0}},
		{"openai/gpt-5.6-sol", 272001, [5]float64{10, 45, 1, 12.5, 0}},
		{"openai/gpt-5.6-sol-pro", 0, [5]float64{5, 30, 0.5, 6.25, 0}},
		{"openai/gpt-5.6-sol-pro", 272001, [5]float64{10, 45, 1, 12.5, 0}},
		{"openai/gpt-5.6-terra", 0, [5]float64{2, 12, 0.2, 2.5, 0}},
		{"openai/gpt-5.6-terra", 272001, [5]float64{4, 18, 0.4, 5, 0}},
		{"openai/gpt-5.6-terra-pro", 0, [5]float64{2, 12, 0.2, 2.5, 0}},
		{"openai/gpt-5.6-terra-pro", 272001, [5]float64{4, 18, 0.4, 5, 0}},
		{"openai/gpt-6-astra", 0, [5]float64{10, 50, 1, 12.5, 0}},
		{"openai/gpt-6-astra", 272001, [5]float64{20, 75, 2, 25, 0}},
		{"openai/gpt-6-astra-pro", 0, [5]float64{10, 50, 1, 12.5, 0}},
		{"openai/gpt-6-astra-pro", 272001, [5]float64{20, 75, 2, 25, 0}},
		{"openai/gpt-6-luna", 0, [5]float64{0.1, 0.5, 0.01, 0.125, 0}},
		{"openai/gpt-6-luna", 272001, [5]float64{0.2, 0.75, 0.02, 0.25, 0}},
		{"openai/gpt-6-luna-pro", 0, [5]float64{0.1, 0.5, 0.01, 0.125, 0}},
		{"openai/gpt-6-luna-pro", 272001, [5]float64{0.2, 0.75, 0.02, 0.25, 0}},
		{"openai/gpt-6-sol", 0, [5]float64{2, 10, 0.2, 2.5, 0}},
		{"openai/gpt-6-sol", 272001, [5]float64{4, 15, 0.4, 5, 0}},
		{"openai/gpt-6-sol-pro", 0, [5]float64{2, 10, 0.2, 2.5, 0}},
		{"openai/gpt-6-sol-pro", 272001, [5]float64{4, 15, 0.4, 5, 0}},
		{"openai/gpt-6.1-sol", 0, [5]float64{2, 10, 0.1, 2.5, 0}},
		{"openai/gpt-6.1-sol", 272001, [5]float64{4, 15, 0.2, 5, 0}},
		{"openai/gpt-6.1-sol-pro", 0, [5]float64{2, 10, 0.1, 2.5, 0}},
		{"openai/gpt-6.1-sol-pro", 272001, [5]float64{4, 15, 0.2, 5, 0}},
		{"openai/gpt-6.1-terra", 0, [5]float64{1, 5, 0.05, 1.25, 0}},
		{"openai/gpt-6.1-terra", 272001, [5]float64{2, 7.5, 0.1, 2.5, 0}},
		{"openai/gpt-6.1-terra-pro", 0, [5]float64{1, 5, 0.05, 1.25, 0}},
		{"openai/gpt-6.1-terra-pro", 272001, [5]float64{2, 7.5, 0.1, 2.5, 0}},
		{"openai/gpt-6.2-astra", 0, [5]float64{8, 40, 0.4, 10, 0}},
		{"openai/gpt-6.2-astra", 272001, [5]float64{16, 60, 0.8, 20, 0}},
		{"openai/gpt-6.2-astra-pro", 0, [5]float64{8, 40, 0.4, 10, 0}},
		{"openai/gpt-6.2-astra-pro", 272001, [5]float64{16, 60, 0.8, 20, 0}},
		{"openai/gpt-6.2-sol", 0, [5]float64{2, 10, 0.1, 2.5, 0}},
		{"openai/gpt-6.2-sol", 272001, [5]float64{4, 15, 0.2, 5, 0}},
		{"openai/gpt-6.2-sol-pro", 0, [5]float64{2, 10, 0.1, 2.5, 0}},
		{"openai/gpt-6.2-sol-pro", 272001, [5]float64{4, 15, 0.2, 5, 0}},
		{"openai/gpt-6.3-astra", 0, [5]float64{8, 40, 0.4, 10, 0}},
		{"openai/gpt-6.3-astra", 272001, [5]float64{16, 60, 0.8, 20, 0}},
		{"qwen/qwen-plus", 0, [5]float64{0.26, 0.78, 0.052, 0.325, 0}},
		{"qwen/qwen-plus", 256001, [5]float64{0.78, 2.34, 0.156, 0.975, 0}},
		{"qwen/qwen3-coder-flash", 0, [5]float64{0.195, 0.975, 0.039, 0.24375, 0}},
		{"qwen/qwen3-coder-flash", 32001, [5]float64{0.325, 1.625, 0.065, 0.40625, 0}},
		{"qwen/qwen3-coder-flash", 128001, [5]float64{0.52, 2.6, 0.104, 0.65, 0}},
		{"qwen/qwen3.5-plus-02-15", 0, [5]float64{0.26, 1.56, 0, 0, 0}},
		{"qwen/qwen3.5-plus-02-15", 256001, [5]float64{0.325, 1.95, 0, 0, 0}},
		{"qwen/qwen3.5-plus-20260420", 0, [5]float64{0.3, 1.8, 0.03, 0.375, 0}},
		{"qwen/qwen3.5-plus-20260420", 256001, [5]float64{0.375, 2.25, 0.0375, 0.46875, 0}},
		{"qwen/qwen3.6-flash", 0, [5]float64{0.1875, 1.125, 0.01875, 0.234375, 0}},
		{"qwen/qwen3.6-flash", 256001, [5]float64{0.75, 3, 0.075, 0.9375, 0}},
		{"qwen/qwen3.6-plus", 0, [5]float64{0.325, 1.95, 0.0325, 0.40625, 0}},
		{"qwen/qwen3.6-plus", 256001, [5]float64{1.3, 3.9, 0.13, 1.625, 0}},
		{"qwen/qwen3.7-flash", 0, [5]float64{0.03, 0.13, 0.006, 0.038, 0}},
		{"qwen/qwen3.7-flash", 32001, [5]float64{0.1, 0.4, 0.02, 0.125, 0}},
		{"qwen/qwen3.7-flash", 256001, [5]float64{0.2, 0.8, 0.04, 0.25, 0}},
		{"qwen/qwen3.7-plus", 0, [5]float64{0.32, 1.28, 0.064, 0.4, 0}},
		{"qwen/qwen3.7-plus", 256001, [5]float64{0.96, 3.84, 0.192, 1.2, 0}},
		{"sakana/fugu-ultra", 0, [5]float64{5, 30, 0.5, 0, 0}},
		{"sakana/fugu-ultra", 272001, [5]float64{10, 45, 1, 0, 0}},
		{"sakana/fugu-ultra-v2", 0, [5]float64{5, 30, 0.5, 0, 0}},
		{"sakana/fugu-ultra-v2", 272001, [5]float64{10, 45, 1, 0, 0}},
		{"x-ai/grok-4.20", 0, [5]float64{1.25, 2.5, 0.2, 0, 0}},
		{"x-ai/grok-4.20", 200001, [5]float64{2.5, 5, 0.4, 0, 0}},
		{"x-ai/grok-4.20-multi-agent", 0, [5]float64{1.25, 2.5, 0.2, 0, 0}},
		{"x-ai/grok-4.20-multi-agent", 200001, [5]float64{2.5, 5, 0.4, 0, 0}},
		{"x-ai/grok-4.3", 0, [5]float64{1.25, 2.5, 0.2, 0, 0}},
		{"x-ai/grok-4.3", 200001, [5]float64{2.5, 5, 0.4, 0, 0}},
		{"x-ai/grok-4.5", 0, [5]float64{2, 6, 0.3, 0, 0}},
		{"x-ai/grok-4.5", 200001, [5]float64{4, 12, 0.6, 0, 0}},
		{"x-ai/grok-4.6", 0, [5]float64{2, 6, 0.5, 0, 0}},
		{"x-ai/grok-4.6", 200001, [5]float64{4, 12, 1, 0, 0}},
		{"x-ai/grok-4.7", 0, [5]float64{2, 6, 0.5, 0, 0}},
		{"x-ai/grok-4.7", 200001, [5]float64{4, 12, 1, 0, 0}},
		{"~anthropic/claude-haiku-latest", 0, [5]float64{0.1, 0.5, 0.01, 0.125, 0.2}},
		{"~anthropic/claude-haiku-latest", 100001, [5]float64{0.5, 2.5, 0.05, 0.625, 1}},
		{"~openai/gpt-astra-latest", 0, [5]float64{8, 40, 0.4, 10, 0}},
		{"~openai/gpt-astra-latest", 272001, [5]float64{16, 60, 0.8, 20, 0}},
		{"~openai/gpt-luna-latest", 0, [5]float64{0.1, 0.5, 0.01, 0.125, 0}},
		{"~openai/gpt-luna-latest", 272001, [5]float64{0.2, 0.75, 0.02, 0.25, 0}},
		{"~openai/gpt-sol-latest", 0, [5]float64{2, 10, 0.1, 2.5, 0}},
		{"~openai/gpt-sol-latest", 272001, [5]float64{4, 15, 0.2, 5, 0}},
		{"~openai/gpt-terra-latest", 0, [5]float64{1, 5, 0.05, 1.25, 0}},
		{"~openai/gpt-terra-latest", 272001, [5]float64{2, 7.5, 0.1, 2.5, 0}},
		{"~x-ai/grok-latest", 0, [5]float64{2, 6, 0.5, 0, 0}},
		{"~x-ai/grok-latest", 200001, [5]float64{4, 12, 1, 0, 0}},
	} {
		check := func(tokens int, want [5]float64) {
			got := pricing.ResolveEffectivePricingForUsage(tc.id, tokens, 1, a)
			actual := [5]float64{got.InputRatio / ratio.MilliTokensUsd, got.OutputRatio / ratio.MilliTokensUsd, got.CachedInputRatio / ratio.MilliTokensUsd, got.CacheWrite5mRatio / ratio.MilliTokensUsd, got.CacheWrite1hRatio / ratio.MilliTokensUsd}
			require.InDeltaSlice(t, want[:], actual[:], 1e-10, "%s at %d", tc.id, tokens)
		}
		if tc.threshold > 0 {
			check(tc.threshold-1, previous[tc.id])
			counts[tc.id]++
		}
		check(tc.threshold, tc.prices)
		previous[tc.id] = tc.prices
	}
	require.Len(t, previous, 54)
	for id := range previous {
		require.Len(t, openrouter.ModelRatios[id].Tiers, counts[id], id)
	}
	for _, tokens := range []int{200000, 200001, 999999} {
		got := pricing.ResolveEffectivePricingForUsage("anthropic/claude-sonnet-4.5", tokens, 1, a)
		require.InDelta(t, 3, got.InputRatio/ratio.MilliTokensUsd, 1e-12)
		require.InDelta(t, 15, got.OutputRatio/ratio.MilliTokensUsd, 1e-12)
		require.Zero(t, got.AppliedTierThreshold)
	}
}
