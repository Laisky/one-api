package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// glmFixture answers like the GLM v4 Chat API: a message without usable content is
// error 1213, and a tool result that is no string or a tool_choice in another
// format than Chat's is error 1210. Parameters: stream selects SSE. Returns: the
// provider reply function.
func glmFixture(stream bool) func(*http.Request, map[string]any) legacyWireReply {
	refuse := func(code, message string) legacyWireReply {
		return legacyWireReply{Status: http.StatusBadRequest, ContentType: "application/json", Body: `{"error":{"code":"` + code + `","message":"` + message + `"}}`}
	}
	return func(_ *http.Request, body map[string]any) legacyWireReply {
		if choice, stated := body["tool_choice"]; stated {
			if fields, object := choice.(map[string]any); object && fields["type"] != "function" {
				return refuse("1210", "API 调用参数有误，请检查文档。")
			}
		}
		answered := false
		for _, message := range wireMessages(body) {
			_, calls := message["tool_calls"].([]any)
			content, text := message["content"].(string)
			if !calls && (message["content"] == nil || (text && content == "")) {
				return refuse("1213", "未正常接收到prompt参数。")
			}
			if message["role"] == "tool" {
				if !text || message["tool_call_id"] == "" {
					return refuse("1210", "API 调用参数有误，请检查文档。")
				}
				answered = true
			}
		}
		if answered {
			return openAITextReply(stream)
		}
		return openAIToolCallReply(stream)
	}
}

// TestGLMToolLoop verifies both rounds of a tool loop on the two GLM channels for
// every client format: declarations, the replayed call, its result and the
// reasoning reach the provider in GLM's Chat form, and the provider usage is billed.
func TestGLMToolLoop(t *testing.T) {
	for name, channel := range map[string]int{"zhipu": channeltype.Zhipu, "zai": channeltype.Zai} {
		for _, protocol := range toolLoopProtocols {
			for _, stream := range []bool{false, true} {
				t.Run(name+"/"+protocol+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
					run := toolLoopRun{channel: channel, model: "glm-4.5-air", protocol: protocol, stream: stream, reply: glmFixture(stream)}
					first := runToolLoop(t, run)
					require.Nil(t, first.apiErr, "%+v", first.apiErr)
					requireToolLoopCall(t, protocol, parseToolLoopAnswer(t, protocol, stream, first.writer.Body.String()))
					require.EqualValues(t, 34, first.charge)
					require.EqualValues(t, 64, first.wire["max_tokens"], "the output limit reaches GLM's own field: %v", first.wire)
					tools := first.wire["tools"].([]any)
					require.Len(t, tools, 1)
					function := tools[0].(map[string]any)["function"].(map[string]any)
					require.Equal(t, "get_weather", function["name"])
					require.Equal(t, []any{"city"}, function["parameters"].(map[string]any)["required"])

					run.second, run.thought = true, true
					second := runToolLoop(t, run)
					require.Nil(t, second.apiErr, "the second tool round must succeed: %+v", second.apiErr)
					require.Equal(t, "/api/paas/v4/chat/completions", second.requests[0].Path)
					require.Equal(t, "ack", parseToolLoopAnswer(t, protocol, stream, second.writer.Body.String()).text)
					require.EqualValues(t, 34, second.charge)
					messages := wireMessages(second.wire)
					require.Len(t, messages, 3)
					call := messages[1]["tool_calls"].([]any)[0].(map[string]any)
					require.Contains(t, toolLoopCallID, call["id"])
					require.NotEmpty(t, call["id"])
					require.JSONEq(t, `{"city":"Paris"}`, call["function"].(map[string]any)["arguments"].(string))
					require.Equal(t, toolLoopThought, messages[1]["reasoning_content"])
					require.Equal(t, call["id"], messages[2]["tool_call_id"])
					require.Equal(t, "sunny", messages[2]["content"])
				})
			}
		}
	}
}

// TestGLMToolChoice verifies the tool choices of every client format. GLM documents
// "auto" only: "none" is stated by offering no tool, and a forced choice keeps the
// Chat form so that the provider decides about it.
func TestGLMToolChoice(t *testing.T) {
	named := map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}}
	for _, tc := range []struct {
		protocol, choice string
		want             any
	}{
		{"messages", `{"type":"auto"}`, "auto"},
		{"messages", `{"type":"any"}`, "required"},
		{"messages", `{"type":"tool","name":"get_weather"}`, named},
		{"messages", `{"type":"none"}`, nil},
		{"chat", `"auto"`, "auto"},
		{"chat", `"none"`, nil},
		{"responses", `"none"`, nil},
	} {
		t.Run(tc.protocol+tc.choice, func(t *testing.T) {
			out := runToolLoop(t, toolLoopRun{channel: channeltype.Zhipu, model: "glm-4.5-air", protocol: tc.protocol, choice: tc.choice, reply: glmFixture(false)})
			require.Nil(t, out.apiErr, "%+v", out.apiErr)
			if tc.want == nil {
				require.NotContains(t, out.wire, "tool_choice")
				require.NotContains(t, out.wire, "tools", "no tool can be called")
				return
			}
			require.Equal(t, tc.want, out.wire["tool_choice"])
			require.Contains(t, out.wire, "tools")
		})
	}
}

// TestGLMForbiddenCall verifies that no client format can get a call that it forbids. GLM
// documents no "none", and glm-5.3-flash calls a declared tool in spite of it, so the
// declaration must stay out, also while the history replays an earlier call.
func TestGLMForbiddenCall(t *testing.T) {
	for name, channel := range map[string]int{"zhipu": channeltype.Zhipu, "zai": channeltype.Zai} {
		for protocol, choice := range map[string]string{"chat": `"none"`, "responses": `"none"`, "messages": `{"type":"none"}`} {
			for _, second := range []bool{false, true} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/replayed=%t/stream=%t", name, protocol, second, stream), func(t *testing.T) {
						calls := glmFixture(stream)
						out := runToolLoop(t, toolLoopRun{channel: channel, model: "glm-5.3-flash", protocol: protocol, choice: choice, second: second, stream: stream,
							reply: func(r *http.Request, body map[string]any) legacyWireReply {
								if len(asList(body["tools"])) == 0 {
									return openAITextReply(stream)
								}
								return calls(r, body)
							}})
						require.Nil(t, out.apiErr, "%+v", out.apiErr)
						require.NotContains(t, out.wire, "tools")
						require.NotContains(t, out.wire, "tool_choice")
						require.Equal(t, second, len(wireMessages(out.wire)) == 3, "the history stays: %v", out.wire)
						answer := parseToolLoopAnswer(t, protocol, stream, out.writer.Body.String())
						require.Equal(t, "ack", answer.text)
						require.Empty(t, answer.calls)
						require.EqualValues(t, 34, out.charge)
					})
				}
			}
		}
	}
}

// TestZhipuV3RefusesTools verifies that the legacy v3 API, which has no tools,
// refuses a request with tools or tool history instead of dropping them.
func TestZhipuV3RefusesTools(t *testing.T) {
	requireToolsRefused(t, toolLoopRun{channel: channeltype.Zhipu, model: "chatglm_turbo"})
}

// requireToolsRefused verifies for every client format and both tool rounds that a
// provider without tools answers HTTP 400 before any provider contact and free of
// charge. Parameters: t owns the subtests and run names the channel and model.
func requireToolsRefused(t *testing.T, run toolLoopRun) {
	t.Helper()
	run.reply = func(*http.Request, map[string]any) legacyWireReply {
		return legacyWireReply{Status: http.StatusInternalServerError}
	}
	for _, protocol := range toolLoopProtocols {
		for _, second := range []bool{false, true} {
			t.Run(protocol+map[bool]string{false: "/declared", true: "/replayed"}[second], func(t *testing.T) {
				run.protocol, run.second = protocol, second
				out := runToolLoop(t, run)
				require.NotNil(t, out.apiErr, "tools must not be dropped silently: %+v", out.requests)
				require.Equal(t, http.StatusBadRequest, out.apiErr.StatusCode, "%+v", out.apiErr)
				require.Contains(t, out.apiErr.Message, "tool")
				require.Empty(t, out.requests, "the provider is not contacted")
				require.Zero(t, out.charge)
			})
		}
	}
}
