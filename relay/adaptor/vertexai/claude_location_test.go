package vertexai

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// claudeLocationMeta returns relay metadata of a Vertex channel without a custom
// base URL for name in region.
func claudeLocationMeta(name, region string) *meta.Meta {
	m := &meta.Meta{OriginModelName: name, ActualModelName: name}
	m.Config.VertexAIProjectID = "location-test-project"
	m.Config.Region = region
	return m
}

// TestClaudeVertexLocations checks the host, the locations segment and the price
// factor of every endpoint type Google documents for Claude. The premium applies
// to Claude 4.5 and later, and models after Sonnet 4.6 have no single-region
// endpoint, so a channel pinned to one region uses the multi-region that contains it.
func TestClaudeVertexLocations(t *testing.T) {
	t.Parallel()
	const global, us, eu = "aiplatform.googleapis.com", "aiplatform.us.rep.googleapis.com", "aiplatform.eu.rep.googleapis.com"
	for _, tc := range []struct {
		model, region, host, location string
		factor                        float64
	}{
		{"claude-opus-5-6", "global", global, "global", 1},
		{"claude-opus-5-6", "", global, "global", 1},
		{"claude-opus-5-6", "us", us, "us", 1.1},
		{"claude-opus-5-6", "eu", eu, "eu", 1.1},
		{"claude-sonnet-5-6", "global", global, "global", 1},
		{"claude-sonnet-5-6", "us", us, "us", 1.1},
		{"claude-opus-5-5", "global", global, "global", 1},
		{"claude-sonnet-5-6", "us-east5", us, "us", 1.1},
		{"claude-sonnet-5-6", "europe-west1", eu, "eu", 1.1},
		{"claude-opus-4-7", "us-central1", us, "us", 1.1},
		{"claude-opus-4-8", "", global, "global", 1},
		{"claude-haiku-5-5", "europe-west4", eu, "eu", 1.1},
		{"claude-sonnet-4-6", "us-east5", "us-east5-aiplatform.googleapis.com", "us-east5", 1.1},
		{"claude-sonnet-4-6", "global", global, "global", 1},
		{"claude-opus-4-6", "eu", eu, "eu", 1.1},
		{"claude-haiku-4-5@20251001", "asia-east1", "asia-east1-aiplatform.googleapis.com", "asia-east1", 1.1},
		{"claude-sonnet-4@20250514", "us-east5", "us-east5-aiplatform.googleapis.com", "us-east5", 1},
		{"claude-3-7-sonnet@20250219", "", "us-central1-aiplatform.googleapis.com", "us-central1", 1},
		// The operator's own tariff for these models already names the endpoint's price.
		{"claude-fable-5-2", "us", us, "us", 1},
		{"gemini-2.0-flash", "us-central1", "us-central1-aiplatform.googleapis.com", "us-central1", 1},
	} {
		t.Run(tc.model+"/"+tc.region, func(t *testing.T) {
			t.Parallel()
			m := claudeLocationMeta(tc.model, tc.region)
			call := "/publishers/anthropic/models/" + tc.model + ":rawPredict"
			if strings.HasPrefix(tc.model, "gemini-") {
				call = "/publishers/google/models/" + tc.model + ":generateContent"
			}
			// A private endpoint or proxy replaces the host, never the location or its price.
			for base, host := range map[string]string{"": tc.host, "https://vertex.example.test/": "vertex.example.test", "https://vertex.example.test": "vertex.example.test"} {
				m.BaseURL = base
				url, err := (&Adaptor{}).GetRequestURL(m)
				require.NoError(t, err)
				require.Equal(t, "https://"+host+"/v1/projects/location-test-project/locations/"+tc.location+call, url)
				require.InDelta(t, tc.factor, adaptor.ResidencyMultiplier(&Adaptor{}, m), 1e-12)
			}
		})
	}
}

// TestVertexEndpointOverrideLocation checks that a price follows the location of an
// operator's endpoint URL, which replaces the one that the gateway builds: the published
// non-global prices of Claude 4.5 and Gemini 3 and later models are 1.1 times the global
// ones. A URL without a location leaves the channel's region in charge.
func TestVertexEndpointOverrideLocation(t *testing.T) {
	t.Parallel()
	const path = "/v1/projects/p/locations/%s/publishers/google/models/m:generateContent"
	regional := "https://us-central1-aiplatform.googleapis.com" + fmt.Sprintf(path, "us-central1")
	multi := "https://aiplatform.eu.rep.googleapis.com" + fmt.Sprintf(path, "EU")
	global := "https://aiplatform.googleapis.com" + fmt.Sprintf(path, "global")
	for _, tc := range []struct {
		model, region, endpoint string
		factor                  float64
	}{
		{"gemini-3.8-flash", "us-central1", "", 1},
		{"gemini-3.8-flash", "", regional, 1.1},
		{"gemini-4-neon", "", multi, 1.1},
		{"gemini-3.8-flash-tts", "", multi, 1.1},
		{"gemini-4-neon", "us", global, 1},
		{"gemini-4-neon", "", "https://proxy.example.test/generate", 1},
		{"gemini-2.5-flash", "", regional, 1},
		{"gemini-3.8-live", "us-central1", regional, 1},
		{"claude-opus-5-6", "", regional, 1.1},
		{"claude-opus-5-6", "us", global, 1},
		{"claude-opus-5-6", "us", "https://proxy.example.test/generate", 1.1},
		{"claude-sonnet-4@20250514", "", regional, 1},
		{"claude-fable-5-2", "", regional, 1},
	} {
		t.Run(tc.model+"/"+tc.endpoint, func(t *testing.T) {
			t.Parallel()
			m := claudeLocationMeta(tc.model, tc.region)
			m.Mode = relaymode.ChatCompletions
			if tc.endpoint != "" {
				m.Config.EndpointURLs = map[string]string{"chat_completions": tc.endpoint}
			}
			require.InDelta(t, tc.factor, adaptor.ResidencyMultiplier(&Adaptor{}, m), 1e-12)
		})
	}
}

// TestClaudeVertexUnservedRegion refuses a single region no multi-region contains:
// the provider has no endpoint there, and another geography would break the
// residency the operator configured.
func TestClaudeVertexUnservedRegion(t *testing.T) {
	t.Parallel()
	for _, region := range []string{"asia-east1", "northamerica-northeast1", "europe-west2", "europe-west6"} {
		_, err := (&Adaptor{}).GetRequestURL(claudeLocationMeta("claude-opus-5-6", region))
		require.ErrorContains(t, err, region)
		require.True(t, adaptor.IsChannelCapabilityRefusal(err), "another channel may serve the model")
	}
}

// TestClaudeVertexProcessingTariffs checks that only the models Vertex serves at
// fast speed carry its price, and that no model carries the Claude API's
// inference_geo price, which Vertex replaces by its endpoint premium.
func TestClaudeVertexProcessingTariffs(t *testing.T) {
	t.Parallel()
	catalog := (&Adaptor{}).GetDefaultModelPricing()
	for _, name := range []string{"claude-opus-5-6", "claude-sonnet-5-6", "claude-opus-5-5", "claude-opus-5", "claude-sonnet-4-6"} {
		cfg, listed := catalog[name]
		require.True(t, listed, name)
		require.Empty(t, cfg.GeoMultipliers, name)
		if name == "claude-opus-5-6" {
			require.EqualValues(t, 2, cfg.ServiceTiers[adaptor.InferenceSpeedFast].Multiplier)
			continue
		}
		require.Empty(t, cfg.ServiceTiers, name)
	}
}
