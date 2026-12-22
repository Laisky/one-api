package controller

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/claudeconformance"
	"github.com/Laisky/one-api/relay/channeltype"
)

// clientUsage returns the usage object a client received in format, buffered or streamed.
func clientUsage(t *testing.T, format claudeWireFormat, stream bool, body string) map[string]any {
	t.Helper()
	var response map[string]json.RawMessage
	switch {
	case !stream:
		require.NoError(t, json.Unmarshal([]byte(body), &response), body)
	case format.name == claudeWireFormats[2].name:
		response = requireResponsesStreamConformance(t, body)
	case format.name == claudeWireFormats[1].name:
		return assembleSDKStream(t, body).Usage
	default:
		report := claudeconformance.ValidateStream([]byte(body))
		require.Empty(t, report.Violations, body)
		return report.Message.Usage
	}
	var usage map[string]any
	require.NoError(t, json.Unmarshal(response["usage"], &usage))
	return usage
}

// TestGatewayToolLoopReportsEveryRound proves the usage a client receives for a request
// whose tools the gateway ran is the sum of all provider rounds, which is what it pays
// for, in every format, from a Claude and from a Chat provider, buffered and streamed.
func TestGatewayToolLoopReportsEveryRound(t *testing.T) {
	claude := func(content, stop, usage string) string {
		return fmt.Sprintf(`{"id":"msg_wire","type":"message","role":"assistant","model":"claude-opus-4-6","content":%s,"stop_reason":%q,"stop_sequence":null,"usage":%s}`, content, stop, usage)
	}
	providers := []struct {
		name     string
		platform claudeWirePlatform
		model    string
		replies  []string
	}{
		{"claude", claudeWireFirstParty, "claude-opus-4-6", []string{
			claude(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use",
				`{"input_tokens":100,"cache_creation_input_tokens":20,"cache_read_input_tokens":30,"cache_creation":{"ephemeral_5m_input_tokens":15,"ephemeral_1h_input_tokens":5},"output_tokens":10,"service_tier":"standard","new_counter":3}`),
			claude(`[{"type":"tool_use","id":"toolu_2","name":"lookup","input":{"q":"b"}}]`, "tool_use",
				`{"input_tokens":1000,"output_tokens":100,"service_tier":null,"new_counter":0.5,"iterations":[{"type":"message","input_tokens":1000,"output_tokens":100}]}`),
			claude(`[{"type":"text","text":"done"}]`, "end_turn",
				`{"input_tokens":200,"cache_creation_input_tokens":0,"cache_read_input_tokens":50,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":0},"output_tokens":7,"service_tier":null,"new_counter":4,"iterations":[{"type":"message","input_tokens":200,"cache_read_input_tokens":50,"output_tokens":7}],"server_tool_use":{"web_search_requests":0}}`),
		}},
		{"chat", claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, "wire-chat", []string{
			chatMCPReply(1, "lookup", `{"prompt_tokens":150,"completion_tokens":10,"total_tokens":160,"prompt_tokens_details":{"cached_tokens":30},"completion_tokens_details":{"reasoning_tokens":4}}`),
			chatMCPReply(2, "lookup", `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`),
			chatMCPReply(3, "", `{"prompt_tokens":250,"completion_tokens":7,"total_tokens":257,"prompt_tokens_details":{"cached_tokens":50},"completion_tokens_details":{"reasoning_tokens":2}}`),
		}},
	}
	for _, provider := range providers {
		for _, format := range claudeWireFormats {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", provider.name, format.name, stream), func(t *testing.T) {
					calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{}})
					members := `,"tools":[{"type":"wire-kb.lookup"}]`
					if format.name == claudeWireFormats[0].name {
						members = `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`
					} else if stream && format.name == claudeWireFormats[1].name {
						members += `,"stream_options":{"include_usage":true}`
					}
					run := runClaudeWire(t, claudeWireCase{platform: provider.platform, format: format, model: provider.model, stream: stream,
						members: members, prepare: admitClaudeMCPAliases("wire-kb.lookup"), replies: provider.replies})
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					require.Len(t, run.rounds, 3)
					require.Len(t, calls.list(), 2)
					usage := clientUsage(t, format, stream, run.client)

					switch log := mcpRoundConsumeLog(t, run); format.name {
					case claudeWireFormats[0].name:
						if provider.name == "claude" {
							require.Equal(t, map[string]any{
								"input_tokens": 1300.0, "cache_creation_input_tokens": 20.0, "cache_read_input_tokens": 80.0, "output_tokens": 117.0,
								"cache_creation": map[string]any{"ephemeral_5m_input_tokens": 15.0, "ephemeral_1h_input_tokens": 5.0},
								"service_tier":   "standard", "new_counter": 7.5, "server_tool_use": map[string]any{"web_search_requests": 0.0},
								"iterations": []any{
									map[string]any{"type": "message", "input_tokens": 1000.0, "output_tokens": 100.0},
									map[string]any{"type": "message", "input_tokens": 200.0, "cache_read_input_tokens": 50.0, "output_tokens": 7.0},
								},
							}, usage)
							return
						}
						require.EqualValues(t, log.CompletionTokens, usage["output_tokens"])
						require.EqualValues(t, 117, usage["output_tokens"])
						require.EqualValues(t, 80, usage["cache_read_input_tokens"])
						require.EqualValues(t, 1320, usage["input_tokens"])
					case claudeWireFormats[1].name:
						require.EqualValues(t, log.PromptTokens, usage["prompt_tokens"])
						require.EqualValues(t, 117, usage["completion_tokens"])
						require.EqualValues(t, usage["prompt_tokens"].(float64)+117, usage["total_tokens"])
						require.EqualValues(t, 80, usage["prompt_tokens_details"].(map[string]any)["cached_tokens"])
						if provider.name == "chat" {
							require.EqualValues(t, 6, usage["completion_tokens_details"].(map[string]any)["reasoning_tokens"])
						}
					default:
						require.EqualValues(t, log.PromptTokens, usage["input_tokens"])
						require.EqualValues(t, 117, usage["output_tokens"])
						require.EqualValues(t, usage["input_tokens"].(float64)+117, usage["total_tokens"])
						require.EqualValues(t, 80, usage["input_tokens_details"].(map[string]any)["cached_tokens"])
						if provider.name == "chat" {
							require.EqualValues(t, 6, usage["output_tokens_details"].(map[string]any)["reasoning_tokens"])
						}
					}
				})
			}
		}
	}
}
