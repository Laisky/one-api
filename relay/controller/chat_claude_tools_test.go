package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// claudeToolsUsage is a plain receipt of the wire model without server tools.
var claudeToolsUsage = claudeWireUsage("")

// convertedClaudeFormats are the formats that the gateway converts for Claude.
var convertedClaudeFormats = claudeWireFormats[1:]

// convertedFunctionTool returns the function lookup without arguments as a format
// declares it, with extra members of the declaration.
func convertedFunctionTool(format claudeWireFormat, extra string) string {
	switch format.name {
	case "messages":
		return `{"name":"lookup","input_schema":{"type":"object"}` + extra + `}`
	case "chat":
		return `{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}` + extra + `}`
	default:
		return `{"type":"function","name":"lookup","parameters":{"type":"object"}` + extra + `}`
	}
}

// readConvertedAnswer reads the answer of a Chat or Responses client into the terms of
// Chat, one call for each finished call. A Responses stream is checked for conformance.
func readConvertedAnswer(t *testing.T, format claudeWireFormat, body string, stream bool) chatAnswer {
	t.Helper()
	if format.name == "chat" {
		answer := readChatAnswer(t, body, stream)
		var calls []relaymodel.Tool
		for _, piece := range answer.calls {
			if piece.Id != "" {
				calls = append(calls, relaymodel.Tool{Id: piece.Id, Type: "function", Function: &relaymodel.Function{Name: piece.Function.Name, Arguments: ""}})
			}
			last := calls[len(calls)-1].Function
			last.Arguments = last.Arguments.(string) + piece.CallText()
		}
		answer.calls = calls
		return answer
	}
	response := map[string]json.RawMessage{}
	if stream {
		response = requireResponsesStreamConformance(t, body)
	} else {
		require.NoError(t, json.Unmarshal([]byte(body), &response), body)
	}
	var output []struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Content   []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	require.NoError(t, json.Unmarshal(response["output"], &output))
	answer := chatAnswer{finish: "stop"}
	for _, item := range output {
		switch item.Type {
		case "function_call":
			answer.finish = "tool_calls"
			answer.calls = append(answer.calls, relaymodel.Tool{Id: item.CallID, Type: "function", Function: &relaymodel.Function{Name: item.Name, Arguments: item.Arguments}})
		case "message":
			for _, part := range item.Content {
				answer.text += part.Text
			}
		default:
			t.Fatalf("unexpected output item %q", item.Type)
		}
	}
	return answer
}

// TestChatClaudeClientToolsReachClaude proves the tools that Anthropic defines and the
// caller runs reach Claude as the caller declared them in a Chat or a Responses request,
// exactly as on /v1/messages: same definition, same beta header, same hold and charge.
func TestChatClaudeClientToolsReachClaude(t *testing.T) {
	for _, tool := range []struct{ name, definition, beta string }{
		{"bash", `{"type":"bash_20250124","name":"bash"}`, ""},
		{"cached_bash", `{"type":"bash_20250124","name":"bash","cache_control":{"type":"ephemeral"}}`, ""},
		{"text_editor", `{"type":"text_editor_20250728","name":"str_replace_based_edit_tool","max_characters":10000}`, ""},
		{"computer", `{"type":"computer_20251124","name":"computer","display_width_px":1024,"display_height_px":768,"enable_zoom":true}`, "computer-use-2025-11-24"},
		{"computer_toolset", `{"type":"computer_toolset_20260801"}`, ""},
		{"memory", `{"type":"memory_20250818","name":"memory"}`, ""},
		{"wait", `{"type":"wait_20261101","name":"wait"}`, ""},
	} {
		for _, platform := range []claudeWirePlatform{claudeWireFirstParty, claudeWireFoundry, claudeWireBedrock, claudeWireVertexGlobal, claudeWireCompatible} {
			t.Run(tool.name+"/"+platform.name, func(t *testing.T) {
				run := func(format claudeWireFormat, stream bool) claudeWireResult {
					members := `,"tools":[` + tool.definition + `,` + convertedFunctionTool(format, "") + `]`
					result := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-4-6", members: members, usage: claudeToolsUsage, stream: stream,
						prepare: func(c *gin.Context, _ *model.Channel) {
							if tool.beta != "" {
								c.Request.Header.Set("anthropic-beta", tool.beta)
							}
						}})
					require.Nil(t, result.apiErr, "%+v", result.apiErr)
					return result
				}
				native := run(claudeWireFormats[0], false)
				for _, format := range convertedClaudeFormats {
					for _, stream := range []bool{false, true} {
						converted := run(format, stream)
						var sent struct {
							Tools []json.RawMessage `json:"tools"`
						}
						require.NoError(t, json.Unmarshal(converted.body, &sent))
						require.Len(t, sent.Tools, 2, format.name)
						require.JSONEq(t, tool.definition, string(sent.Tools[0]))
						require.Equal(t, sentClaudeFields(t, native.body)["anthropic_beta"], sentClaudeFields(t, converted.body)["anthropic_beta"])
						require.Equal(t, native.headers.Get("anthropic-beta"), converted.headers.Get("anthropic-beta"))
						require.Contains(t, converted.headers.Get("anthropic-beta")+fmt.Sprint(sentClaudeFields(t, converted.body)["anthropic_beta"]), tool.beta)
						require.Equal(t, native.charged, converted.charged)
						require.GreaterOrEqual(t, converted.held, native.held)
					}
				}
			})
		}
	}
}

// chatClaudeToolPrice is the quota of one use of a server tool priced by the channel.
const chatClaudeToolPrice = int64(17)

// chatClaudeToolPricing prices the named tools by use on the channel of a case.
func chatClaudeToolPricing(t *testing.T, names ...string) func(*gin.Context, *model.Channel) {
	t.Helper()
	return func(_ *gin.Context, channel *model.Channel) {
		prices := map[string]model.ToolPricingLocal{}
		for _, name := range names {
			prices[name] = model.ToolPricingLocal{QuotaPerCall: chatClaudeToolPrice}
		}
		require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: prices}))
	}
}

// TestChatClaudeServerToolsAreFundedAndCharged proves the tools Claude runs reach it as
// the caller declared them, that their uses are reserved as on /v1/messages, and that
// the provider's count is charged once, buffered and streamed. The client sees the
// answer only: no call of a tool it does not have.
func TestChatClaudeServerToolsAreFundedAndCharged(t *testing.T) {
	const fetched = `{"type":"server_tool_use","id":"srvtoolu_%[1]d","name":"web_fetch","input":{"url":"https://example.com"}},
		{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_%[1]d","content":{"type":"web_fetch_result","url":"https://example.com","content":{"type":"document","source":{"type":"text","media_type":"text/plain","data":"d"}}}}`
	const executed = `{"type":"server_tool_use","id":"srvtoolu_1","name":"bash_code_execution","input":{"command":"ls"}},
		{"type":"bash_code_execution_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"bash_code_execution_result","stdout":"a","stderr":"","return_code":0,"content":[]}}`
	const found = `{"type":"server_tool_use","id":"srvtoolu_1","name":"tool_search_tool_regex","input":{"pattern":"a"}},
		{"type":"tool_search_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"tool_search_tool_search_result","tool_references":[]}}`
	fetches := fmt.Sprintf(fetched, 1) + "," + fmt.Sprintf(fetched, 2)
	for _, tc := range []struct {
		name, definition, blocks, counters string
		platform                           claudeWirePlatform
		priced                             []string
		held, charged                      int64
	}{
		{"fetch_is_free", `{"type":"web_fetch_20250910","name":"web_fetch","max_uses":3,"citations":{"enabled":true}}`, fetches, `,"server_tool_use":{"web_fetch_requests":2}`, claudeWireFirstParty, nil, 0, 0},
		{"fetch_priced", `{"type":"web_fetch_20250910","name":"web_fetch","max_uses":3}`, fetches, `,"server_tool_use":{"web_fetch_requests":2}`, claudeWireFirstParty, []string{"web_fetch"}, 3, 2},
		{"fetch_on_foundry", `{"type":"web_fetch_20250910","name":"web_fetch"}`, fetches, `,"server_tool_use":{"web_fetch_requests":2}`, claudeWireFoundry, []string{"web_fetch"}, 10, 2},
		{"fetch_on_compatible_host", `{"type":"web_fetch_20250910","name":"web_fetch","max_uses":1}`, fetches, `,"server_tool_use":{"web_fetch_requests":2}`, claudeWireCompatible, []string{"web_fetch"}, 1, 2},
		{"execution_priced", `{"type":"code_execution_20250825","name":"code_execution"}`, executed, ``, claudeWireFirstParty, []string{"code_execution"}, 10, 1},
		{"tool_search", `{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}`, found, ``, claudeWireFirstParty, nil, 0, 0},
		{"tool_search_on_bedrock", `{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}`, found, ``, claudeWireBedrock, nil, 0, 0},
		{"unknown_priced", `{"type":"novel_20270101","name":"novel","size":3}`, `{"type":"server_tool_use","id":"srvtoolu_1","name":"novel_20270101","input":{}}`, ``, claudeWireFirstParty, []string{"novel_20270101"}, 10, 1},
	} {
		for i := range 2 * len(convertedClaudeFormats) {
			converted, stream := convertedClaudeFormats[i/2], i%2 == 1
			if stream && tc.platform.channel == channeltype.AwsClaude {
				continue // scripted replies have no Bedrock framing
			}
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, converted.name, stream), func(t *testing.T) {
				content := `[` + tc.blocks + `,{"type":"text","text":"done"}]`
				run := func(format claudeWireFormat, tools string) claudeWireResult {
					reply := claudeContentMessage(content, "end_turn", claudeWireUsage(tc.counters))
					if stream {
						reply = claudeContentStream(t, content, "end_turn", claudeWireUsage(tc.counters))
					}
					if tools == "" {
						reply = claudeContentMessage(`[{"type":"text","text":"done"}]`, "end_turn", claudeWireUsage(""))
						if stream {
							reply = claudeContentStream(t, `[{"type":"text","text":"done"}]`, "end_turn", claudeWireUsage(""))
						}
					}
					result := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: format, model: "claude-opus-4-6", stream: stream,
						members: tools, replies: []string{reply}, prepare: chatClaudeToolPricing(t, tc.priced...)})
					require.Nil(t, result.apiErr, "%+v", result.apiErr)
					return result
				}
				tools := `,"tools":[` + tc.definition + `]`
				plain, chat := run(converted, ""), run(converted, tools)
				var sent struct {
					Tools []json.RawMessage `json:"tools"`
				}
				require.NoError(t, json.Unmarshal(chat.body, &sent))
				require.Len(t, sent.Tools, 1)
				require.JSONEq(t, tc.definition, string(sent.Tools[0]))
				require.GreaterOrEqual(t, chat.held-plain.held, tc.held*chatClaudeToolPrice, "the uses are reserved")
				require.Less(t, chat.held-plain.held, (tc.held+1)*chatClaudeToolPrice+1000, "and reserved once")
				require.Equal(t, plain.charged+tc.charged*chatClaudeToolPrice, chat.charged)

				native := run(claudeWireFormats[0], tools)
				require.Equal(t, native.charged, chat.charged)
				require.Equal(t, native.headers.Get("anthropic-beta"), chat.headers.Get("anthropic-beta"))

				answer := readConvertedAnswer(t, converted, chat.client, stream)
				require.Equal(t, "done", answer.text)
				require.Equal(t, "stop", answer.finish)
				require.Empty(t, answer.calls)
			})
		}
	}
}

// TestChatClaudeToolsAreReservedBesideASearch proves a request with a web search and
// another paid tool reserves the uses of both and pays the uses of both.
func TestChatClaudeToolsAreReservedBesideASearch(t *testing.T) {
	const search, fetch = `{"type":"web_search"}`, `{"type":"web_fetch_20250910","name":"web_fetch","max_uses":3}`
	const price = int64(100_000) // far above the tokens of the definitions
	run := func(format claudeWireFormat, tools, counters string) claudeWireResult {
		result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6",
			members: `,"tools":[` + tools + `]`, usage: claudeWireUsage(counters),
			prepare: func(_ *gin.Context, channel *model.Channel) {
				require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{
					"web_search": {QuotaPerCall: price}, "web_fetch": {QuotaPerCall: price}}}))
			}})
		require.Nil(t, result.apiErr, "%+v", result.apiErr)
		return result
	}
	for _, format := range convertedClaudeFormats {
		plain := run(format, `{"type":"bash_20250124","name":"bash"}`, "")
		both := run(format, search+","+fetch, `,"server_tool_use":{"web_search_requests":1,"web_fetch_requests":2}`)
		require.Equal(t, int64(anthropic.ConvertedWebSearchMaxUses)+3, (both.held-plain.held)/price, format.name)
		require.Equal(t, plain.charged+3*price, both.charged, format.name)
	}
}

// TestChatClaudeServerToolsAreRefusedByName proves a tool that the platform cannot run or
// the gateway cannot meter gets a free HTTP 400 that names it.
func TestChatClaudeServerToolsAreRefusedByName(t *testing.T) {
	for _, tc := range []struct {
		name, definition, named string
		platform                claudeWirePlatform
		priced                  []string
	}{
		{"execution_without_price", `{"type":"code_execution_20250825","name":"code_execution"}`, "code_execution", claudeWireFirstParty, nil},
		{"fetch_on_vertex", `{"type":"web_fetch_20250910","name":"web_fetch"}`, "web_fetch", claudeWireVertexGlobal, nil},
		{"fetch_on_bedrock", `{"type":"web_fetch_20250910","name":"web_fetch"}`, "web_fetch", claudeWireBedrock, nil},
		{"priced_fetch_on_bedrock", `{"type":"web_fetch_20250910","name":"web_fetch"}`, "web_fetch_20250910", claudeWireBedrock, []string{"web_fetch"}},
		{"unknown", `{"type":"novel_20270101","name":"novel"}`, "novel_20270101", claudeWireFirstParty, nil},
		{"unknown_without_name", `{"type":"novel_20270101"}`, "novel_20270101", claudeWireFirstParty, nil},
		{"connector", `{"type":"mcp_toolset","mcp_server_name":"a"}`, "mcp_toolset", claudeWireFirstParty, []string{"mcp_connector"}},
		{"two_types", `{"type":"bash_20250124","name":"bash","TYPE":"bash_20250124"}`, "ambiguous", claudeWireFirstParty, nil},
		{"advisor_on_bedrock", `{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-6"}`, "advisor_20260301", claudeWireBedrock, nil},
		{"advisor_without_model", `{"type":"advisor_20260301","name":"advisor"}`, "needs the model it consults", claudeWireFirstParty, nil},
	} {
		for i := range 2 * len(convertedClaudeFormats) {
			format, stream := convertedClaudeFormats[i/2], i%2 == 1
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, format.name, stream), func(t *testing.T) {
				run := runClaudeWire(t, claudeWireCase{platform: tc.platform, format: format, model: "claude-opus-4-6", stream: stream,
					members: `,"tools":[` + tc.definition + `]`, usage: claudeToolsUsage, prepare: chatClaudeToolPricing(t, tc.priced...)})
				requireChatSearchRefused(t, run, tc.named)
			})
		}
	}
}

// TestClaudeToolsAreRefusedByOtherProviders proves a provider that has no such tool
// answers with a free HTTP 400 that names it: as a function it would reach the model
// without a description and parameters.
func TestClaudeToolsAreRefusedByOtherProviders(t *testing.T) {
	for _, format := range convertedClaudeFormats {
		for _, definition := range []string{`{"type":"bash_20250124","name":"bash"}`, `{"type":"web_fetch_20250910","name":"web_fetch"}`, `{"type":"computer_toolset_20260801"}`} {
			t.Run(format.name+"/"+definition, func(t *testing.T) {
				run := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: "gemini", channel: channeltype.Gemini}, format: format, model: "gemini-2.5-flash",
					members: `,"tools":[` + definition + `,` + convertedFunctionTool(format, "") + `]`, usage: claudeToolsUsage, prepare: chatClaudeToolPricing(t, "web_fetch")})
				var tool struct{ Type string }
				require.NoError(t, json.Unmarshal([]byte(definition), &tool))
				requireChatSearchRefused(t, run, tool.Type)
			})
		}
	}
}

// TestChatClaudeToolConversation proves a call of a tool the caller runs is an ordinary
// Chat tool call, buffered and streamed, that tool_choice can force it, and that the next
// turn sends the call and its result, a screenshot included, back to Claude.
func TestChatClaudeToolConversation(t *testing.T) {
	const tools = `,"tools":[{"type":"computer_20251124","name":"computer","display_width_px":1024,"display_height_px":768},{"type":"bash_20250124","name":"bash"}]`
	const content = `[{"type":"text","text":"Looking."},{"type":"tool_use","id":"toolu_1","name":"computer","input":{"action":"screenshot"}},{"type":"tool_use","id":"toolu_2","name":"bash","input":{"command":"ls"}}]`
	for _, tc := range []struct {
		format claudeWireFormat
		choice string
	}{
		{claudeWireFormats[1], `{"type":"function","function":{"name":"computer"}}`},
		{claudeWireFormats[2], `{"type":"function","name":"computer"}`},
		{claudeWireFormats[2], `{"type":"computer_20251124"}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.format.name, tc.choice, stream), func(t *testing.T) {
				reply := claudeContentMessage(content, "tool_use", claudeToolsUsage)
				if stream {
					reply = claudeContentStream(t, content, "tool_use", claudeToolsUsage)
				}
				run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: tc.format, model: "claude-opus-4-6", stream: stream,
					members: tools + `,"tool_choice":` + tc.choice, replies: []string{reply}})
				require.Nil(t, run.apiErr, "%+v", run.apiErr)
				choice, err := json.Marshal(sentClaudeFields(t, run.body)["tool_choice"])
				require.NoError(t, err)
				require.JSONEq(t, `{"type":"tool","name":"computer"}`, string(choice))
				answer := readConvertedAnswer(t, tc.format, run.client, stream)
				require.Equal(t, "Looking.", answer.text)
				require.Equal(t, "tool_calls", answer.finish)
				type call struct{ id, name, arguments string }
				var calls []call
				for _, received := range answer.calls {
					if tc.format.name == "responses" {
						require.Contains(t, received.Id, "call_", "Responses names every call so")
					}
					calls = append(calls, call{strings.TrimPrefix(received.Id, "call_"), received.Function.Name, received.CallText()})
				}
				require.Equal(t, []call{{"toolu_1", "computer", `{"action":"screenshot"}`}, {"toolu_2", "bash", `{"command":"ls"}`}}, calls)
			})
		}
	}
	const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	for i, body := range []string{
		`{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"hello"},
			{"role":"assistant","content":"Looking.","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"computer","arguments":"{\"action\":\"screenshot\"}"}},{"id":"toolu_2","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]},
			{"role":"tool","tool_call_id":"toolu_1","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + pixel + `"}}]},
			{"role":"tool","tool_call_id":"toolu_2","content":"a.txt"}]`,
		`{"model":"alias","max_output_tokens":2000,"input":[{"role":"user","content":"hello"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Looking."}]},
			{"type":"function_call","call_id":"toolu_1","name":"computer","arguments":"{\"action\":\"screenshot\"}"},{"type":"function_call","call_id":"toolu_2","name":"bash","arguments":"{\"command\":\"ls\"}"},
			{"type":"function_call_output","call_id":"toolu_1","output":[{"type":"input_image","image_url":"data:image/png;base64,` + pixel + `"}]},
			{"type":"function_call_output","call_id":"toolu_2","output":"a.txt"}]`,
	} {
		format := convertedClaudeFormats[i]
		t.Run(format.name+"/results", func(t *testing.T) {
			format.body = body
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", members: tools, usage: claudeToolsUsage})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			messages, err := json.Marshal(sentClaudeFields(t, run.body)["messages"].([]any)[1:])
			require.NoError(t, err)
			require.JSONEq(t, `[{"role":"assistant","content":[{"type":"text","text":"Looking."},
				{"type":"tool_use","id":"toolu_1","name":"computer","input":{"action":"screenshot"}},{"type":"tool_use","id":"toolu_2","name":"bash","input":{"command":"ls"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+pixel+`"}}]}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"a.txt"}]}]`, string(messages))
		})
	}
}

// TestChatClaudeToolSearchDefersTools proves a tool search receives the caller's deferred
// functions as deferred, and that without a search no function is hidden from Claude.
func TestChatClaudeToolSearchDefersTools(t *testing.T) {
	run := func(format claudeWireFormat, tools string) []any {
		result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", members: `,"tools":[` + tools + `]`, usage: claudeToolsUsage})
		require.Nil(t, result.apiErr, "%+v", result.apiErr)
		sent, _ := sentClaudeFields(t, result.body)["tools"].([]any)
		return sent
	}
	for _, format := range convertedClaudeFormats {
		function := convertedFunctionTool(format, `,"defer_loading":true`)
		searched := run(format, `{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"},`+function)
		require.Len(t, searched, 2, format.name)
		require.Equal(t, true, searched[1].(map[string]any)["defer_loading"], format.name)
		require.NotContains(t, run(format, function)[0], "defer_loading", format.name)
	}
}

// TestChatClaudeAdvisorIsFundedAndCharged proves an advisor tool in Chat is reserved and
// charged by the tokens of the model it consults, exactly as on /v1/messages.
func TestChatClaudeAdvisorIsFundedAndCharged(t *testing.T) {
	const tools = `,"tools":[{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-6","max_uses":2,"max_tokens":1000}]`
	const content = `[{"type":"server_tool_use","id":"srvtoolu_1","name":"advisor","input":{}},
		{"type":"advisor_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"advisor_result","text":"yes"}},{"type":"text","text":"done"}]`
	const usage = `{"input_tokens":100,"output_tokens":20,"iterations":[{"type":"message","input_tokens":60,"output_tokens":5},
		{"type":"advisor_message","model":"claude-opus-4-6","input_tokens":3000,"output_tokens":400},{"type":"message","input_tokens":40,"output_tokens":15}]}`
	for i := range 2 * len(convertedClaudeFormats) {
		converted, stream := convertedClaudeFormats[i/2], i%2 == 1
		t.Run(fmt.Sprintf("%s/stream=%t", converted.name, stream), func(t *testing.T) {
			run := func(format claudeWireFormat, members string) claudeWireResult {
				reply := claudeContentMessage(content, "end_turn", usage)
				if stream {
					reply = claudeContentStream(t, content, "end_turn", usage)
				}
				result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-haiku-4-5-20251001", stream: stream, members: members, replies: []string{reply}})
				require.Nil(t, result.apiErr, "%+v", result.apiErr)
				return result
			}
			native, nativePlain := run(claudeWireFormats[0], tools), run(claudeWireFormats[0], "")
			chat, chatPlain := run(converted, tools), run(converted, "")
			require.JSONEq(t, tools[len(`,"tools":[`):len(tools)-1], mustJSON(t, sentClaudeFields(t, chat.body)["tools"].([]any)[0]))
			require.Equal(t, native.charged, chat.charged)
			require.Positive(t, native.held-nativePlain.held)
			require.InDelta(t, native.held-nativePlain.held, chat.held-chatPlain.held, float64(native.held-nativePlain.held)/5, "the advisor's calls are reserved")
			require.Equal(t, "done", readConvertedAnswer(t, converted, chat.client, stream).text)
			require.NotContains(t, mcpRoundConsumeLog(t, chat).Content, "advisor")
			if summary, ok := chat.c.Value(ctxkey.ToolInvocationSummary).(*model.ToolUsageSummary); ok && summary != nil {
				require.Zero(t, summary.Counts["advisor"], "calls billed by tokens are not reported as uncharged ones")
			}
		})
	}
	t.Run("gateway_tools", func(t *testing.T) {
		registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
		for _, format := range convertedClaudeFormats {
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-haiku-4-5-20251001", usage: claudeToolsUsage,
				members: `,"tools":[{"type":"wire-kb.lookup"},{"type":"advisor_20260301","name":"advisor","model":"claude-opus-4-6"}]`, prepare: admitClaudeMCPAliases("wire-kb.lookup")})
			requireChatSearchRefused(t, run, "advisor_20260301")
		}
	})
}

// TestChatClaudeToolsBesideGatewayTools proves typed tools are sent in every round of a
// gateway tool loop, that a server tool is charged for all rounds, and that a call of a
// tool the caller runs ends the loop as an ordinary tool call.
func TestChatClaudeToolsBesideGatewayTools(t *testing.T) {
	const fetch = `{"type":"server_tool_use","id":"srvtoolu_1","name":"web_fetch","input":{}},{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_1","content":{"type":"web_fetch_tool_error","error_code":"unavailable"}}`
	usage := claudeWireUsage(`,"server_tool_use":{"web_fetch_requests":1}`)
	for i := range 2 * len(convertedClaudeFormats) {
		format, stream := convertedClaudeFormats[i/2], i%2 == 1
		t.Run(fmt.Sprintf("%s/stream=%t", format.name, stream), func(t *testing.T) {
			calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", stream: stream,
				members: `,"tools":[{"type":"wire-kb.lookup"},{"type":"bash_20250124","name":"bash"},{"type":"web_fetch_20250910","name":"web_fetch","max_uses":2}]`,
				replies: []string{
					claudeContentMessage(`[`+fetch+`,{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use", usage),
					claudeContentMessage(`[`+fetch+`,{"type":"tool_use","id":"toolu_2","name":"bash","input":{"command":"ls"}}]`, "tool_use", usage)},
				prepare: func(_ *gin.Context, channel *model.Channel) {
					require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_fetch": {QuotaPerCall: chatClaudeToolPrice}, "wire-kb.lookup": {}}}))
				}})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			require.Len(t, calls.list(), 1)
			require.Len(t, run.rounds, 2)
			for _, round := range run.rounds {
				sent := sentClaudeFields(t, round.body)["tools"].([]any)
				require.Len(t, sent, 3)
				require.Contains(t, sent, map[string]any{"type": "bash_20250124", "name": "bash"})
				require.Contains(t, sent, map[string]any{"type": "web_fetch_20250910", "name": "web_fetch", "max_uses": float64(2)}, "Claude counts the uses of the whole turn")
			}
			history := sentClaudeFields(t, run.rounds[1].body)["messages"].([]any)
			require.JSONEq(t, `[`+fetch+`,{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`,
				mustJSON(t, history[1].(map[string]any)["content"]), "Claude gets its own blocks back and counts them")
			answer := readConvertedAnswer(t, format, run.client, stream && format.name == "responses")
			require.Len(t, answer.calls, 1)
			require.Equal(t, "bash", answer.calls[0].Function.Name)
			require.Contains(t, mcpRoundConsumeLog(t, run).Content, "tools cost 34")
		})
	}
}

// TestChatClaudeToolsAreNotInheritedByARetry proves an attempt decides about typed tools
// itself: a channel that cannot run them does not use an earlier channel's decision.
func TestChatClaudeToolsAreNotInheritedByARetry(t *testing.T) {
	run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[1], model: "claude-opus-4-6", usage: claudeToolsUsage,
		members: `,"tools":[{"type":"function","defer_loading":true,"function":{"name":"lookup","parameters":{"type":"object"}}}]`,
		prepare: func(c *gin.Context, _ *model.Channel) {
			anthropic.SetTypedToolsAdmitted(c, true)
			c.Set(ctxkey.ClaudeToolSearchEnabled, true)
		}})
	require.Nil(t, run.apiErr, "%+v", run.apiErr)
	require.False(t, anthropic.TypedToolsAdmitted(run.c))
	require.NotContains(t, string(run.body), "defer_loading")
}

// mustJSON encodes a decoded JSON value.
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}
