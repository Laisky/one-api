package openrouter_test

import (
	"testing"

	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/stretchr/testify/require"
)

// TestVerifiedAggregateVariants covers the exact documented token tariffs from
// https://openrouter.ai/api/v1/models, independently of the base-model tariff.
func TestVerifiedAggregateVariants(t *testing.T) {
	for _, tc := range []struct {
		id                                     string
		input, cache, output, write5m, write1h float64
		context, maxOutput                     int32
	}{
		{"amazon/ergo-1.0:tee", 1.6, 0.0544, 5.05, 0, 0, 1048576, 131072},
		{"anthropic/claude-mythos-5", 10, 1, 50, 12.5, 20, 1000000, 128000},
		{"anthropic/claude-mythos-5.1", 10, 0.25, 50, 12.5, 20, 1000000, 128000},
		{"anthropic/claude-mythos-5.2", 8, 0.2, 40, 10, 16, 1000000, 128000},
		{"deepseek/deepseek-v3.2:tee", 1.42, 0.2982, 4.7, 0, 0, 163840, 65536},
		{"deepseek/deepseek-v4.1-flash-1017:tee", 0.3, 0.006, 1.2, 0, 0, 1048576, 943718},
		{"deepseek/deepseek-v4.1-flash-1214:tee", 0.21, 0.0021, 1.1, 0, 0, 1048576, 65536},
		{"google/gemma-4-26b-a4b-it:tee", 0.032, 0.00864, 0.117, 0, 0, 262144, 235929},
		{"google/gemma-4-31b-it:tee", 0.095, 0.05605, 0.29, 0, 0, 131072, 65536},
		{"juice/juice-1", 4, 0, 22, 0, 0, 32000, 28800},
		{"meta/muse-glimmer-1.5:tee", 0.3, 0.039, 1.2, 0, 0, 1048576, 65536},
		{"mistralai/mistral-nemo:tee", 0.03, 0.015, 0.03, 0, 0, 131072, 65536},
		{"moonshotai/kimi-k3.1-pro:tee", 2.7, 0.27, 13.5, 0, 0, 1048576, 65535},
		{"openai/gpt-5.6-cyber", 12.5, 1.25, 75, 15.625, 0, 400000, 128000},
		{"openai/gpt-oss-120b:tee", 0.12, 0.042, 0.5, 0, 0, 131072, 65536},
		{"qwen/qwen3-30b-a3b-instruct-2507:tee", 0.1, 0.05, 0.32, 0, 0, 262144, 65536},
		{"qwen/qwen3-coder-next:tee", 0.11, 0.0495, 0.8, 0, 0, 262144, 65536},
		{"qwen/qwen3-vl-30b-a3b-instruct:tee", 0.17, 0.085, 0.65, 0, 0, 262144, 16384},
		{"qwen/qwen3.5-27b:tee", 0.225, 0.05625, 1.88, 0, 0, 262144, 235929},
		{"qwen/qwen3.6-27b:tee", 0.31, 0.1178, 3.04, 0, 0, 262144, 65536},
		{"qwen/qwen3.8-27b:tee", 0.04, 0.01632, 1.25, 0, 0, 262144, 235929},
		{"qwen/qwen4-35b-a3b:tee", 0.029, 0.00145, 0.175, 0, 0, 262144, 235929},
		{"river/river-1-base", 0.5, 0.05, 2.5, 0, 0, 1048576, 131072},
		{"tencent/hy4.1-flash:tee", 0.6, 0.06, 2.4, 0, 0, 1048576, 65536},
		{"thinkingmachines/inkling-2-mini:tee", 0.06, 0.02838, 0.24, 0, 0, 262144, 65536},
		{"thinkingmachines/inkling-2-small:tee", 0.3, 0.03, 1, 0, 0, 524288, 471859},
		{"z-ai/glm-5.1:tee", 1.95, 0.312, 6.2, 0, 0, 202752, 65535},
		{"z-ai/glm-5.3-flash:tee", 0.08, 0.012, 0.5, 0, 0, 1048576, 943718},
		{"z-ai/glm-5.3:free", 0, 0, 0, 0, 0, 1048576, 943718},
		{"z-ai/glm-5.3:tee", 1.8, 0.45, 5.75, 0, 0, 1048576, 943718},
		{"z-ai/glm-5.4:tee", 1.4, 0.25998, 4.4, 0, 0, 262144, 131072},
		{"~deepseek/deepseek-flash-latest:tee", 0.21, 0.0021, 1.1, 0, 0, 1048576, 65536},
		{"~google/gemini-carbon-latest", 4, 0.2, 20, 0, 0, 1048576, 943718},
		{"~google/gemini-neon-latest", 3, 0.15, 15, 0, 0, 1048576, 943718},
		{"~moonshotai/kimi-pro-latest:tee", 2.7, 0.27, 13.5, 0, 0, 1048576, 65535},
		{"~z-ai/glm-flash-latest:tee", 0.08, 0.012, 0.5, 0, 0, 1048576, 943718},
		{"~z-ai/glm-latest:free", 0, 0, 0, 0, 0, 1048576, 943718},
		{"~z-ai/glm-latest:tee", 1.4, 0.25998, 4.4, 0, 0, 262144, 131072},
	} {
		t.Run(tc.id, func(t *testing.T) {
			cfg, ok := openrouter.ModelRatios[tc.id]
			require.True(t, ok)
			a := &openrouter.Adaptor{}
			require.Contains(t, a.GetModelList(), tc.id)
			require.InDelta(t, tc.input, a.GetModelRatio(tc.id)/ratio.MilliTokensUsd, 1e-9)
			require.InDelta(t, tc.output, a.GetModelRatio(tc.id)*a.GetCompletionRatio(tc.id)/ratio.MilliTokensUsd, 1e-9)
			require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9)
			require.InDelta(t, tc.write5m, cfg.CacheWrite5mRatio/ratio.MilliTokensUsd, 1e-9)
			require.InDelta(t, tc.write1h, cfg.CacheWrite1hRatio/ratio.MilliTokensUsd, 1e-9)
			require.Equal(t, tc.context, cfg.ContextLength)
			require.Equal(t, tc.maxOutput, cfg.MaxOutputTokens)
		})
	}
}

// TestRestrictedBYOKTariffBoundary preserves ordinary provider key eligibility
// and the documented automatic cache-write and strict long-prompt boundary.
func TestRestrictedBYOKTariffBoundary(t *testing.T) {
	const id = "openai/gpt-5.6-cyber"
	cfg := openrouter.ModelRatios[id]
	require.True(t, openrouter.ImplicitPromptCacheWrites(id))
	require.Len(t, cfg.Tiers, 1)
	tier := cfg.Tiers[0]
	require.Equal(t, 272001, tier.InputTokenThreshold)
	require.InDelta(t, 25, tier.Ratio/ratio.MilliTokensUsd, 1e-9)
	require.InDelta(t, 112.5, tier.Ratio*tier.CompletionRatio/ratio.MilliTokensUsd, 1e-9)
	require.InDelta(t, 2.5, tier.CachedInputRatio/ratio.MilliTokensUsd, 1e-9)
	require.InDelta(t, 31.25, tier.CacheWrite5mRatio/ratio.MilliTokensUsd, 1e-9)
	for _, name := range []string{"anthropic/claude-mythos-5", "anthropic/claude-mythos-5.1", "anthropic/claude-mythos-5.2"} {
		require.False(t, openrouter.ImplicitPromptCacheWrites(name), "Anthropic explicit cache writes must not be classified as OpenAI implicit writes")
		require.Positive(t, openrouter.ModelRatios[name].CacheWrite5mRatio)
		require.Positive(t, openrouter.ModelRatios[name].CacheWrite1hRatio)
	}
}
