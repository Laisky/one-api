package azure

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
)

// TestClaude56FoundryCatalog checks that the Foundry Claude list advertises the
// Claude 5.6 deployments at first-party prices and that every listed ID keeps
// an Anthropic tariff. It takes a test handle and returns nothing.
func TestClaude56FoundryCatalog(t *testing.T) {
	t.Parallel()
	a := &Adaptor{}
	pricing := a.GetDefaultModelPricing()
	for _, id := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		require.Contains(t, FoundryClaudeModels, id)
		require.Contains(t, a.GetModelList(), id)
		cfg, ok := pricing[id]
		require.True(t, ok, id)
		native := anthropic.ModelRatios[id]
		require.InDelta(t, native.Ratio, cfg.Ratio, 1e-12)
		require.InDelta(t, native.CompletionRatio, cfg.CompletionRatio, 1e-12)
		require.InDelta(t, native.CachedInputRatio, cfg.CachedInputRatio, 1e-12)
	}
	for _, id := range FoundryClaudeModels {
		_, ok := anthropic.ModelRatios[id]
		require.True(t, ok, "Foundry Claude %s needs an Anthropic tariff", id)
	}
}
