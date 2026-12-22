package geminiOpenaiCompatible

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/billing/ratio"
)

// TestLiveModelsOfDecember2026 checks the entries of the Live models of the fourth
// generation against Google's published paid-tier prices in USD per million tokens, read
// 2026-12-22 at https://aistudio.google.com/docs/pricing, and the limits of their pages.
func TestLiveModelsOfDecember2026(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]struct {
		text, audio, outputText, outputAudio, cachedText float64
		context, output                                  int32
		search                                           bool
		efforts                                          []string
	}{
		"gemini-live-1":            {0.75, 3, 4.5, 12, 0.0375, 131_072, 65_536, true, []string{"minimal", "low", "medium", "high"}},
		"gemini-4-live":            {0.75, 3, 4.5, 12, 0, 131_072, 65_536, true, []string{"minimal", "low", "medium", "high"}},
		"gemini-4-live-translate":  {3.5, 3.5, 21, 21, 0, 16_384, 32_768, false, nil},
		"gemini-transcribe-live-1": {2.5, 2.5, 15, 0, 0, 32_768, 8_192, false, nil},
	} {
		config, ok := ModelRatios[name]
		require.True(t, ok, name)
		require.Contains(t, ModelList, name)
		usd := config.Ratio / ratio.MilliTokensUsd
		require.InDelta(t, want.text, usd, 1e-9, name)
		require.InDelta(t, want.outputText, usd*config.CompletionRatio, 1e-9, name)
		require.InDelta(t, want.audio, usd*config.Audio.PromptRatio, 1e-9, name)
		require.InDelta(t, want.outputAudio, usd*config.Audio.PromptRatio*config.Audio.CompletionRatio, 1e-9, name)
		require.InDelta(t, want.cachedText, config.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, name)
		require.EqualValues(t, 25, config.Audio.PromptTokensPerSecond, name)
		require.Equal(t, want.context, config.ContextLength, name)
		require.Equal(t, want.output, config.MaxOutputTokens, name)
		require.Equal(t, want.efforts, config.SupportedReasoningEfforts, name)
		_, search := geminiWebSearchModels[name]
		require.Equal(t, want.search, search, name)
		if want.search {
			require.Contains(t, config.SupportedFeatures, "web_search", name)
			require.False(t, GeminiGroundsPerPrompt(name), "each search query is charged")
			require.InDelta(t, 0.014, GeminiToolingDefaultsForModel(name).Pricing["web_search"].UsdPerCall, 1e-9)
		}
	}
	require.NotContains(t, ModelRatios, "gemini-live-duplex-1", "Google bills it by time over another API")
}
