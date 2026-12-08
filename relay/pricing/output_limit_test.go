package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// TestDefaultMaxOutputTokens pins the gateway-wide omitted-limit policy:
// min(model maximum output, DEFAULT_MAX_TOKEN), with the channel config read
// before the provider catalog, max_output_tokens preferred over max_tokens in
// the catalog, and DEFAULT_MAX_TOKEN for an unknown model.
func TestDefaultMaxOutputTokens(t *testing.T) {
	t.Parallel()
	below := config.DefaultMaxToken / 2
	provider := &cwMockAdaptor{m: map[string]adaptor.ModelConfig{
		"small-output": {Ratio: 1, MaxOutputTokens: int32(below), MaxTokens: 1_000_000, ContextLength: 8192},
		"large-output": {Ratio: 1, MaxOutputTokens: 128000, ContextLength: 200000},
		"tokens-only":  {Ratio: 1, MaxTokens: int32(below)},
	}}
	cases := []struct {
		name        string
		model       string
		configs     map[string]model.ModelConfigLocal
		provider    adaptor.Adaptor
		wantDefault int
		wantContext int
	}{
		{name: "catalog_below_default", model: "small-output", provider: provider, wantDefault: below, wantContext: 8192},
		{name: "catalog_above_default", model: "large-output", provider: provider, wantDefault: config.DefaultMaxToken, wantContext: 200000},
		{name: "catalog_max_tokens_fallback", model: "tokens-only", provider: provider, wantDefault: below},
		{name: "channel_config_first", model: "large-output", provider: provider,
			configs: map[string]model.ModelConfigLocal{"large-output": {Ratio: 1, MaxTokens: 100}}, wantDefault: 100, wantContext: 200000},
		{name: "channel_config_pricing_only", model: "small-output", provider: provider,
			configs: map[string]model.ModelConfigLocal{"small-output": {Ratio: 2}}, wantDefault: below, wantContext: 8192},
		{name: "unknown_model", model: "unlisted", provider: provider, wantDefault: config.DefaultMaxToken},
		{name: "no_provider", model: "unlisted", wantDefault: config.DefaultMaxToken},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now().UTC()
			require.Equal(t, tc.wantDefault, DefaultMaxOutputTokens(tc.model, tc.configs, tc.provider, at))
			_, contextLength := ModelOutputLimits(tc.model, tc.configs, tc.provider, at)
			require.Equal(t, tc.wantContext, contextLength)
		})
	}
	require.Equal(t, config.DefaultMaxToken, DefaultMaxTokensFor(0))
	require.Equal(t, config.DefaultMaxToken, DefaultMaxTokensFor(config.DefaultMaxToken+1))
	require.Equal(t, 1, DefaultMaxTokensFor(1))
}
