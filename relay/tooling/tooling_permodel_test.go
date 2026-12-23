package tooling

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// perModelToolingStub implements ToolingDefaultsForModelProvider so we can assert
// that buildToolPolicy threads the request model name into per-model resolution.
type perModelToolingStub struct {
	adaptor.Adaptor
	gotModel string
}

func (s *perModelToolingStub) DefaultToolingConfigForModel(model string) adaptor.ChannelToolConfig {
	s.gotModel = model
	return adaptor.ChannelToolConfig{
		Pricing: map[string]adaptor.ToolPricingConfig{
			"web_search": {UsdPerCall: 0.014},
		},
	}
}

// TestBuildToolPolicy_PrefersPerModelToolingDefaults verifies the policy builder
// prefers a provider's per-model tooling defaults and passes the model name through.
func TestBuildToolPolicy_PrefersPerModelToolingDefaults(t *testing.T) {
	stub := &perModelToolingStub{}
	policy := buildToolPolicy(t.Context(), nil, stub, "gemini-3.1-pro-preview")
	require.Equal(t, "gemini-3.1-pro-preview", stub.gotModel,
		"model name must be threaded to the per-model tooling resolver")
	require.Equal(t, int64(math.Ceil(0.014*float64(ratio.QuotaPerUsd))), policy.prices["web_search"].quota)
}

// TestToolPolicySpellingsTakeTheDearerPrice proves that two spellings of one tool in the
// channel's price list always cost the dearer price, which still replaces the provider's.
func TestToolPolicySpellingsTakeTheDearerPrice(t *testing.T) {
	channel := &model.Channel{}
	require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{
		"web_search": {QuotaPerCall: 5}, "Web_Search": {QuotaPerCall: 9}, "WEB_SEARCH": {QuotaPerCall: 7},
	}}))
	for range 64 { // map order differs from one range to the next
		policy := buildToolPolicy(t.Context(), channel, &perModelToolingStub{}, "any")
		require.Equal(t, toolPrice{quota: 9, operator: true}, policy.prices["web_search"])
	}
}

// TestGeminiWebSearchPricingIsPerModel locks in the billing fix: Gemini 3.x grounded
// web search is $14/1K queries while Gemini 2.5 and earlier remain $35/1K.
func TestGeminiWebSearchPricingIsPerModel(t *testing.T) {
	a := &gemini.Adaptor{}

	policy3x := buildToolPolicy(t.Context(), nil, a, "gemini-3.1-pro-preview")
	policy25 := buildToolPolicy(t.Context(), nil, a, "gemini-2.5-flash")

	want3x := int64(math.Ceil(14.0 / 1000.0 * float64(ratio.QuotaPerUsd)))
	want25 := int64(math.Ceil(35.0 / 1000.0 * float64(ratio.QuotaPerUsd)))

	require.Equal(t, want3x, policy3x.prices["web_search"].quota, "Gemini 3.x web_search should bill $14/1K queries")
	require.Equal(t, want25, policy25.prices["web_search"].quota, "Gemini 2.5 web_search should bill $35/1K queries")
	require.Less(t, policy3x.prices["web_search"].quota, policy25.prices["web_search"].quota,
		"Gemini 3.x web search must be cheaper than 2.5")
}
