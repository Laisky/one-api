package geminiOpenaiCompatible_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/gemini"
	compatible "github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
)

// TestHeliumChannelDiscovery keeps the relay's advertised limits and tools
// aligned with the actual transport, without altering shared Developer rates.
func TestHeliumChannelDiscovery(t *testing.T) {
	const name = compatible.GeminiHeliumModel
	native := &gemini.Adaptor{}
	dev := native.GetDefaultModelPricing()[name]
	chat := compatible.ModelRatios[name]
	vertex := (&vertexai.Adaptor{}).GetDefaultModelPricing()[name]
	require.NotContains(t, dev.SupportedFeatures, "web_search")
	require.Empty(t, native.DefaultToolingConfigForModel(name).Pricing)
	require.NotContains(t, chat.SupportedFeatures, "web_search")
	require.Contains(t, compatible.GeminiToolingDefaultsForModel(name).Pricing, "web_search")
	require.EqualValues(t, 65536, chat.MaxOutputTokens)
	require.EqualValues(t, 65536, dev.MaxOutputTokens)
	require.EqualValues(t, 32768, vertex.MaxOutputTokens)
	require.Equal(t, chat.Ratio, dev.Ratio)
	require.Equal(t, chat.CompletionRatio, vertex.CompletionRatio)
	require.Equal(t, chat.CachedInputRatio, vertex.CachedInputRatio)
}
