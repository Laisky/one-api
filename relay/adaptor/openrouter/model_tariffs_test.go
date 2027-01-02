package openrouter_test

import (
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/stretchr/testify/require"
	"testing"
)

// TestModelTariffs verifies published token prices and discovery of
// newly introduced exact provider IDs. It takes a testing handle and returns nothing.
func TestModelTariffs(t *testing.T) {
	for _, tc := range []struct {
		id                   string
		input, cache, output float64
	}{
		{"amazon/nova-2-lite-v1", 0.33, 0, 2.75},
		{"deepseek/deepseek-v4-flash-0731", 0.06, 0.015, 0.18},
		{"deepseek/deepseek-v4-flash-vision-exp", 0.2156, 0.0069, 0.6468},
		{"deepseek/deepseek-v4-pro", 1.3, 0.1, 2.6},
		{"deepseek/deepseek-v4-pro-0813", 1.32, 0.044, 3.96},
		{"deepseek/deepseek-v4.1-flash", 0.05, 0.024, 0.24},
		{"~deepseek/deepseek-pro-latest", 1.32, 0.044, 3.96},
		{"~deepseek/deepseek-v4-flash-latest", 0.06, 0.015, 0.18},
		{"inclusionai/ling-3.1-flash", 0.4, 0.08, 1.2},
		{"inclusionai/lingsante-3.1-air-vl", 0.12, 0.024, 0.36},
		{"google/gemma-4-26b-a4b-it", 0.032878, 0.009225, 0.120553},
		{"google/gemma-4-31b-it", 0.083, 0.042, 0.14},
		{"sakana/sakana-namazu", 1.9, .3, 6},
		{"xiaomi/mimo-v2.6-flash-mopd", 0.5, 0.05, 1},
		{"qwen/qwen3-coder-30b-a3b-instruct", 0.15, 0, 0.6},
		{"tencent/hy4-flash", 0.05, 0.003, 0.2},
		{"cognitivecomputations/dolphin-mistral-24b-venice-edition", 0.1, 0, 0.45},
		{"gryphe/mythomax-l2-13b", 0.08, 0, 0.11},
		{"reflection/beam-1.0-501b-a23b", 0.26, 0.04, 1},
		{"ricursiveai/ripple-65b-preview", 0.2, 0.02, 0.6},
		{"radixark/daisyrose-27b", 0.2, 0.05, 2.5},
		{"upstage/solar-mini-4-5", 0.03, 0.003, 0.12},
		{"qwen/qwen3-235b-a22b-2507", 0.09, 0, 0.55},
		{"qwen/qwen3-30b-a3b-instruct-2507", 0.1, 0.05, 0.32},
		{"qwen/qwen3-next-80b-a3b-instruct", 0.09, 0, 1.1},
		{"qwen/qwen3.5-27b", 0.195, 0, 1.56},
		{"qwen/qwen3.6-27b", 0.32, 0, 3.2},
		{"thinkingmachines/inkling", 1.2, 0.27, 5},
		{"thinkingmachines/inkling-2-small", 0.19, 0, 1.5},
		{"thinkingmachines/inkling-2-mini", 0.02475, 0.01176, 0.099},
		{"nvidia/nemotron-3-ultra-550b-a55b", 0.3, 0.06, 1.2},
		{"mistralai/mistral-medium-3-5", 1.5, 0.15, 7.5},
		{"meta/muse-glimmer-30b", 0.3, 0.04, 1.2},
		{"z-ai/glm-5", 0.6, 0.12, 1.92},
		{"z-ai/glm-5.1", 1.19, 0.6, 3.74},
		{"z-ai/glm-5.2", 0.065, 0.055, 5.2},
		{"z-ai/glm-5.3", 0.0774, 0.0765, 1.554},
		{"z-ai/glm-5.3-flash", 0.075, 0.015, 0.25},
		{"~z-ai/glm-flash-latest", 0.075, 0.015, 0.25},
		{"moonshotai/kimi-k2.5", 0.6, 0.1, 3},
		{"moonshotai/kimi-k3", 0.192, 0.182, 15.9},
		{"moonshotai/kimi-k3.1-pro", 0.3, 0.15, 8},
		{"~moonshotai/kimi-latest", 0.192, 0.182, 15.9},
		{"~moonshotai/kimi-pro-latest", 0.3, 0.15, 8},
		{"openai/gpt-5-mini", 0.25, 0.03, 2},
		{"openai/gpt-5-nano", 0.05, 0.01, 0.4},
		{"openai/gpt-oss-120b", 0.09, 0, 0.36},
		{"openai/gpt-oss-20b", 0.03, 0.03, 0.13},
		{"openai/gpt-oss-safeguard-20b", 0.07, 0, 0.2},
		{"moonshotai/kimi-k3.2-flash", 0.3, 0.006, 1.2},
		{"tencent/hy4.1-flash", 0.035, 0.0015, 0.1405},
		{"anthropic/claude-opus-5.6", 4, 0.2, 20},
		{"anthropic/claude-sonnet-5.6", 2, 0.1, 10},
		{"prime-intellect/intellect-4", 0.1, 0.01, 0.4},
		{"prime-intellect/intellect-4:free", 0, 0, 0},
		{"meta/muse-glimmer-1.5", 0.3, 0.04, 1.2},
		{"~google/gemini-helium-latest", 1.5, 0.075, 7.5},
		{"google/gemini-helium", 1.5, 0.075, 7.5},
		{"mistralai/mistral-5-flash", 0.168, 0.02, 0.48},
		{"mistralai/mistral-5-nano", 0.084, 0.01, 0.24},
		{"nex-agi/nex-ic", 0.6, 0.012, 2.4},
		{"deepseek/deepseek-v4.1-flash-1214", 0.3, 0.006, 1.2},
		{"openai/gpt-6.3-astra", 8, 0.4, 40},
		{"meta/muse-ember-1.1", 0.07, 0.002, 0.35},
		{"qwen/qwen4-35b-a3b", 0.02, 0, 0.15},
		{"minimax/minimax-m4", 0.8, 0.05, 3.1},
		{"amazon/ergo-1.0", 1, 0.03, 3},
		{"inclusionai/ling-3.2-flash", 0.3, 0.06, 0.9},
		{"baidu/ernie-5.5-flash-preview", 0.28, 0.028, 1.13},
		{"tngtech/deepseek-r1t2-chimera", 1, 0.02, 2.625},
	} {
		cfg, ok := openrouter.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, (&openrouter.Adaptor{}).GetModelList(), tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}
