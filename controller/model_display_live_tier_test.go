package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestGetModelsDisplayVertexLiveTierPrices checks that the public catalog
// quotes both the base bound and the authored tier for a Live-only Vertex model.
func TestGetModelsDisplayVertexLiveTierPrices(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	const name = liveVertexOperatorAudioModel
	ch := createDisplayChannel(t, "vertex-live-tier-price", channeltype.VertextAI, name, "public", nil)
	config := fmt.Sprintf(`{%q:{"ratio":1,"audio":{"prompt_ratio":2,"completion_ratio":2},"tiers":[{"input_token_threshold":50,"ratio":1,"completion_ratio":10}]}}`, name)
	require.NoError(t, model.DB.Model(ch).Update("model_configs", config).Error)
	catalog := fetchModelsDisplay(t, 0, "").Data
	key := channeltype.IdToName(ch.Type) + ":" + ch.Name
	require.Contains(t, catalog, key)
	require.Contains(t, catalog[key].Models, name)
	display := catalog[key].Models[name]
	// 500,000 quota per USD: 1 quota/token is USD 2 per million.
	require.Equal(t, 2.0, display.InputPrice)
	require.Equal(t, 8.0, display.OutputPrice, "below the tier, text output uses a 2×2 audio rate")
	require.Equal(t, "audio_output", display.TextOutputUpperBoundBasis)
	require.Len(t, display.Tiers, 1)
	tier := display.Tiers[0]
	require.Equal(t, 50, tier.InputTokenThreshold)
	require.Equal(t, 2.0, tier.InputPrice)
	require.Equal(t, 20.0, tier.OutputPrice, "the tier quotes the authored text rate, not the audio bound")
	require.Empty(t, tier.TextOutputUpperBoundBasis, "an authored tariff is not an estimate")
}
