package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// claudeToolsetCall is a call that a converted answer carries, as its client sees it.
type claudeToolsetCall struct {
	name, toolset, arguments string
}

// readClaudeToolsetCalls reads the calls and their toolsets from the answer of a Chat or
// Responses client.
func readClaudeToolsetCalls(t *testing.T, format claudeWireFormat, body string, stream bool) []claudeToolsetCall {
	t.Helper()
	var calls []claudeToolsetCall
	if format.name == "responses" {
		response := map[string]json.RawMessage{}
		if stream {
			response = requireResponsesStreamConformance(t, body)
		} else {
			require.NoError(t, json.Unmarshal([]byte(body), &response))
		}
		var output []struct{ Type, Name, Namespace, Arguments string }
		require.NoError(t, json.Unmarshal(response["output"], &output))
		for _, item := range output {
			require.Equal(t, "function_call", item.Type)
			calls = append(calls, claudeToolsetCall{item.Name, item.Namespace, item.Arguments})
		}
		return calls
	}
	for _, piece := range readChatAnswer(t, body, stream).calls {
		if piece.Id != "" {
			calls = append(calls, claudeToolsetCall{name: piece.Function.Name, toolset: piece.ToolsetName})
		}
		calls[len(calls)-1].arguments += piece.CallText()
	}
	return calls
}

// TestClaudeToolsetCallsNameTheirToolset proves a call of a member of a client toolset
// tells a Chat or Responses client which toolset it belongs to, because two toolsets and
// the caller's own functions can share a name.
func TestClaudeToolsetCallsNameTheirToolset(t *testing.T) {
	const content = `[{"type":"tool_use","id":"toolu_1","name":"screenshot","toolset_name":"computer","input":{}},
		{"type":"tool_use","id":"toolu_2","name":"screenshot","toolset_name":"browser","input":{"tab_id":1}},{"type":"tool_use","id":"toolu_3","name":"lookup","input":{}}]`
	for i := range 2 * len(convertedClaudeFormats) {
		format, stream := convertedClaudeFormats[i/2], i%2 == 1
		t.Run(fmt.Sprintf("%s/stream=%t", format.name, stream), func(t *testing.T) {
			reply := claudeContentMessage(content, "tool_use", claudeToolsUsage)
			if stream {
				reply = claudeContentStream(t, content, "tool_use", claudeToolsUsage)
			}
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", stream: stream, replies: []string{reply},
				members: `,"tools":[{"type":"computer_toolset_20260801"},{"type":"browser_toolset_20260801"},` + convertedFunctionTool(format, "") + `]`})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			require.Equal(t, []claudeToolsetCall{{"screenshot", "computer", "{}"}, {"screenshot", "browser", `{"tab_id":1}`}, {"lookup", "", "{}"}},
				readClaudeToolsetCalls(t, format, run.client, stream))
		})
	}
}

// TestClaudeToolsetHistoryNamesTheToolset proves the calls and results of toolset members
// go back to Claude with their toolset, which Claude requires on both, whether the client
// kept the name or dropped it as an unknown member.
func TestClaudeToolsetHistoryNamesTheToolset(t *testing.T) {
	const (
		computer, browser = `{"type":"computer_toolset_20260801"}`, `{"type":"browser_toolset_20260801"}`
		chat              = `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"hello"},{"role":"assistant","tool_calls":[
			{"id":"toolu_1","type":"function","function":{"name":"screenshot","arguments":"{}"}%s},{"id":"toolu_2","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"toolu_1","content":"seen"},{"role":"tool","tool_call_id":"toolu_2","content":"found"}]`
		responses = `{"model":"alias","max_output_tokens":2000,"input":[{"role":"user","content":"hello"},{"type":"function_call","call_id":"toolu_1","name":"screenshot","arguments":"{}"%s},
			{"type":"function_call","call_id":"toolu_2","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"toolu_1","output":"seen"},{"type":"function_call_output","call_id":"toolu_2","output":"found"}]`
	)
	for i, body := range []string{chat, responses} {
		format := convertedClaudeFormats[i]
		named := strings.ReplaceAll([]string{`,"toolset_name":%q`, `,"namespace":%q`}[i], "%q", `"browser"`)
		for _, tc := range []struct{ name, tools, member, toolset, refused string }{
			{"one_toolset", computer, "", "computer", ""},
			{"named", computer + "," + browser, named, "browser", ""},
			{"unnamed_among_two", computer + "," + browser, "", "", "screenshot"},
		} {
			t.Run(format.name+"/"+tc.name, func(t *testing.T) {
				format := format
				format.body = fmt.Sprintf(body, tc.member)
				run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", usage: claudeToolsUsage,
					members: `,"tools":[` + tc.tools + `,` + convertedFunctionTool(format, "") + `]`})
				if tc.refused != "" {
					requireChatSearchRefused(t, run, tc.refused, "computer", "browser")
					return
				}
				require.Nil(t, run.apiErr, "%+v", run.apiErr)
				messages, err := json.Marshal(sentClaudeFields(t, run.body)["messages"].([]any)[1:])
				require.NoError(t, err)
				require.JSONEq(t, fmt.Sprintf(`[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"screenshot","toolset_name":%[1]q,"input":{}},{"type":"tool_use","id":"toolu_2","name":"lookup","input":{}}]},
					{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","toolset_name":%[1]q,"content":"seen"}]},
					{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"found"}]}]`, tc.toolset), string(messages))
			})
		}
	}
}

// TestToolsetNamesStayWithClaude proves the toolset of a replayed call is not sent to a
// provider that does not know the member.
func TestToolsetNamesStayWithClaude(t *testing.T) {
	format := claudeWireFormats[1]
	format.body = `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"hello"},{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"screenshot","arguments":"{}"},"toolset_name":"computer"}]},{"role":"tool","tool_call_id":"call_1","content":"seen"}]`
	run := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, format: format, model: "wire-chat", replies: []string{chatMCPReply(1, "", `{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`)}})
	require.Nil(t, run.apiErr, "%+v", run.apiErr)
	require.Contains(t, string(run.body), "screenshot")
	require.NotContains(t, string(run.body), "toolset_name")
}
