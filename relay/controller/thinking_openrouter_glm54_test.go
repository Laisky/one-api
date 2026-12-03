package controller

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestOpenRouterGLM54ThinkingWire checks catalog metadata and the outgoing
// reasoning controls for the explicit and rolling model IDs. t is the test
// handle; the test sends no inference requests.
func TestOpenRouterGLM54ThinkingWire(t *testing.T) {
	a := &openrouter.Adaptor{}
	catalog := a.GetDefaultModelPricing()
	for _, id := range []string{"z-ai/glm-5.4", "~z-ai/glm-latest"} {
		t.Run(id, func(t *testing.T) {
			meta := &metalib.Meta{ActualModelName: id, ChannelType: channeltype.OpenRouter, APIType: channeltype.ToAPIType(channeltype.OpenRouter)}
			for _, tc := range []struct {
				name, query string
				body, want  *string
				enabled     bool
			}{
				{"default", "thinking=true", nil, stringPtr("high"), true},
				{"query_effort", "thinking=true&reasoning_effort=low", nil, stringPtr("low"), true},
				{"body_precedence", "thinking=true&reasoning_effort=low", stringPtr("max"), stringPtr("max"), true},
				{"no_opt_in", "", nil, nil, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx.Request = httptest.NewRequest("POST", "/v1/chat/completions?"+tc.query, nil)
					chat := &relaymodel.GeneralOpenAIRequest{Model: id, ReasoningEffort: tc.body}
					applyThinkingQueryToChatRequest(ctx, chat, meta)
					converted, err := a.ConvertRequest(ctx, relaymode.ChatCompletions, chat)
					require.NoError(t, err)
					raw, err := json.Marshal(converted)
					require.NoError(t, err)
					var wire struct {
						Model            string  `json:"model"`
						ReasoningEffort  *string `json:"reasoning_effort"`
						IncludeReasoning *bool   `json:"include_reasoning"`
					}
					require.NoError(t, json.Unmarshal(raw, &wire))
					require.Equal(t, id, wire.Model)
					require.Equal(t, tc.want, wire.ReasoningEffort)
					if tc.enabled {
						require.NotNil(t, wire.IncludeReasoning)
						require.True(t, *wire.IncludeReasoning)
					} else {
						require.Nil(t, wire.IncludeReasoning)
					}

					ctx.Request = httptest.NewRequest("POST", "/v1/responses?"+tc.query, nil)
					resp := &openai.ResponseAPIRequest{Model: id}
					if tc.body != nil {
						resp.Reasoning = &relaymodel.OpenAIResponseReasoning{Effort: tc.body}
					}
					applyThinkingQueryToResponseRequest(ctx, resp, meta)
					if tc.want == nil {
						require.Nil(t, resp.Reasoning)
					} else {
						require.NotNil(t, resp.Reasoning)
						require.Equal(t, tc.want, resp.Reasoning.Effort)
					}
				})
			}
			t.Run("catalog", func(t *testing.T) {
				require.Contains(t, a.GetModelList(), id)
				require.Equal(t, []string{"max", "high", "low"}, catalog[id].SupportedReasoningEfforts)
				require.Equal(t, "max", catalog[id].DefaultReasoningEffort)
			})
		})
	}
}
