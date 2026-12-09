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
	const small, large, channel = 32, 128000, 100
	provider := &cwMockAdaptor{m: map[string]adaptor.ModelConfig{
		"small-output": {Ratio: 1, MaxOutputTokens: small, MaxTokens: 1_000_000, ContextLength: 8192},
		"large-output": {Ratio: 1, MaxOutputTokens: large, ContextLength: 200000},
		"tokens-only":  {Ratio: 1, MaxTokens: small},
	}}
	cases := []struct {
		name        string
		model       string
		configs     map[string]model.ModelConfigLocal
		provider    adaptor.Adaptor
		wantMaximum int
		wantContext int
	}{
		{name: "catalog_below_default", model: "small-output", provider: provider, wantMaximum: small, wantContext: 8192},
		{name: "catalog_above_default", model: "large-output", provider: provider, wantMaximum: large, wantContext: 200000},
		{name: "catalog_max_tokens_fallback", model: "tokens-only", provider: provider, wantMaximum: small},
		{name: "channel_config_first", model: "large-output", provider: provider,
			configs: map[string]model.ModelConfigLocal{"large-output": {Ratio: 1, MaxTokens: channel}}, wantMaximum: channel, wantContext: 200000},
		{name: "channel_config_pricing_only", model: "small-output", provider: provider,
			configs: map[string]model.ModelConfigLocal{"small-output": {Ratio: 2}}, wantMaximum: small, wantContext: 8192},
		{name: "unknown_model", model: "unlisted", provider: provider},
		{name: "no_provider", model: "unlisted"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Now().UTC()
			wantDefault := config.DefaultMaxToken
			if tc.wantMaximum > 0 {
				wantDefault = min(tc.wantMaximum, wantDefault)
			}
			require.Equal(t, wantDefault, DefaultMaxOutputTokens(tc.model, tc.configs, tc.provider, at))
			maximum, contextLength := ModelOutputLimits(tc.model, tc.configs, tc.provider, at)
			require.Equal(t, tc.wantMaximum, maximum)
			require.Equal(t, tc.wantContext, contextLength)
		})
	}
	require.Equal(t, config.DefaultMaxToken, DefaultMaxTokensFor(0))
	require.Equal(t, config.DefaultMaxToken, DefaultMaxTokensFor(config.DefaultMaxToken+1))
	require.Equal(t, 1, DefaultMaxTokensFor(1))
}
