package baiduv2

import (
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/stretchr/testify/require"
	"testing"
)

// TestQianfanHostedModelCatalog checks the exact lowercase hosted model IDs and rates.
func TestQianfanHostedModelCatalog(t *testing.T) {
	t.Parallel()
	for id, rates := range map[string][3]float64{"glm-5.4": {8, 2, 28}, "minimax-m4": {5, .3, 20}} {
		cfg, ok := ModelRatios[id]
		require.True(t, ok)
		require.Contains(t, ModelList, id)
		require.InDelta(t, rates[0], cfg.Ratio/ratio.MilliTokensRmb, 1e-12)
		require.InDelta(t, rates[1], cfg.CachedInputRatio/ratio.MilliTokensRmb, 1e-12)
		require.InDelta(t, rates[2], cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensRmb, 1e-12)
		require.Equal(t, []string{"text"}, cfg.InputModalities)
		require.Empty(t, cfg.SupportedReasoningEfforts)
	}
}
