package controller

import (
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// replayedReasoningKeys are the member names a gateway conversion or a client may
// use for the reasoning of a replayed assistant message.
var replayedReasoningKeys = []string{"reasoning", "reasoning_content", "thinking"}

// strictMessageFixture answers like providers whose message schema is closed: an
// assistant member outside of allowed is refused by name. Parameters: allowed are
// the accepted assistant members and stream selects SSE. Returns: the reply function.
func strictMessageFixture(allowed []string, stream bool) func(*http.Request, map[string]any) legacyWireReply {
	return func(_ *http.Request, body map[string]any) legacyWireReply {
		for _, message := range wireMessages(body) {
			if message["role"] != "assistant" {
				continue
			}
			for key := range message {
				if !slices.Contains(allowed, key) {
					return openAIWireError("'messages.1' : for 'role:assistant' the following must be satisfied[('messages.1' : property '" + key + "' is unsupported)]")
				}
			}
		}
		return openAITextReply(stream)
	}
}

// TestReplayedReasoningReachesProviderField verifies that the assistant reasoning a
// client replays with a tool call reaches the provider in the one message member the
// provider documents, for every client format, and that the answer is billed.
func TestReplayedReasoningReachesProviderField(t *testing.T) {
	groq := []string{"role", "content", "reasoning", "tool_calls"}
	fireworks := []string{"role", "content", "reasoning_content", "tool_calls"}
	for _, tc := range []struct {
		name      string
		channel   int
		model     string
		base      string
		config    model.ChannelConfig
		protocols []string
		allowed   []string
		field     string
	}{
		{name: "groq gpt-oss", channel: channeltype.Groq, model: "openai/gpt-oss-20b", allowed: groq, field: "reasoning"},
		{name: "groq qwen", channel: channeltype.Groq, model: "qwen/qwen3.6-27b", allowed: groq, field: "reasoning"},
		{name: "groq unlisted model", channel: channeltype.Groq, model: "fixture/unlisted", allowed: groq, field: "reasoning"},
		{name: "groq model without reasoning", channel: channeltype.Groq, model: "llama-3.3-70b-versatile", allowed: []string{"role", "content", "tool_calls"}},
		{name: "groq by host", channel: channeltype.OpenAICompatible, model: "openai/gpt-oss-20b", base: "https://api.groq.com/openai/v1", allowed: groq, field: "reasoning"},
		{name: "cerebras", channel: channeltype.Cerebras, model: "gpt-oss-120b", allowed: groq, field: "reasoning"},
		{name: "fireworks", channel: channeltype.Fireworks, model: "accounts/fireworks/models/gpt-oss-120b", protocols: []string{"chat", "responses"}, allowed: fireworks, field: "reasoning_content"},
		{name: "openrouter", channel: channeltype.OpenRouter, model: "z-ai/glm-4.7", allowed: groq, field: "reasoning"},
		{name: "cloudflare", channel: channeltype.Cloudflare, model: "@cf/zai-org/glm-4.7-flash", config: model.ChannelConfig{UserID: "account-fixture"}, allowed: groq, field: "reasoning"},
		{name: "moonshot", channel: channeltype.Moonshot, model: "kimi-k2-thinking", allowed: fireworks, field: "reasoning_content"},
		{name: "siliconflow", channel: channeltype.SiliconFlow, model: "fixture/thinking", allowed: fireworks, field: "reasoning_content"},
		{name: "zai", channel: channeltype.Zai, model: "glm-4.7", allowed: fireworks, field: "reasoning_content"},
		{name: "zhipu", channel: channeltype.Zhipu, model: "glm-4.7", allowed: fireworks, field: "reasoning_content"},
		{name: "nvidia", channel: channeltype.NVIDIA, model: "fixture/thinking", allowed: fireworks, field: "reasoning_content"},
		{name: "xai by host", channel: channeltype.OpenAICompatible, model: "fixture-model", base: "https://api.x.ai/v1", allowed: fireworks, field: "reasoning_content"},
		{name: "openai by host", channel: channeltype.OpenAICompatible, model: "gpt-4o", base: "https://api.openai.com/v1", allowed: []string{"role", "content", "tool_calls"}},
	} {
		protocols := tc.protocols
		if protocols == nil {
			protocols = toolLoopProtocols
		}
		for _, protocol := range protocols {
			for _, stream := range []bool{false, true} {
				t.Run(tc.name+"/"+protocol+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
					out := runToolLoop(t, toolLoopRun{channel: tc.channel, model: tc.model, base: tc.base, config: tc.config, protocol: protocol, stream: stream, second: true, thought: true, reply: strictMessageFixture(tc.allowed, stream)})
					require.Nil(t, out.apiErr, "the provider must accept the replayed message: %+v", out.apiErr)
					require.Equal(t, "ack", parseToolLoopAnswer(t, protocol, stream, out.writer.Body.String()).text)
					require.EqualValues(t, 34, out.charge)
					messages := wireMessages(out.wire)
					require.Len(t, messages, 3)
					require.Len(t, messages[1]["tool_calls"], 1)
					for _, key := range replayedReasoningKeys {
						if key == tc.field {
							require.Equal(t, toolLoopThought, messages[1][key])
						} else {
							require.NotContains(t, messages[1], key)
						}
					}
				})
			}
		}
	}
}

// TestReplayedReasoningUnknownProvider verifies that a destination without a known
// field gets the caller's own Chat member, while conversions use reasoning_content,
// the member most compatible providers document. No provider documents "thinking".
func TestReplayedReasoningUnknownProvider(t *testing.T) {
	for protocol, field := range map[string]string{"chat": "reasoning", "responses": "reasoning_content", "messages": "reasoning_content"} {
		t.Run(protocol, func(t *testing.T) {
			out := runToolLoop(t, toolLoopRun{channel: channeltype.OpenAICompatible, model: "fixture-model", protocol: protocol, second: true, thought: true, reply: strictMessageFixture([]string{"role", "content", "tool_calls", field}, false)})
			require.Nil(t, out.apiErr, "%+v", out.apiErr)
			require.Equal(t, toolLoopThought, wireMessages(out.wire)[1][field])
		})
	}
}

// TestReplayedReasoningPassthroughKeepsUnknownMembers verifies that renaming the
// reasoning of a request that is forwarded as it came keeps every other member.
func TestReplayedReasoningPassthroughKeepsUnknownMembers(t *testing.T) {
	previous := config.EnforceIncludeUsage
	config.EnforceIncludeUsage = false
	t.Cleanup(func() { config.EnforceIncludeUsage = previous })
	body := `{"model":"fixture-model","vendor_root":{"a":1},"messages":[{"role":"user","content":"hi","vendor_note":"keep"},{"role":"assistant","reasoning":"","reasoning_content":"` + toolLoopThought + `","content":"yes","vendor_id":12345678901234567890},{"role":"user","content":"more"}],"max_tokens":64}`
	out := runToolLoop(t, toolLoopRun{channel: channeltype.OpenAICompatible, model: "fixture-model", base: "https://api.groq.com/openai/v1", protocol: "chat", body: body, reply: strictMessageFixture([]string{"role", "content", "reasoning", "vendor_id"}, false)})
	require.Nil(t, out.apiErr, "%+v", out.apiErr)
	require.JSONEq(t, `{"model":"fixture-model","vendor_root":{"a":1},"messages":[{"role":"user","content":"hi","vendor_note":"keep"},{"role":"assistant","reasoning":"`+toolLoopThought+`","content":"yes","vendor_id":12345678901234567890},{"role":"user","content":"more"}],"max_tokens":64}`, out.requests[0].Body)
	require.Contains(t, out.requests[0].Body, "12345678901234567890", "numbers are not rounded")
}
