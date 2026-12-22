package mistral

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/billing/ratio"
)

// TestRetiredNamesCostTheirReplacement proves that a retired name is never cheaper than the
// model Mistral answers it with, because Mistral bills at the replacement's price. Prices
// are USD per million tokens. Sources read on 2026-12-22:
// https://docs.mistral.ai/inference/model-lifecycle and https://docs.mistral.ai/models.md
func TestRetiredNamesCostTheirReplacement(t *testing.T) {
	medium, small := [3]float64{1.5, .15, 7.5}, [3]float64{.15, .015, .6}
	require.InDelta(t, medium[2], ModelRatios["mistral-medium-3-5"].Ratio*ModelRatios["mistral-medium-3-5"].CompletionRatio/ratio.MilliTokensUsd, 1e-9)
	require.InDelta(t, small[2], ModelRatios["mistral-small-2603"].Ratio*ModelRatios["mistral-small-2603"].CompletionRatio/ratio.MilliTokensUsd, 1e-9)
	for name, price := range map[string][3]float64{
		"mistral-medium-2508": medium, "magistral-medium-2509": medium, "magistral-medium-latest": medium, "devstral-2512": medium,
		"devstral-medium-2507": medium, "devstral-medium-latest": medium, "devstral-small-latest": medium,
		"pixtral-large-2411": medium, "pixtral-large-latest": medium,
		"mistral-small-2506": small, "devstral-small-2507": small,
	} {
		cfg, listed := ModelRatios[name]
		require.True(t, listed, name)
		require.InDelta(t, price[0], cfg.Ratio/ratio.MilliTokensUsd, 1e-9, name)
		require.InDelta(t, price[1], cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-9, name)
		require.InDelta(t, price[2], cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-9, name)
	}
	for _, name := range []string{"magistral-small-2509", "magistral-small-latest"} {
		require.GreaterOrEqual(t, ModelRatios[name].Ratio/ratio.MilliTokensUsd, small[0], "the replacement of %s is cheaper", name)
	}
}
