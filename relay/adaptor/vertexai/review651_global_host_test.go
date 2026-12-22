package vertexai

import (
	"github.com/Laisky/one-api/relay/meta"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestReview651GlobalClaudeHost(t *testing.T) {
	for _, tc := range []struct{ name, model, region, base, host, loc string }{
		{"global-opus56", "claude-opus-5-6", "global", "", "aiplatform.googleapis.com", "global"},
		{"global-sonnet56", "claude-sonnet-5-6", "global", "", "aiplatform.googleapis.com", "global"},
		{"existing-opus55", "claude-opus-5-5", "global", "", "aiplatform.googleapis.com", "global"},
		{"regional", "claude-sonnet-5-6", "us", "", "aiplatform.us.rep.googleapis.com", "us"},
		{"custom", "claude-opus-5-6", "global", "https://custom.example.invalid", "custom.example.invalid", "global"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Adaptor{}
			m := &meta.Meta{ActualModelName: tc.model, BaseURL: tc.base}
			m.Config.VertexAIProjectID = "test-project"
			m.Config.Region = tc.region
			url, err := a.GetRequestURL(m)
			require.NoError(t, err)
			require.Equal(t, "https://"+tc.host+"/v1/projects/test-project/locations/"+tc.loc+"/publishers/anthropic/models/"+tc.model+":rawPredict", url)
		})
	}
}
