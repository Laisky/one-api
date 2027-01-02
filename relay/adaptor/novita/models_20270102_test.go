package novita_test

import (
	"github.com/Laisky/one-api/relay/adaptor/novita"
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
		{"tencent/hy4", 0.834, 0.042, 2.501},
		{"deepseek/deepseek-v4.1-flash-1214", 0.3, 0.006, 1.2},
		{"zai-org/glm-5.3-flash-z-ai", 0.15, 0.03, 0.5},
		{"zai-org/glm-5.4", 1.4, 0.26, 4.4},
		{"inclusionai/ling-3.3-flash", 0.35, 0.035, 1.4},
		{"qwen/qwen4-35b-a3b", 0.057, 0.02, 0.339},
		{"stepfun/step-5", 1, 0.1, 2.7},
	} {
		cfg, ok := novita.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, novita.ModelList, tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}
