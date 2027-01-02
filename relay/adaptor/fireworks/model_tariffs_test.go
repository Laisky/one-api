package fireworks_test

import (
	"github.com/Laisky/one-api/relay/adaptor/fireworks"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/stretchr/testify/require"
	"testing"
)

// TestModelTariffs verifies newly cataloged IDs and their published
// Standard token tariffs. It accepts a test handle and returns nothing.
func TestModelTariffs(t *testing.T) {
	for _, tc := range []struct {
		id                   string
		input, cache, output float64
	}{
		{"accounts/fireworks/models/kimi-k3p2-flash", 0.3, 0.006, 1.2},
		{"accounts/fireworks/models/deepseek-v4p1-flash-1214", 0.15, 0.003, 0.6},
		{"accounts/fireworks/models/glm-5p4", 1.4, 0.26, 4.4},
		{"accounts/fireworks/models/minimax-m4", 0.8, 0.05, 3.1},
		{"accounts/fireworks/models/inkling-2-mini", 0.15, 0.015, 0.5},
		{"accounts/fireworks/models/ultramarine-1p5-flash", 0.3, 0.03, 1.0},
		{"accounts/fireworks/models/hy4-flash", 0.07, 0.003, 0.281},
		{"accounts/fireworks/models/hy4p1-flash", 0.07, 0.003, 0.281},
		{"accounts/fireworks/models/inkling-2-small", 0.30, 0.03, 1.0},
		{"accounts/fireworks/models/qwen3p8-max", 2.0, 0.25, 6.0},
		{"accounts/fireworks/models/nemotron-3p5-super-vl", 0.20, 0.04, 0.50},
		{"accounts/fireworks/models/qwen4-max", 1.5, 0.075, 4.5},
	} {
		cfg, ok := fireworks.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, (&fireworks.Adaptor{}).GetModelList(), tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}

func TestAddedPriorityTariffs(t *testing.T) {
	for id, multiplier := range map[string]float64{
		"accounts/fireworks/models/inkling-2-small":       1.25,
		"accounts/fireworks/models/qwen3p8-max":           1.5,
		"accounts/fireworks/models/nemotron-3p5-super-vl": 1.5,
	} {
		tier, ok := fireworks.ModelRatios[id].ServiceTiers["priority"]
		require.True(t, ok, id)
		require.InDelta(t, multiplier, tier.Multiplier, 1e-12, id)
	}
}
