package groq

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/billing/ratio"
)

// TestCurrentGroqTokenPricing checks published prices through the adaptor using t and returns no value.
func TestCurrentGroqTokenPricing(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		inputUSDPerMillion  float64
		cachedUSDPerMillion float64
		outputUSDPerMillion float64
		contextLength       int32
		maxOutputTokens     int32
	}{
		"openai/gpt-oss-120b": {
			inputUSDPerMillion:  0.33,
			cachedUSDPerMillion: 0.165,
			outputUSDPerMillion: 0.71,
			contextLength:       131_072,
			maxOutputTokens:     65_536,
		},
		"openai/gpt-oss-20b": {
			inputUSDPerMillion:  0.17,
			cachedUSDPerMillion: 0.085,
			outputUSDPerMillion: 0.36,
			contextLength:       131_072,
			maxOutputTokens:     65_536,
		},
		"meta-llama/llama-prompt-guard-2-22m": {
			inputUSDPerMillion:  0.03,
			outputUSDPerMillion: 0.03,
			contextLength:       512,
			maxOutputTokens:     512,
		},
		"meta-llama/llama-prompt-guard-2-86m": {
			inputUSDPerMillion:  0.04,
			outputUSDPerMillion: 0.04,
			contextLength:       512,
			maxOutputTokens:     512,
		},
		"openai/gpt-oss-safeguard-20b": {
			inputUSDPerMillion:  0.17,
			cachedUSDPerMillion: 0.085,
			outputUSDPerMillion: 0.36,
			contextLength:       131_072,
			maxOutputTokens:     65_536,
		},
		"qwen/qwen3.8-27b": {
			inputUSDPerMillion:  0.80,
			outputUSDPerMillion: 4.00,
			contextLength:       131_072,
			maxOutputTokens:     16_384,
		},
	}

	for modelID, want := range tests {
		modelID, want := modelID, want
		t.Run(modelID, func(t *testing.T) {
			t.Parallel()

			a := &Adaptor{}
			got, ok := a.GetDefaultModelPricing()[modelID]
			require.True(t, ok)
			require.Equal(t, got.Ratio, a.GetModelRatio(modelID))
			require.Equal(t, got.CompletionRatio, a.GetCompletionRatio(modelID))
			require.InDelta(t, want.inputUSDPerMillion, got.Ratio/ratio.MilliTokensUsd, 1e-12)
			require.InDelta(t, want.cachedUSDPerMillion, got.CachedInputRatio/ratio.MilliTokensUsd, 1e-12)
			require.InDelta(t, want.outputUSDPerMillion, got.Ratio*got.CompletionRatio/ratio.MilliTokensUsd, 1e-12)
			require.Equal(t, want.contextLength, got.ContextLength)
			require.Equal(t, want.maxOutputTokens, got.MaxOutputTokens)
			require.NotEmpty(t, got.Description)
		})
	}
}

// TestCurrentGroqNonTokenPricing checks audio units and unquoted legacy rates using t and returns no value.
func TestCurrentGroqNonTokenPricing(t *testing.T) {
	t.Parallel()

	whisper, ok := ModelRatios["whisper-large-v3"]
	require.True(t, ok)
	require.NotNil(t, whisper.Audio)
	require.InDelta(t, 0.111/3600, whisper.Audio.UsdPerSecond, 1e-12)
	require.Equal(t, "seconds", whisper.Audio.InputUnit)
	require.EqualValues(t, 3600, whisper.Audio.InputPriceQuantity)
	require.EqualValues(t, 10, whisper.Audio.MinimumBillableSeconds)

	whisperTurbo, ok := ModelRatios["whisper-large-v3-turbo"]
	require.True(t, ok)
	require.NotNil(t, whisperTurbo.Audio)
	require.InDelta(t, 0.04/3600, whisperTurbo.Audio.UsdPerSecond, 1e-12)
	require.Equal(t, "seconds", whisperTurbo.Audio.InputUnit)
	require.EqualValues(t, 3600, whisperTurbo.Audio.InputPriceQuantity)
	require.EqualValues(t, 10, whisperTurbo.Audio.MinimumBillableSeconds)

	require.InDelta(t, 40.0, ModelRatios["canopylabs/orpheus-arabic-saudi"].Ratio/ratio.MilliTokensUsd, 1e-12)
	require.InDelta(t, 22.0, ModelRatios["canopylabs/orpheus-v1-english"].Ratio/ratio.MilliTokensUsd, 1e-12)

	for modelID, price := range map[string]float64{
		"canopylabs/orpheus-arabic-saudi": 40,
		"canopylabs/orpheus-v1-english":   22,
	} {
		audio := ModelRatios[modelID].Audio
		require.NotNil(t, audio)
		require.Equal(t, "characters", audio.InputUnit)
		require.EqualValues(t, 1_000_000, audio.InputPriceQuantity)
		require.InDelta(t, price, audio.InputPriceUsd, 1e-12)
	}

	for _, modelID := range []string{"groq/compound", "groq/compound-mini", "minimaxai/minimax-m2.7", "meta-models/muse-spark-open"} {
		require.Zero(t, ModelRatios[modelID].Ratio)
	}
}

func TestSafeguardCapabilities(t *testing.T) {
	t.Parallel()

	safeguard := ModelRatios["openai/gpt-oss-safeguard-20b"]
	require.Contains(t, safeguard.SupportedFeatures, "web_search")
	require.Contains(t, safeguard.SupportedFeatures, "structured_outputs")
	require.Equal(t, []string{"low", "medium", "high"}, safeguard.SupportedReasoningEfforts)
}
