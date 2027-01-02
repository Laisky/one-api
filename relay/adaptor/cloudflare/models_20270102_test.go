package cloudflare_test

import (
	"github.com/Laisky/one-api/relay/adaptor/cloudflare"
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
		{"@cf/deepseek-ai/deepseek-v4.1-flash-1214", 0.3, 0.006, 1.2},
	} {
		cfg, ok := cloudflare.ModelRatios[tc.id]
		require.True(t, ok, tc.id)
		require.Contains(t, (&cloudflare.Adaptor{}).GetModelList(), tc.id)
		require.InDelta(t, tc.input, cfg.Ratio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.cache, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
		require.InDelta(t, tc.output, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, tc.id)
	}
}
