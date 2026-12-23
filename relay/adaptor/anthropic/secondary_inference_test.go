package anthropic

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// permittedFallbackModels lists the models that Anthropic may retry a refused request on,
// by requested model. Read on 2026-12-22:
// https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback/reference/fallback-models
var permittedFallbackModels = map[string][]string{
	"claude-fable-5-2":  {"claude-fable-5-1", "claude-opus-5", "claude-opus-4-8"},
	"claude-fable-5-1":  {"claude-opus-5", "claude-opus-4-8"},
	"claude-fable-5":    {"claude-opus-5", "claude-opus-4-8"},
	"claude-opus-5-6":   {"claude-opus-5-5", "claude-opus-5", "claude-opus-4-8"},
	"claude-opus-5-5":   {"claude-opus-5", "claude-opus-4-8"},
	"claude-opus-5":     {"claude-opus-4-8"},
	"claude-sonnet-5-6": {"claude-sonnet-5-5", "claude-sonnet-5"},
	"claude-sonnet-5-5": {"claude-sonnet-5"},
}

// TestDefaultFallbackReservesTheCostliestModel proves that fallbacks "default", which
// retries once on a model that Anthropic picks, reserves a permitted model that no other
// permitted one exceeds in price, for input, cache writes and output alike. A cache read
// costs less than any of them and is not assumed.
func TestDefaultFallbackReservesTheCostliestModel(t *testing.T) {
	require.Len(t, defaultFallbackModels, len(permittedFallbackModels))
	for requested, permitted := range permittedFallbackModels {
		attempts := InspectRequestedInference(requested, []byte(`{"fallbacks":"default"}`)).Fallbacks
		require.Len(t, attempts, 1, requested)
		require.Contains(t, permitted, attempts[0].Model, requested)
		reserved := ModelRatios[attempts[0].Model]
		for _, other := range permitted {
			price, listed := ModelRatios[other]
			require.True(t, listed, other)
			require.GreaterOrEqual(t, reserved.Ratio, price.Ratio, "%s: %s", requested, other)
			require.GreaterOrEqual(t, reserved.CacheWrite5mRatio, price.CacheWrite5mRatio, "%s: %s", requested, other)
			require.GreaterOrEqual(t, reserved.CacheWrite1hRatio, price.CacheWrite1hRatio, "%s: %s", requested, other)
			require.GreaterOrEqual(t, reserved.Ratio*reserved.CompletionRatio, price.Ratio*price.CompletionRatio, "%s: %s", requested, other)
		}
	}
}
