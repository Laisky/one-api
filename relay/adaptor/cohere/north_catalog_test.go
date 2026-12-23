package cohere_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/cohere"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// TestNorthCatalogAndChat verifies discovery, free API rates, and native v2 chat
// conversion with t; it returns nothing and makes no live provider requests.
func TestNorthCatalogAndChat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		id, wire        string
		context, output int32
		features        []string
	}{
		// Historical gateway spellings stay in the catalog for existing channel
		// mappings but are sent upstream as Cohere's published dotted IDs.
		{"north-mini-code-1-0", "north-mini-code-1.0", 256000, 64000, []string{"tools", "json_mode", "structured_outputs", "reasoning"}},
		{"north-mini-code-1.0", "north-mini-code-1.0", 256000, 64000, []string{"tools", "json_mode", "structured_outputs", "reasoning"}},
		{"north-small-translate-1-0", "north-small-translate-1.0", 16000, 16000, nil},
		{"north-small-translate-1.0", "north-small-translate-1.0", 16000, 16000, nil},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			a := &cohere.Adaptor{}
			require.Contains(t, a.GetModelList(), tc.id)
			cfg, exists := a.GetDefaultModelPricing()[tc.id]
			require.True(t, exists)
			require.Zero(t, a.GetModelRatio(tc.id))
			require.Equal(t, tc.context, cfg.ContextLength)
			require.Equal(t, tc.output, cfg.MaxOutputTokens)
			require.Equal(t, []string{"text"}, cfg.InputModalities)
			require.Equal(t, tc.features, cfg.SupportedFeatures)
			require.Empty(t, cfg.SupportedReasoningEfforts)
			require.Contains(t, cfg.Description, "rate limits")
			converted, err := a.ConvertRequest(nil, 0, &model.GeneralOpenAIRequest{
				Model: tc.id, MaxTokens: 123,
				Messages: []model.Message{{Role: "user", Content: "Translate hello to French."}},
			})
			require.NoError(t, err)
			encoded, err := json.Marshal(converted)
			require.NoError(t, err)
			var payload map[string]any
			require.NoError(t, json.Unmarshal(encoded, &payload))
			require.Equal(t, tc.wire, payload["model"])
			require.Equal(t, []any{map[string]any{"role": "user", "content": "Translate hello to French."}}, payload["messages"])
			require.Equal(t, float64(123), payload["max_tokens"])
			url, err := a.GetRequestURL(&meta.Meta{BaseURL: "https://api.cohere.com", ActualModelName: tc.id})
			require.NoError(t, err)
			require.Equal(t, "https://api.cohere.com/v2/chat", url)
		})
	}
}
