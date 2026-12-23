package controller

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// cloudflareToolFixture answers like Workers AI: every message needs a string or
// array content, and an assistant tool call without one is refused. Parameters:
// stream selects SSE. Returns: the provider reply function.
func cloudflareToolFixture(stream bool) func(*http.Request, map[string]any) legacyWireReply {
	return func(_ *http.Request, body map[string]any) legacyWireReply {
		answered := false
		for _, message := range wireMessages(body) {
			switch message["content"].(type) {
			case string, []any:
			default:
				return openAIWireError("AiError: Bad input: Error: oneOf at '/' not met: required properties at '/messages/1' are 'role,content'")
			}
			answered = answered || message["role"] == "tool"
		}
		if answered {
			return openAITextReply(stream)
		}
		return openAIToolCallReply(stream)
	}
}

// TestCloudflareToolLoopSecondRound verifies that a tool loop works on Workers AI
// for every client format: the first round delivers the call, and the second round
// replays it with a content the provider accepts, also when the client omitted it.
func TestCloudflareToolLoopSecondRound(t *testing.T) {
	for _, protocol := range toolLoopProtocols {
		for _, stream := range []bool{false, true} {
			name := protocol + map[bool]string{false: "/json", true: "/stream"}[stream]
			t.Run(name, func(t *testing.T) {
				run := toolLoopRun{channel: channeltype.Cloudflare, model: "@cf/zai-org/glm-4.7-flash", config: model.ChannelConfig{UserID: "account-fixture"}, protocol: protocol, stream: stream, reply: cloudflareToolFixture(stream)}
				first := runToolLoop(t, run)
				require.Nil(t, first.apiErr, "%+v", first.apiErr)
				requireToolLoopCall(t, protocol, parseToolLoopAnswer(t, protocol, stream, first.writer.Body.String()))
				require.EqualValues(t, 34, first.charge)

				run.second = true
				second := runToolLoop(t, run)
				require.Nil(t, second.apiErr, "the second tool round must succeed: %+v", second.apiErr)
				require.Equal(t, "/client/v4/accounts/account-fixture/ai/v1/chat/completions", second.requests[0].Path)
				require.Equal(t, "ack", parseToolLoopAnswer(t, protocol, stream, second.writer.Body.String()).text)
				require.EqualValues(t, 34, second.charge)
				messages := wireMessages(second.wire)
				require.Len(t, messages, 3)
				require.Equal(t, "", messages[1]["content"])
				require.Len(t, messages[1]["tool_calls"], 1)
				require.Equal(t, "sunny", messages[2]["content"])
			})
		}
	}
}

// TestChatToolCallAnswerStatesNullContent verifies that a buffered Chat answer that
// only calls a tool states "content": null. OpenAI documents content as a required
// nullable member of the answer message, and clients replay the message as received.
func TestChatToolCallAnswerStatesNullContent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		channel int
		config  model.ChannelConfig
	}{
		{name: "cloudflare", channel: channeltype.Cloudflare, config: model.ChannelConfig{UserID: "account-fixture"}},
		{name: "groq", channel: channeltype.Groq},
		{name: "compatible", channel: channeltype.OpenAICompatible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := runToolLoop(t, toolLoopRun{channel: tc.channel, model: "fixture-model", config: tc.config, protocol: "chat",
				reply: func(*http.Request, map[string]any) legacyWireReply { return openAIToolCallReply(false) }})
			require.Nil(t, out.apiErr, "%+v", out.apiErr)
			var answer struct {
				Choices []struct {
					Message map[string]any `json:"message"`
				} `json:"choices"`
			}
			require.NoError(t, json.Unmarshal(out.writer.Body.Bytes(), &answer))
			require.Len(t, answer.Choices, 1)
			require.Contains(t, answer.Choices[0].Message, "content", out.writer.Body.String())
			require.Nil(t, answer.Choices[0].Message["content"])
			require.Len(t, answer.Choices[0].Message["tool_calls"], 1)
		})
	}
}
