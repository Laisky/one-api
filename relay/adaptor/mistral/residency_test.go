package mistral_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/mistral"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestResidencyMultiplierFollowsTheHost verifies which base URLs pay Mistral's regional
// price. A lookalike host, a proxy and another channel type do not state a region.
func TestResidencyMultiplierFollowsTheHost(t *testing.T) {
	t.Parallel()
	for base, want := range map[string]float64{
		"https://api.mistral.ai":               1,
		"https://api.eu.mistral.ai":            1.1,
		"https://api.us.mistral.ai/v1":         1.1,
		" https://API.EU.Mistral.ai.:443/ ":    1.1,
		"https://api.eu.mistral.ai.proxy.test": 1,
		"https://proxy.test/api.eu.mistral.ai": 1,
		"":                                     1,
		"://broken":                            1,
	} {
		require.InDelta(t, want, adaptor.ResidencyMultiplier(&mistral.Adaptor{}, &meta.Meta{ChannelType: channeltype.Mistral, BaseURL: base}), 1e-12, base)
	}
	require.InDelta(t, 1.0, (&mistral.Adaptor{}).ResidencyMultiplier(&meta.Meta{ChannelType: channeltype.OpenAICompatible, BaseURL: "https://api.eu.mistral.ai"}), 1e-12)
	require.InDelta(t, 1.0, (&mistral.Adaptor{}).ResidencyMultiplier(nil), 1e-12)
}
