package vertexai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGeminiEmbeddingURLNamesAServingLocation checks that an embedding request and its
// token count go to a location that serves the model, inside the geography of the
// channel's region.
func TestGeminiEmbeddingURLNamesAServingLocation(t *testing.T) {
	for _, tc := range []struct{ model, region, host, location string }{
		{"gemini-embedding-2", "", "aiplatform.googleapis.com", "global"},
		{"gemini-embedding-2", "global", "aiplatform.googleapis.com", "global"},
		{"gemini-embedding-2", "us-central1", "aiplatform.us.rep.googleapis.com", "us"},
		{"gemini-embedding-2", "us", "aiplatform.us.rep.googleapis.com", "us"},
		{"gemini-embedding-2", "Europe-West4", "aiplatform.eu.rep.googleapis.com", "eu"},
		{"gemini-embedding-2", "eu", "aiplatform.eu.rep.googleapis.com", "eu"},
		{"gemini-embedding-2", "europe-west2", "aiplatform.googleapis.com", "global"},
		{"gemini-embedding-2", "asia-northeast1", "aiplatform.googleapis.com", "global"},
		{"gemini-embedding-001", "", "us-central1-aiplatform.googleapis.com", "us-central1"},
		{"gemini-embedding-001", "global", "us-central1-aiplatform.googleapis.com", "us-central1"},
		{"gemini-embedding-001", "us", "us-central1-aiplatform.googleapis.com", "us-central1"},
		{"gemini-embedding-001", "eu", "europe-west1-aiplatform.googleapis.com", "europe-west1"},
		{"gemini-embedding-001", "asia-northeast1", "asia-northeast1-aiplatform.googleapis.com", "asia-northeast1"},
		{"gemini-embedding-2-preview", "global", "us-central1-aiplatform.googleapis.com", "us-central1"},
		{"gemini-embedding-2-preview", "europe-west4", "europe-west4-aiplatform.googleapis.com", "europe-west4"},
	} {
		t.Run(tc.model+"/"+tc.region, func(t *testing.T) {
			m := &meta.Meta{ActualModelName: tc.model, Mode: relaymode.Embeddings}
			m.Config.Region, m.Config.VertexAIProjectID = tc.region, "p"
			prefix := "https://" + tc.host + "/v1/projects/p/locations/" + tc.location + "/publishers/google/models/" + tc.model
			got, err := new(Adaptor).GetRequestURL(m)
			require.NoError(t, err)
			require.Equal(t, prefix+":batchEmbedContents", got)
			require.Equal(t, prefix+":countTokens", buildGeminiCountTokensURL(m))
			require.InDelta(t, 1, new(Adaptor).ResidencyMultiplier(m), 0, "Google publishes one embedding price")
		})
	}
}
