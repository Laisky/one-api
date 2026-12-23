package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// responseOutputTypes returns the item types of a Responses object's output in order.
func responseOutputTypes(t *testing.T, response map[string]json.RawMessage) []string {
	t.Helper()
	var output []struct {
		Type string `json:"type"`
	}
	require.NoError(t, json.Unmarshal(response["output"], &output))
	types := make([]string, 0, len(output))
	for _, item := range output {
		types = append(types, item.Type)
	}
	return types
}

// TestGatewayToolLoopStreamsReasoningFirst proves the answer of a gateway tool loop
// lists its reasoning before its message on the Responses API, streamed as buffered. The
// conformance helper ties the final output to the output_index of the events.
func TestGatewayToolLoopStreamsReasoningFirst(t *testing.T) {
	const usage = `{"input_tokens":100,"output_tokens":10}`
	for _, provider := range []struct {
		name     string
		platform claudeWirePlatform
		model    string
		replies  []string
	}{
		{"claude", claudeWireFirstParty, "claude-opus-4-6", []string{
			`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}],"stop_reason":"tool_use","usage":` + usage + `}`,
			`{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"thinking","thinking":"Read it.","signature":"sig"},{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":` + usage + `}`,
		}},
		{"chat", claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, "wire-chat", []string{
			chatMCPReply(1, "lookup", `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}`),
			`{"id":"chat_2","object":"chat.completion","model":"wire-chat","choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"Read it.","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}}`,
		}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", provider.name, stream), func(t *testing.T) {
				registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{}})
				run := runClaudeWire(t, claudeWireCase{platform: provider.platform, format: claudeWireFormats[2], model: provider.model, stream: stream,
					members: `,"tools":[{"type":"wire-kb.lookup"}]`, prepare: admitClaudeMCPAliases("wire-kb.lookup"), replies: provider.replies})
				require.Nil(t, run.apiErr, "%+v", run.apiErr)
				require.Len(t, run.rounds, 2)
				var response map[string]json.RawMessage
				if stream {
					response = requireResponsesStreamConformance(t, run.client)
				} else {
					require.NoError(t, json.Unmarshal([]byte(run.client), &response), run.client)
				}
				require.Equal(t, []string{"reasoning", "message"}, responseOutputTypes(t, response))
			})
		}
	}
}

// TestWholeMessageStreamsInTheBufferedOrder proves a finished message rendered as one
// delta produces the items of the buffered answer in the same order: the thinking before
// the text, searches, the text, and each tool call after the thinking that led to it.
func TestWholeMessageStreamsInTheBufferedOrder(t *testing.T) {
	reasoning := "Read it."
	searches := []relaymodel.WebSearchCall{{ID: "srvtoolu_x", Query: "q", Status: relaymodel.WebSearchCallCompleted}}
	calls := []relaymodel.Tool{{Id: "call_1", Type: "function", Function: &relaymodel.Function{Name: "shell", Arguments: "{}"}}}
	sources := relaymodel.Annotations{relaymodel.NewURLCitation(0, 4, "https://example.com/a", "A")}
	for name, tc := range map[string]struct {
		message relaymodel.Message
		want    []string
	}{
		"reasoning":         {relaymodel.Message{Content: "done", Reasoning: &reasoning}, []string{"reasoning", "message"}},
		"reasoning_content": {relaymodel.Message{Content: "done", ReasoningContent: &reasoning}, []string{"reasoning", "message"}},
		"thinking":          {relaymodel.Message{Content: "done", Thinking: &reasoning}, []string{"reasoning", "message"}},
		"search_and_call": {relaymodel.Message{Content: "done", Reasoning: &reasoning, WebSearchCalls: searches, Annotations: sources, ToolCalls: calls},
			[]string{"reasoning", "web_search_call", "message", "function_call"}},
		"claude_search_and_call": {relaymodel.Message{Content: "done", WebSearchCalls: searches, Annotations: sources, ToolCalls: calls,
			ClaudeThinkingBlocks: []relaymodel.ClaudeThinkingBlock{
				{Type: "thinking", Thinking: "Plan", Signature: "sig1"},
				{Type: "thinking", Thinking: "Now call", Signature: "sig2", AfterText: true},
				{Type: "thinking", Thinking: "Last", Signature: "sig3", AfterText: true, ToolCallsBefore: 1},
			}}, []string{"reasoning", "web_search_call", "message", "reasoning", "function_call", "reasoning"}},
		"claude_thinking_after_text": {relaymodel.Message{Content: "done",
			ClaudeThinkingBlocks: []relaymodel.ClaudeThinkingBlock{{Type: "thinking", Thinking: "Hm", Signature: "sig1", AfterText: true}}},
			[]string{"message", "reasoning"}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.message.Role = "assistant"
			choices := []openai_compatible.TextResponseChoice{{Message: tc.message, FinishReason: "stop"}}
			buffered := make([]string, 0, len(tc.want))
			for _, item := range buildResponseOutput(logger.Logger, choices, nil) {
				buffered = append(buffered, item.Type)
			}
			require.Equal(t, tc.want, buffered, "buffered")

			c, recorder := newBridgeTestContext(t)
			require.NoError(t, renderChatResponseAsResponseAPIStream(c, http.StatusOK, &openai_compatible.SlimTextResponse{Choices: choices},
				&openai.ResponseAPIRequest{Model: "wire-chat"}, &metalib.Meta{ActualModelName: "wire-chat"}))
			response := requireResponsesStreamConformance(t, recorder.Body.String())
			require.Equal(t, tc.want, responseOutputTypes(t, response), "streamed")
			require.Equal(t, len(tc.message.Annotations) > 0, bytes.Contains(response["output"], []byte("https://example.com/a")), "the message keeps its sources")
		})
	}
}
