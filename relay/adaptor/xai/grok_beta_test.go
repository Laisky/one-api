package xai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGrokBetaCatalogAndPrices verifies the documented current promotional
// prices, inclusive 256K threshold and modality/capability metadata.
func TestGrokBetaCatalogAndPrices(t *testing.T) {
	t.Parallel()
	name := adaptor.XAIGrok5BetaModel
	a := &Adaptor{}
	require.Contains(t, a.GetModelList(), name)
	c, ok := a.GetDefaultModelPricing()[name]
	require.True(t, ok)
	require.EqualValues(t, 576_000, c.ContextLength)
	require.EqualValues(t, 128_000, c.MaxOutputTokens)
	require.Equal(t, []string{"text", "image"}, c.InputModalities)
	require.Equal(t, []string{"text"}, c.OutputModalities)
	require.Equal(t, []string{"low", "medium", "high", "max"}, c.SupportedReasoningEfforts)
	require.Equal(t, "medium", c.DefaultReasoningEffort)
	require.Contains(t, c.Description, "selected enterprise")
	require.Empty(t, c.TimeWindows, "there is no published beta end date")
	require.Len(t, c.Tiers, 1)
	for _, tc := range []struct {
		tokens               int
		input, cache, output float64
		threshold            int
	}{
		{255_999, 1, .1, 3, 0}, {256_000, 2, .2, 6, 256_000}, {576_000, 2, .2, 6, 256_000},
	} {
		e := pricing.ResolveEffectivePricingFromConfig(tc.tokens, c)
		require.InDelta(t, tc.input*ratio.MilliTokensUsd, e.InputRatio, 1e-12)
		require.InDelta(t, tc.cache*ratio.MilliTokensUsd, e.CachedInputRatio, 1e-12)
		require.InDelta(t, tc.output*ratio.MilliTokensUsd, e.OutputRatio, 1e-12)
		require.Equal(t, tc.threshold, e.AppliedTierThreshold)
	}
}

// TestGrokBetaGlobalEndpoint keeps existing and custom channel URLs intact.
func TestGrokBetaGlobalEndpoint(t *testing.T) {
	t.Parallel()
	a := &Adaptor{}
	for _, tc := range []struct{ name, base, want string }{
		{adaptor.XAIGrok5BetaModel, "https://api.x.ai", "https://api.grok.com/v1/responses"},
		{adaptor.XAIGrok5BetaModel, "https://api.x.ai/v1/", "https://api.grok.com/v1/responses"},
		{adaptor.XAIGrok5BetaModel, "https://api.grok.com/v1", "https://api.grok.com/v1/responses"},
		{adaptor.XAIGrok5BetaModel, "https://proxy.example.invalid/v1", "https://proxy.example.invalid/v1/responses"},
		{"grok-4.7", "https://api.x.ai", "https://api.x.ai/v1/responses"},
	} {
		got, err := a.GetRequestURL(&meta.Meta{Mode: relaymode.ResponseAPI, ChannelType: channeltype.XAI, ActualModelName: tc.name, BaseURL: tc.base, RequestURLPath: "/v1/responses"})
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
}
