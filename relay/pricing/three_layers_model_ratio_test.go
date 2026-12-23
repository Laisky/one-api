package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
)

// TestResolveModelRatioAtAllLayers verifies model-ratio precedence and corner cases.
// Parameters: t is the current test handle.
// Returns: nothing; assertions fail the test on mismatch.
func TestResolveModelRatioAtAllLayers(t *testing.T) {
	const modelName = "three-layer-model"
	at := time.Now().UTC()
	setTestGlobalModelConfigs(t, map[string]adaptor.ModelConfig{
		modelName: {Ratio: 0.11},
	})

	provider := &MockAdaptor{
		name: "provider",
		pricing: map[string]adaptor.ModelConfig{
			modelName: {Ratio: 0.22},
		},
	}

	channelOverrides := map[string]float64{modelName: 0.33}
	require.InDelta(t, 0.33, ResolveModelRatioAt(modelName, nil, channelOverrides, provider, at), 1e-12)
	require.InDelta(t, 0.22, ResolveModelRatioAt(modelName, nil, nil, provider, at), 1e-12)
	require.InDelta(t, 0.11, ResolveModelRatioAt(modelName, nil, nil, &MockAdaptor{name: "empty", pricing: map[string]adaptor.ModelConfig{}}, at), 1e-12)

	// Explicit zero override must be respected.
	channelZero := map[string]float64{modelName: 0}
	require.InDelta(t, 0.0, ResolveModelRatioAt(modelName, nil, channelZero, provider, at), 1e-12)

	// Unknown model falls back to built-in default.
	require.InDelta(t, 2.5*billingratio.MilliTokensUsd, ResolveModelRatioAt("unknown-model", nil, nil, nil, at), 1e-12)
}

// TestResolveCompletionRatioAtAllLayers verifies completion-ratio precedence and corner cases.
// Parameters: t is the current test handle.
// Returns: nothing; assertions fail the test on mismatch.
func TestResolveCompletionRatioAtAllLayers(t *testing.T) {
	const modelName = "three-layer-model"
	at := time.Now().UTC()
	setTestGlobalModelConfigs(t, map[string]adaptor.ModelConfig{
		modelName: {CompletionRatio: 1.1},
	})

	provider := &MockAdaptor{
		name: "provider",
		pricing: map[string]adaptor.ModelConfig{
			modelName: {CompletionRatio: 2.2},
		},
	}

	channelOverrides := map[string]float64{modelName: 3.3}
	require.InDelta(t, 3.3, ResolveCompletionRatioAt(modelName, nil, channelOverrides, provider, at), 1e-12)
	require.InDelta(t, 2.2, ResolveCompletionRatioAt(modelName, nil, nil, provider, at), 1e-12)
	require.InDelta(t, 1.1, ResolveCompletionRatioAt(modelName, nil, nil, &MockAdaptor{name: "empty", pricing: map[string]adaptor.ModelConfig{}}, at), 1e-12)

	// Explicit zero override must be respected.
	channelZero := map[string]float64{modelName: 0}
	require.InDelta(t, 0.0, ResolveCompletionRatioAt(modelName, nil, channelZero, provider, at), 1e-12)

	// Unknown model falls back to built-in default.
	require.InDelta(t, 1.0, ResolveCompletionRatioAt("unknown-model", nil, nil, nil, at), 1e-12)
}
