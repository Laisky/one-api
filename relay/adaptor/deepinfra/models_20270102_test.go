package deepinfra_test

import (
	"github.com/Laisky/one-api/relay/adaptor/deepinfra"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/stretchr/testify/require"
	"testing"
)

// TestJanuary2ModelTariffs verifies published token prices and discovery of
// newly introduced exact provider IDs. It takes a testing handle and returns nothing.
func TestJanuary2ModelTariffs(t *testing.T) {
	for _, tc := range []struct {
		id                   string
		input, cache, output float64
	}{
		{"google/gemini-3.7-flash", 1.5, 0, 7.5},
		{"RadixArk/DaisyRose-27B", 0.2, 0.05, 2.5},
		{"thinkingmachines/Inkling-2-Small", 0.3, 0.03, 1},
		{"zai-org/GLM-5.3-Flash", 0.15, 0.03, 0.5},
		{"zai-org/GLM-5.4", 1.19, 0.2210000051, 3.74},
		{"Qwen/Qwen4-35B-A3B", 0.048, 0.0024, 0.288},
		{"salesforce-sovereign-intelligence/SOV-Omni-1-Mini", 0.2, 0, 0.4},
		{"thinkingmachines/Inkling-2-Mini", 0.075, 0.015, 0.3},
		{"inclusionAI/Ling-3.3-flash", 0.3, 0.06, 0.9},
		{"tencent/Hy4.1-flash", 0.056, 0.00239999984, 0.2248},
		{"deepseek-ai/DeepSeek-V4.1-Flash-1214", 0.098, 0.00294, 0.294},
		{"meta-models/Muse-Glimmer-1.5-30B", 0.3, 0.039999999, 1.2},
	} {
		cfg, ok := deepinfra.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, (&deepinfra.Adaptor{}).GetModelList(), tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}

// TestJanuary2DeepInfraPublishedOutputLimits preserves the independent model-detail
// ceilings without treating missing values as provider restrictions. It takes t
// and returns no values.
func TestJanuary2DeepInfraPublishedOutputLimits(t *testing.T) {
	for id, want := range map[string]int32{
		"zai-org/GLM-5.4":                      131072,
		"tencent/Hy4.1-flash":                  131072,
		"deepseek-ai/DeepSeek-V4.1-Flash-1214": 393216,
		"thinkingmachines/Inkling-2-Mini":      0,
		"Qwen/Qwen4-35B-A3B":                   0,
	} {
		require.Equal(t, want, deepinfra.ModelRatios[id].MaxOutputTokens, id)
	}
}
