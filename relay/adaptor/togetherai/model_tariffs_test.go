package togetherai_test

import (
	"github.com/Laisky/one-api/relay/adaptor/togetherai"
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
		{"deepseek-ai/DeepSeek-V4.1-Flash-1017-spot", 0.2, 0.004, 0.8},
		{"deepseek-ai/DeepSeek-V4.1-Flash-1214", 0.24, 0.0048, 0.96},
		{"deepseek-ai/DeepSeek-V4.1-Flash-1214-fast", 0.48, 0.0096, 1.92},
		{"deepseek-ai/DeepSeek-V4.1-Flash-1214-spot", 0.075, 0.0015, 0.3},
		{"deepseek-ai/DeepSeek-V4.1-Flash-1017-fast", 0.6, 0.012, 2.4},
		{"stepfun-ai/Step-5", 1, 0.1, 2.7},
	} {
		cfg, ok := togetherai.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, togetherai.ModelList, tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}

// TestQwenTTSCharacterTariff verifies Together's published character-billing unit.
func TestQwenTTSCharacterTariff(t *testing.T) {
	const id = "Qwen/Qwen3-TTS-12Hz-1.7B"
	require.Contains(t, togetherai.ModelList, id)
	cfg := togetherai.ModelRatios[id]
	require.NotNil(t, cfg.Audio)
	require.Equal(t, "characters", cfg.Audio.InputUnit)
	require.EqualValues(t, 1000000, cfg.Audio.InputPriceQuantity)
	require.InDelta(t, 20, cfg.Audio.InputPriceUsd, 1e-12)
}
