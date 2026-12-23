package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/claudeconformance"
	"github.com/Laisky/one-api/relay/channeltype"
)

// loopStreamProvider is one kind of upstream of the streamed gateway loop tests.
type loopStreamProvider struct {
	platform claudeWirePlatform
	model    string
	// call is a turn that calls the gateway's tool, and answers are the possible last turns.
	call    string
	answers map[string]string
}

// loopStreamProviders returns a Claude and a Chat upstream with their answers: a text, and
// a turn that calls the gateway's tool and one of the client, which goes to the client.
func loopStreamProviders() []loopStreamProvider {
	const claudeUsage, chatUsage = `{"input_tokens":100,"cache_read_input_tokens":30,"output_tokens":10}`, `{"prompt_tokens":130,"completion_tokens":10,"total_tokens":140}`
	chat := func(message, finish string) string {
		return fmt.Sprintf(`{"id":"chat_last","object":"chat.completion","created":1766400000,"model":"wire-chat","choices":[{"index":0,"message":%s,"finish_reason":%q}],"usage":%s}`, message, finish, chatUsage)
	}
	const thinking = `{"type":"thinking","thinking":"look <first>","signature":"c2lnbmVk"},`
	return []loopStreamProvider{
		{claudeWireFirstParty, "claude-opus-4-6",
			claudeContentMessage(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use", claudeUsage), map[string]string{
				"text":        claudeContentMessage(`[`+thinking+`{"type":"text","text":"done & dusted"}]`, "end_turn", claudeUsage),
				"client_tool": claudeContentMessage(`[`+thinking+`{"type":"text","text":"both"},{"type":"tool_use","id":"toolu_2","name":"lookup","input":{"q":"b"}},{"type":"tool_use","id":"toolu_3","name":"edit","input":{"id":9007199254740993}}]`, "tool_use", claudeUsage),
			}},
		{claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, "wire-chat", chatMCPReply(1, "lookup", chatUsage), map[string]string{
			"text": chat(`{"role":"assistant","reasoning_content":"look first","content":"done & dusted"}`, "stop"),
			"client_tool": chat(`{"role":"assistant","content":"both","tool_calls":[{"id":"call_2","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"b\"}"}},`+
				`{"id":"call_3","type":"function","function":{"name":"edit","arguments":"{\"id\":9007199254740993}"}}]}`, "tool_calls"),
		}},
	}
}

// TestGatewayLoopAnswersStreamingClientsWithEvents proves a Chat or Messages client that
// asks for a stream gets the events of its format from a request whose tools the gateway
// ran, with the content, the calls, the finish reason and the usage of the buffered
// answer, and pays the same.
func TestGatewayLoopAnswersStreamingClientsWithEvents(t *testing.T) {
	for _, provider := range loopStreamProviders() {
		for _, format := range claudeWireFormats[:2] {
			for name, answer := range provider.answers {
				t.Run(provider.platform.name+"/"+format.name+"/"+name, func(t *testing.T) {
					registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
					run := func(stream bool, members string) claudeWireResult {
						tools := `,"tools":[{"type":"wire-kb.lookup"},{"type":"function","function":{"name":"edit","parameters":{"type":"object"}}}]`
						if format.name == claudeWireFormats[0].name {
							tools = `,"tools":[{"type":"wire-kb.lookup","name":"lookup"},{"name":"edit","input_schema":{"type":"object"}}]`
						}
						admit := admitClaudeMCPAliases("wire-kb.lookup")
						result := runClaudeWire(t, claudeWireCase{platform: provider.platform, format: format, model: provider.model, stream: stream, members: tools + members,
							replies: []string{provider.call, answer}, prepare: func(c *gin.Context, channel *model.Channel) {
								require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1, CompletionRatio: 1}}))
								admit(c, channel)
							}})
						require.Nil(t, result.apiErr, "%+v", result.apiErr)
						require.Len(t, result.rounds, 2)
						for _, round := range result.rounds {
							require.NotContains(t, string(round.body), "stream_options")
							require.NotContains(t, string(round.body), `"stream":true`)
						}
						log := mcpRoundConsumeLog(t, result)
						require.Equal(t, stream, log.IsStream)
						want := "application/json"
						if stream {
							want = "text/event-stream"
						}
						require.True(t, strings.HasPrefix(result.c.Writer.Header().Get("Content-Type"), want), result.c.Writer.Header())
						return result
					}
					buffered, streamed := run(false, ""), run(true, "")
					require.Equal(t, buffered.charged, streamed.charged)
					if format.name == claudeWireFormats[0].name {
						want, got := claudeconformance.ValidateMessage([]byte(buffered.client)), claudeconformance.ValidateStream([]byte(streamed.client))
						require.Empty(t, want.Violations, buffered.client)
						require.Empty(t, got.Violations, streamed.client)
						require.NotEmpty(t, got.Message.Content)
						require.Equal(t, len(want.Message.Content), len(got.Message.Content), streamed.client)
						for index, block := range want.Message.Content {
							if block.Input != "" {
								require.JSONEq(t, block.Input, got.Message.Content[index].Input)
								block.Input = got.Message.Content[index].Input
							}
							require.Equal(t, block, got.Message.Content[index])
						}
						want.Message.Content, got.Message.Content = nil, nil
						require.Equal(t, want.Message, got.Message)
						require.Contains(t, streamed.client, `"stop_reason":null`)
						return
					}
					want, got := readBufferedAnswer(t, buffered.client), assembleSDKStream(t, streamed.client)
					require.NotEmpty(t, want.Message)
					require.Equal(t, want.Message, got.Message)
					require.Equal(t, want.Finish, got.Finish)
					require.Empty(t, got.Usage, "the client did not ask for the usage")
					got = assembleSDKStream(t, run(true, `,"stream_options":{"include_usage":true}`).client)
					require.Equal(t, want.Message, got.Message)
					require.Equal(t, want.Usage, got.Usage)
				})
			}
		}
	}
}

// TestGatewayLoopFailureKeepsItsStatus proves a client that asked for a stream gets the
// status and the JSON body of an error when the loop ends before any answer.
func TestGatewayLoopFailureKeepsItsStatus(t *testing.T) {
	registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
	for _, format := range claudeWireFormats[:2] {
		tools := `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`
		result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", stream: true, members: tools,
			replies: []string{claudeWireRefused + `{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`}, prepare: admitClaudeMCPAliases("wire-kb.lookup")})
		require.NotNil(t, result.apiErr)
		require.Equal(t, 400, result.apiErr.StatusCode)
		require.Empty(t, result.client, "the relay writes the error")
		require.NotEqual(t, "text/event-stream", result.c.Writer.Header().Get("Content-Type"))
	}
}

// TestClaudeMessageEventsKeepEveryBlock proves the events of a complete Messages reply
// carry what the reply holds: blocks and members that the gateway does not know, all
// citations, and the outcome after the content.
func TestClaudeMessageEventsKeepEveryBlock(t *testing.T) {
	const message = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-6","container":{"id":"cntr_1"},"new_member":7,"content":[` +
		`{"type":"redacted_thinking","data":"b3BhcXVl"},` +
		`{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"a \"b\""},"caller":{"type":"direct"}},` +
		`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com","title":"T","encrypted_content":"x"}]},` +
		`{"type":"text","text":"cited","citations":[{"type":"web_search_result_location","url":"https://example.com","cited_text":"c1"},{"type":"web_search_result_location","url":"https://example.com","cited_text":"c2"}]},` +
		`{"type":"tool_use","id":"toolu_1","name":"now","input":{}},` +
		`{"type":"block_of_tomorrow","value":9007199254740993}],` +
		`"stop_reason":"tool_use","stop_sequence":"END","context_management":{"applied_edits":[]},"usage":{"input_tokens":5,"output_tokens":6}}`
	events, err := claudeMessageEvents([]byte(message))
	require.NoError(t, err)
	report := claudeconformance.ValidateStream(events)
	require.Empty(t, report.Violations, string(events))
	require.Equal(t, "tool_use", report.Message.StopReason)
	require.Equal(t, "END", *report.Message.StopSequence)
	require.Len(t, report.Message.Content, 6)
	require.JSONEq(t, `{"query":"a \"b\""}`, report.Message.Content[1].Input)

	var starts, citations []json.RawMessage
	var opening, closing map[string]json.RawMessage
	for _, frame := range parseSSEEvents(string(events)) {
		var event struct {
			Type    string                     `json:"type"`
			Message map[string]json.RawMessage `json:"message"`
			Block   json.RawMessage            `json:"content_block"`
			Delta   map[string]json.RawMessage `json:"delta"`
		}
		require.NoError(t, json.Unmarshal([]byte(frame.data), &event))
		switch {
		case event.Type == "message_start":
			opening = event.Message
		case event.Type == "content_block_start":
			starts = append(starts, event.Block)
		case event.Delta["citation"] != nil:
			citations = append(citations, event.Delta["citation"])
		case event.Type == "message_delta":
			closing = event.Delta
			require.Contains(t, frame.data, `"context_management":{"applied_edits":[]}`)
			require.Contains(t, frame.data, `"output_tokens":6`)
		}
	}
	require.JSONEq(t, `7`, string(opening["new_member"]))
	require.JSONEq(t, `{"input_tokens":5,"output_tokens":0}`, string(opening["usage"]))
	require.JSONEq(t, `{"id":"cntr_1"}`, string(closing["container"]))
	require.Len(t, citations, 2)
	require.Contains(t, string(citations[1]), "c2")
	require.JSONEq(t, `{"type":"redacted_thinking","data":"b3BhcXVl"}`, string(starts[0]))
	require.Contains(t, string(starts[1]), `"caller":{"type":"direct"}`)
	require.Contains(t, string(starts[2]), `"encrypted_content":"x"`)
	require.Contains(t, string(starts[5]), `9007199254740993`)

	_, err = claudeMessageEvents([]byte(`{"content":"text"}`))
	require.Error(t, err)
}
