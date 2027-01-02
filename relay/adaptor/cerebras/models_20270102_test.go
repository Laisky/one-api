package cerebras_test

import (
	"github.com/Laisky/one-api/relay/adaptor/cerebras"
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
		{"inkling-2-small", 0.19, 0, 1.5},
	} {
		cfg, ok := cerebras.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, (&cerebras.Adaptor{}).GetModelList(), tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}
