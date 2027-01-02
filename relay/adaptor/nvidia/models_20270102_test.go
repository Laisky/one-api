package nvidia_test

import (
	"github.com/Laisky/one-api/relay/adaptor/nvidia"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/stretchr/testify/require"
	"testing"
)

// TestJanuary2ModelTariffs verifies newly cataloged IDs and their published
// Standard token tariffs. It accepts a test handle and returns nothing.
func TestJanuary2ModelTariffs(t *testing.T) {
	for _, tc := range []struct {
		id                   string
		input, cache, output float64
	}{
		{"thinkingmachines/inkling-2-small", 0, 0, 0},
		{"thinkingmachines/inkling-2-mini", 0, 0, 0},
		{"poolside/laguna-xs-2.1", 0, 0, 0},
	} {
		cfg, ok := nvidia.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, (&nvidia.Adaptor{}).GetModelList(), tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}
