package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestResponsesToolChoiceIsEchoed proves a response states the tool_choice the caller
// sent, not the one the gateway converted for a Chat or Claude provider or for a tool that
// it runs itself, buffered and in every event of a stream that carries the response.
func TestResponsesToolChoiceIsEchoed(t *testing.T) {
	const function = `{"type":"function","name":"lookup","parameters":{"type":"object"}}`
	claude := []string{claudeContentMessage(`[{"type":"text","text":"done"}]`, "end_turn", chatClaudeSearchUsage)}
	for _, tc := range []struct {
		name, tools, choice string
		platform            claudeWirePlatform
		replies             []string
	}{
		{"hosted_search", `{"type":"web_search"}`, `{"type":"web_search"}`, claudeWireFirstParty, claude},
		{"hosted_preview", `{"type":"web_search_preview"}`, `{"type":"web_search_preview"}`, claudeWireFirstParty, claude},
		{"function", function, `{"type":"function","name":"lookup"}`, claudeWireFirstParty, claude},
		{"required", function, `"required"`, claudeWireFirstParty, claude},
		{"allowed_tools", function + `,{"type":"web_search"}`, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`, claudeWireFirstParty, claude},
		{"function_on_chat", function, `{"type":"function","name":"lookup"}`, claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible},
			[]string{chatMCPReply(1, "", `{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}`)}},
		{"gateway_tool", `{"type":"web_search"}`, `{"type":"web_search"}`, claudeWireFirstParty, claude},
	} {
		for _, stream := range []bool{false, true} {
			if stream && tc.platform.channel != channeltype.Anthropic {
				continue // the scripted Chat reply is a buffered one
			}
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				replies := tc.replies
				if stream && tc.name != "gateway_tool" {
					replies = []string{claudeContentStream(t, `[{"type":"text","text":"done"}]`, "end_turn", chatClaudeSearchUsage)}
				}
				if tc.name == "gateway_tool" {
					registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "web_search"})
				}
				run := chatClaudeSearchCase(t, tc.platform, "claude-opus-4-6", `,"tools":[`+tc.tools+`],"tool_choice":`+tc.choice, stream)
				run.format, run.replies = claudeWireFormats[2], replies
				result := runClaudeWire(t, run)
				require.Nil(t, result.apiErr, "%+v", result.apiErr)
				if !stream {
					response := requireResponsesJSONConformance(t, []byte(result.client))
					require.JSONEq(t, tc.choice, string(response["tool_choice"]))
					return
				}
				requireResponsesStreamConformance(t, result.client)
				echoes := 0
				for line := range strings.SplitSeq(result.client, "\n") {
					var event struct {
						Response *struct {
							ToolChoice json.RawMessage `json:"tool_choice"`
						} `json:"response"`
					}
					if data, ok := strings.CutPrefix(line, "data: {"); ok {
						require.NoError(t, json.Unmarshal([]byte("{"+data), &event))
					}
					if event.Response != nil {
						require.JSONEq(t, tc.choice, string(event.Response.ToolChoice))
						echoes++
					}
				}
				require.GreaterOrEqual(t, echoes, 2, "the created and the completed response")
			})
		}
	}
}
