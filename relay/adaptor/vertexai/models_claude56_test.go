package vertexai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	vertexaiClaude "github.com/Laisky/one-api/relay/adaptor/vertexai/claude"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
)

// TestClaude56VertexPublicCatalog verifies discovery, subadapter selection,
// global list pricing (Google partner-model pricing, 2026-12-21) and the
// Vertex feature profile for the Claude 5.6 models. It takes a test handle and
// returns nothing; no cloud credentials are required.
func TestClaude56VertexPublicCatalog(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id                              string
		input, output, read, five, hour float64
	}{
		{"claude-opus-5-6", 4, 20, .2, 5, 8},
		{"claude-sonnet-5-6", 2, 10, .1, 2.5, 4},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			a := &Adaptor{}
			require.Contains(t, a.GetModelList(), tc.id)
			require.Contains(t, vertexaiClaude.ModelList, tc.id)
			require.IsType(t, &vertexaiClaude.Adaptor{}, GetAdaptor(tc.id))
			require.False(t, a.RequiresOperatorTariff(tc.id), "Google publishes a global tariff")
			config, ok := a.GetDefaultModelPricing()[tc.id]
			require.True(t, ok)
			require.InDelta(t, tc.input*ratio.MilliTokensUsd, a.GetModelRatio(tc.id), 1e-12)
			require.InDelta(t, tc.output*ratio.MilliTokensUsd, config.Ratio*a.GetCompletionRatio(tc.id), 1e-12)
			require.InDelta(t, tc.read*ratio.MilliTokensUsd, config.CachedInputRatio, 1e-12)
			require.InDelta(t, tc.five*ratio.MilliTokensUsd, config.CacheWrite5mRatio, 1e-12)
			require.InDelta(t, tc.hour*ratio.MilliTokensUsd, config.CacheWrite1hRatio, 1e-12)
			require.EqualValues(t, 1000000, config.ContextLength)
			require.EqualValues(t, 128000, config.MaxOutputTokens)
			require.ElementsMatch(t, []string{"tools", "reasoning"}, config.SupportedFeatures)
			require.Contains(t, anthropic.ModelRatios[tc.id].SupportedFeatures, "web_search", "the native profile is not mutated")

			requestMeta := &meta.Meta{ActualModelName: tc.id, BaseURL: "https://aiplatform.googleapis.com"}
			requestMeta.Config.VertexAIProjectID = "catalog-test-project"
			requestMeta.Config.Region = "global"
			url, err := a.GetRequestURL(requestMeta)
			require.NoError(t, err)
			require.Equal(t, "https://aiplatform.googleapis.com/v1/projects/catalog-test-project/locations/global/publishers/anthropic/models/"+tc.id+":rawPredict", url)
		})
	}
}
