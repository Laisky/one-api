package mistral_test

import (
	"encoding/json"
	"testing"

	"github.com/Laisky/one-api/relay/adaptor/mistral"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/model"
	"github.com/stretchr/testify/require"
)

// TestDecemberHostedCatalog verifies the exact native IDs, USD/M token tariff,
// model limits, and multimodal tool request conversion without provider calls.
func TestDecemberHostedCatalog(t *testing.T) {
	cases := []struct {
		id                    string
		input, cached, output float64
		ceiling               int32
	}{
		{"mistral-5-nano", .105, .0125, .30, 256_000},
		{"mistral-5-0-nano", .105, .0125, .30, 256_000},
		{"mistral-5-flash", .21, .025, .60, 256_000},
		{"mistral-5-0-flash", .21, .025, .60, 256_000},
		{"zai-glm-5-4", 1.40, .18, 4.40, 128_000},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			a := &mistral.Adaptor{}
			cfg := a.GetDefaultModelPricing()[tc.id]
			require.Contains(t, a.GetModelList(), tc.id)
			require.InDelta(t, tc.input, a.GetModelRatio(tc.id)/ratio.MilliTokensUsd, 1e-12)
			require.InDelta(t, tc.cached, cfg.CachedInputRatio/ratio.MilliTokensUsd, 1e-12)
			require.InDelta(t, tc.output, a.GetModelRatio(tc.id)*a.GetCompletionRatio(tc.id)/ratio.MilliTokensUsd, 1e-12)
			require.EqualValues(t, 1_000_000, cfg.ContextLength)
			require.Equal(t, tc.ceiling, cfg.MaxOutputTokens)
			require.Equal(t, []string{"text", "image"}, cfg.InputModalities)
			require.Empty(t, cfg.SupportedReasoningEfforts)
			var req model.GeneralOpenAIRequest
			require.NoError(t, json.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/image.png"}},{"type":"text","text":"Describe it"}]}],"tools":[{"type":"function","function":{"name":"record","parameters":{"type":"object"}}}],"tool_choice":"auto"}`), &req))
			req.Model = tc.id
			converted, err := a.ConvertRequest(nil, 0, &req)
			require.NoError(t, err)
			encoded, err := json.Marshal(converted)
			require.NoError(t, err)
			var wire map[string]any
			require.NoError(t, json.Unmarshal(encoded, &wire))
			require.Equal(t, tc.id, wire["model"])
			require.Contains(t, string(encoded), "https://example.com/image.png")
			require.Contains(t, string(encoded), "record")
		})
	}
}
