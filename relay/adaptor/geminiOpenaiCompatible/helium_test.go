package geminiOpenaiCompatible

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/billing/ratio"
)

// TestGeminiHeliumDiscoveryAndRates verifies the published model contract and paid tariff.
func TestGeminiHeliumDiscoveryAndRates(t *testing.T) {
	t.Parallel()
	cfg, ok := ModelRatios[GeminiHeliumModel]
	require.True(t, ok)
	require.Contains(t, ModelList, GeminiHeliumModel)
	require.NotContains(t, ModelList, "gemini-4-helium")
	require.EqualValues(t, 1_048_576, cfg.ContextLength)
	require.EqualValues(t, 65_536, cfg.MaxOutputTokens)
	require.Equal(t, "high", cfg.DefaultReasoningEffort)
	require.Equal(t, []string{"minimal", "low", "medium", "high", "xhigh"}, cfg.SupportedReasoningEfforts)
	require.InDelta(t, 1.50, cfg.Ratio/ratio.MilliTokensUsd, 1e-12)
	require.InDelta(t, 7.50, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-12)
	require.InDelta(t, .075, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-12)
	require.InDelta(t, .014, GeminiToolingDefaultsForModel(GeminiHeliumModel).Pricing["web_search"].UsdPerCall, 1e-12)
}
