package openai

import (
	"testing"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/stretchr/testify/require"
)

func TestReview651CyberNativeOnlySharedCatalog(t *testing.T) {
	const id = "gpt-6.2-cyber"
	foreign := &Adaptor{ChannelType: channeltype.OpenAICompatible}
	require.NotContains(t, foreign.GetDefaultModelPricing(), id)
	require.NotContains(t, foreign.GetModelList(), id)
	require.True(t, foreign.RequiresOperatorTariff(" GPT-6.2-CYBER "))
	native := &Adaptor{ChannelType: channeltype.OpenAI}
	require.Contains(t, native.GetDefaultModelPricing(), id)
	require.NotContains(t, native.GetGlobalFallbackModelPricing(), id)
	require.False(t, native.RequiresOperatorTariff(id))
	require.False(t, foreign.RequiresOperatorTariff("gpt-6.2-astra"))
}
