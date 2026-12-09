package vertexai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
)

// TestVertexAdvertisesLiveModelsWithVertexPrices verifies corroborated Live
// suggestions carry Vertex's own Live tariff (VertexLiveModelConfigs), never
// the Developer API catalog entry, while specialized modes stay unsuggested.
// Parameters: t owns the test assertions. Returns: none.
func TestVertexAdvertisesLiveModelsWithVertexPrices(t *testing.T) {
	t.Parallel()
	a := &Adaptor{}
	models := a.GetModelList()
	require.NotEmpty(t, models)
	live := VertexLiveModelConfigs()
	for _, name := range []string{"gemini-3.8-live", "gemini-live-2.5-flash-native-audio"} {
		require.True(t, adaptor.IsLiveOnlyGoogleModel(name))
		require.Contains(t, a.GetDefaultModelPricing(), name)
		require.Equal(t, live[name], a.GetDefaultModelPricing()[name], "the Vertex Live tariff, not a Developer API price")
	}
	require.Contains(t, models, "gemini-3.8-live")
	// Retiring on 2026-12-13: still priced for existing channels, no longer suggested.
	require.NotContains(t, models, "gemini-live-2.5-flash-native-audio")
	for _, id := range []string{
		"gemini-3.8-live-extended-thinking", "gemini-3.1-flash-live-preview",
		"gemini-3.5-live-translate-preview", "gemini-3.5-transcribe-live",
		"gemini-3.5-transcribe-live-preview",
	} {
		require.NotContains(t, models, id, "specialized or uncorroborated Live modes remain unqualified")
	}
	require.Contains(t, models, "gemini-3.8-flash")
	require.Contains(t, models, "gemini-3.5-flash")
}
