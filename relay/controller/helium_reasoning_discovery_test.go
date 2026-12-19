package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// TestGeminiCompatibleChatNestedEffortWire checks destination-normalized controls and extension preservation.
func TestGeminiCompatibleChatNestedEffortWire(t *testing.T) {
	const balance int64 = 100_000
	for _, actual := range []string{"gemini-4-hydrogen", "gemini-helium"} {
		for _, requested := range []string{actual, "alias"} {
			for _, enforce := range []bool{false, true} {
				for _, field := range []string{"reasoning", "output_config"} {
					for _, effort := range []string{"low", "minimal"} {
						t.Run(fmt.Sprintf("%s/%s/%t/%s/%s", actual, requested, enforce, field, effort), func(t *testing.T) {
							xaiVideoSetup(t, balance, false)
							before := config.EnforceIncludeUsage
							config.EnforceIncludeUsage = enforce
							t.Cleanup(func() { config.EnforceIncludeUsage = before })
							wires := make(chan map[string]any, 1)
							upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
								var wire map[string]any
								if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
									http.Error(w, "bad fixture", 400)
									return
								}
								select {
								case wires <- wire:
								default:
									http.Error(w, "unexpected second request", 400)
									return
								}
								w.Header().Set("Content-Type", "application/json")
								_, _ = io.WriteString(w, claudeToolPolicyChatJSON)
							}))
							t.Cleanup(upstream.Close)
							old := client.HTTPClient
							client.HTTPClient = upstream.Client()
							t.Cleanup(func() { client.HTTPClient = old })
							body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Hi"}],"max_completion_tokens":128,%q:{"effort":%q},"extra_body":{"min_tokens":3}}`, requested, field, effort)
							c, w, _ := protocolContext(t, channeltype.GeminiOpenAICompatible, actual, "/v1/chat/completions?thinking=true&reasoning_effort=low", body, upstream.URL, balance, 1, false, nil)
							apiErr := RelayTextHelper(c)
							drainCriticalTasks(t)
							require.Nil(t, apiErr)
							require.Equal(t, http.StatusOK, w.Code)
							require.Len(t, wires, 1)
							wire := <-wires
							want := effort
							if actual == "gemini-4-hydrogen" {
								want = "low"
							}
							require.Equal(t, want, wire["reasoning_effort"], "provider body: %v", wire)
							require.NotContains(t, wire, "reasoning")
							require.NotContains(t, wire, "output_config")
							require.EqualValues(t, 3, wire["min_tokens"])
						})
					}
				}
			}
		}
	}
}

// TestClaudeDiscoveryIsNotHostedWebSearch verifies that a web search price cannot enable Claude tool discovery on an incompatible transport.
func TestClaudeDiscoveryIsNotHostedWebSearch(t *testing.T) {
	const balance int64 = 100_000
	for _, flavor := range []string{"regex", "bm25"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", flavor, stream), func(t *testing.T) {
				name := "tool_search_tool_" + flavor
				result := runClaudeToolPolicyCase(t, balance, claudeToolPolicyCase{
					channel: channeltype.GeminiOpenAICompatible, actual: "gemini-helium",
					contentType: "application/json", response: claudeToolPolicyChatJSON,
					payload: claudeToolPolicyPayload(t, stream, []any{map[string]any{"type": name + "_20251119", "name": name}}, nil),
					tooling: &model.ChannelToolingConfig{Whitelist: []string{"tool_search", "web_search"}, Pricing: map[string]model.ToolPricingLocal{"tool_search": {}, "web_search": {QuotaPerCall: 17}}},
				})
				require.Zero(t, result.calls, "discovery reached upstream with body %v", result.bodies)
				require.NotNil(t, result.apiErr)
				require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode)
				require.Contains(t, result.apiErr.Message, "tool_search")
				requireClaudeToolPolicyUntouched(t, result, balance)
			})
		}
	}
	t.Run("compatible-custom-function", func(t *testing.T) {
		result := runClaudeToolPolicyCase(t, balance, claudeToolPolicyCase{
			channel: channeltype.GeminiOpenAICompatible, actual: "gemini-helium",
			contentType: "application/json", response: claudeToolPolicyChatJSON,
			payload: claudeToolPolicyPayload(t, false, []any{map[string]any{"name": "lookup", "input_schema": map[string]any{"type": "object"}}}, nil),
			tooling: &model.ChannelToolingConfig{Whitelist: []string{"tool_search", "web_search"}, Pricing: map[string]model.ToolPricingLocal{"tool_search": {}, "web_search": {QuotaPerCall: 17}}},
		})
		require.Nil(t, result.apiErr)
		require.EqualValues(t, 1, result.calls)
		wire, err := json.Marshal(result.bodies[0]["tools"])
		require.NoError(t, err)
		require.Contains(t, string(wire), "lookup")
		require.NotContains(t, string(wire), "web_search")
	})
}

// TestClaudeDiscoveryLocalReplacement verifies a registered discovery alias is
// lowered into a local function instead of leaking a hosted built-in upstream.
func TestClaudeDiscoveryLocalReplacement(t *testing.T) {
	const balance int64 = 100_000
	const toolType = "tool_search_tool_regex_20251119"
	result := runClaudeToolPolicyCase(t, balance, claudeToolPolicyCase{
		channel: channeltype.GeminiOpenAICompatible, actual: "gemini-helium",
		contentType: "application/json", response: claudeToolPolicyChatJSON,
		payload: claudeToolPolicyPayload(t, false, []any{map[string]any{"type": toolType, "name": "tool_search_tool_regex"}}, nil),
		tooling: &model.ChannelToolingConfig{Whitelist: []string{"tool_search"}, Pricing: map[string]model.ToolPricingLocal{"tool_search": {}}},
		prepare: func(_ *gin.Context) {
			server := &model.MCPServer{Name: "local-discovery", Status: model.MCPServerStatusEnabled, BaseURL: "http://127.0.0.1:1", ToolWhitelist: model.JSONStringSlice{toolType}}
			require.NoError(t, model.DB.Create(server).Error)
			t.Cleanup(func() { require.NoError(t, model.DB.Delete(server).Error) })
			tool := &model.MCPTool{ServerId: server.Id, Name: toolType, Status: 1, InputSchema: `{"type":"object","properties":{}}`}
			require.NoError(t, model.DB.Create(tool).Error)
			t.Cleanup(func() { require.NoError(t, model.DB.Delete(tool).Error) })
		},
	})
	require.Nil(t, result.apiErr)
	require.EqualValues(t, 1, result.calls)
	wire, err := json.Marshal(result.bodies[0]["tools"])
	require.NoError(t, err)
	require.NotContains(t, string(wire), `"input_schema"`)
	require.NotContains(t, string(wire), `"defer_loading"`)
	var tools []struct {
		Type     string `json:"type"`
		Function struct {
			Name       string         `json:"name"`
			Parameters map[string]any `json:"parameters"`
		} `json:"function"`
	}
	require.NoError(t, json.Unmarshal(wire, &tools))
	require.Len(t, tools, 1)
	require.Equal(t, "function", tools[0].Type)
	require.Equal(t, toolType, tools[0].Function.Name)
	require.Equal(t, "object", tools[0].Function.Parameters["type"])
	require.Contains(t, string(wire), toolType)
	require.NotContains(t, string(wire), `"type":"`+toolType+`"`)
	require.NotContains(t, string(wire), "web_search")
	requireClaudeToolPolicyLedger(t, result, balance, 18)
}
