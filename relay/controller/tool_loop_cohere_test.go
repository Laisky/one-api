package controller

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// cohereEvent renders one event of Cohere's v2 Chat stream, which is SSE with an
// event line and a data line. Parameters: name is the event type and data its JSON.
// Returns: the frame.
func cohereEvent(name, data string) string {
	return "event: " + name + "\ndata: " + data + "\n\n"
}

// cohereUsageFixture is a v2 usage: 11 input and 2 output units are billed although
// the model processed more tokens. Cohere sends all counts as doubles.
const cohereUsageFixture = `{"billed_units":{"input_tokens":11.0,"output_tokens":2.0},"tokens":{"input_tokens":480.0,"output_tokens":31.0},"cached_tokens":0}`

// cohereToolCallReply is Cohere's v2 answer that reasons, states a plan and calls
// get_weather. Parameters: stream selects SSE. Returns: the reply.
func cohereToolCallReply(stream bool) legacyWireReply {
	if !stream {
		return legacyWireReply{ContentType: "application/json", Body: `{"id":"cohere-1","finish_reason":"TOOL_CALL","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Need the weather. "}],"tool_plan":"I will look it up.","tool_calls":[{"id":"get_weather_ab12","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},"usage":` + cohereUsageFixture + `}`}
	}
	return legacyWireReply{ContentType: "text/event-stream", Body: cohereEvent("message-start", `{"id":"cohere-1","type":"message-start","delta":{"message":{"role":"assistant","content":[],"tool_plan":"","tool_calls":[],"citations":[]}}}`) +
		cohereEvent("content-start", `{"type":"content-start","index":0,"delta":{"message":{"content":{"type":"thinking","thinking":""}}}}`) +
		cohereEvent("content-delta", `{"type":"content-delta","index":0,"delta":{"message":{"content":{"thinking":"Need the "}}}}`) +
		cohereEvent("content-delta", `{"type":"content-delta","index":0,"delta":{"message":{"content":{"thinking":"weather. "}}}}`) +
		cohereEvent("content-end", `{"type":"content-end","index":0}`) +
		cohereEvent("tool-plan-delta", `{"type":"tool-plan-delta","delta":{"message":{"tool_plan":"I will "}}}`) +
		cohereEvent("tool-plan-delta", `{"type":"tool-plan-delta","delta":{"message":{"tool_plan":"look it up."}}}`) +
		cohereEvent("tool-call-start", `{"type":"tool-call-start","index":1,"delta":{"message":{"tool_calls":{"id":"get_weather_ab12","type":"function","function":{"name":"get_weather","arguments":""}}}}}`) +
		cohereEvent("tool-call-delta", `{"type":"tool-call-delta","index":1,"delta":{"message":{"tool_calls":{"function":{"arguments":"{\"city\":"}}}}}`) +
		cohereEvent("tool-call-delta", `{"type":"tool-call-delta","index":1,"delta":{"message":{"tool_calls":{"function":{"arguments":"\"Paris\"}"}}}}}`) +
		cohereEvent("tool-call-end", `{"type":"tool-call-end","index":1}`) +
		cohereEvent("message-end", `{"type":"message-end","delta":{"finish_reason":"TOOL_CALL","usage":`+cohereUsageFixture+`}}`)}
}

// cohereTextReply is Cohere's v2 answer of the text "ack". Parameters: stream selects
// SSE and usage is the usage object, or "" to leave it out. Returns: the reply.
func cohereTextReply(stream bool, usage string) legacyWireReply {
	if usage != "" {
		usage = `,"usage":` + usage
	}
	if !stream {
		return legacyWireReply{ContentType: "application/json", Body: `{"id":"cohere-2","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"ack"}]}` + usage + `}`}
	}
	return legacyWireReply{ContentType: "text/event-stream", Body: cohereTextStart +
		cohereEvent("content-end", `{"type":"content-end","index":0}`) +
		cohereEvent("message-end", `{"type":"message-end","delta":{"finish_reason":"COMPLETE"`+usage+`}}`)}
}

// cohereTextStart is a v2 stream of the text "ack" without its closing events.
var cohereTextStart = cohereEvent("message-start", `{"id":"cohere-2","type":"message-start","delta":{"message":{"role":"assistant","content":[],"tool_plan":"","tool_calls":[],"citations":[]}}}`) +
	cohereEvent("content-start", `{"type":"content-start","index":0,"delta":{"message":{"content":{"type":"text","text":""}}}}`) +
	cohereEvent("content-delta", `{"type":"content-delta","index":0,"delta":{"message":{"content":{"text":"a"}}}}`) +
	cohereEvent("content-delta", `{"type":"content-delta","index":0,"delta":{"message":{"content":{"text":"ck"}}}}`)

// cohereV2Fixture answers like POST /v2/chat and refuses what the documented schema
// refuses: another path, a role or tool_choice that v2 does not have, a tool without
// parameters, text beside tool calls (captured 2026-12-22) and a tool result without its call. Parameters: stream selects SSE.
// Returns: the provider reply function.
func cohereV2Fixture(stream bool) func(*http.Request, map[string]any) legacyWireReply {
	refuse := func(status int, message string) legacyWireReply {
		return legacyWireReply{Status: status, ContentType: "application/json", Body: `{"id":"error-1","message":"` + message + `"}`}
	}
	return func(r *http.Request, body map[string]any) legacyWireReply {
		if r.URL.Path != "/v2/chat" {
			return refuse(http.StatusNotFound, "model needs /v2/chat, got "+r.URL.Path)
		}
		if choice, stated := body["tool_choice"]; stated && choice != "REQUIRED" && choice != "NONE" {
			return refuse(http.StatusBadRequest, "invalid request: tool_choice")
		}
		for _, raw := range asList(body["tools"]) {
			function, _ := raw.(map[string]any)["function"].(map[string]any)
			if _, ok := function["parameters"].(map[string]any); !ok {
				return refuse(http.StatusBadRequest, "invalid request: tools.function.parameters is required")
			}
		}
		calls, answered := map[any]bool{}, false
		for _, message := range wireMessages(body) {
			for _, call := range asList(message["tool_calls"]) {
				calls[call.(map[string]any)["id"]] = true
			}
			if _, stated := message["content"]; stated && len(asList(message["tool_calls"])) > 0 && message["content"] != "" {
				return refuse(http.StatusBadRequest, "messages with non-empty 'tool_calls' cannot contain content items of type 'text': 'messages[1].content[0]'")
			}
			switch message["role"] {
			case "system", "user", "assistant":
			case "tool":
				if !calls[message["tool_call_id"]] || message["content"] == nil {
					return refuse(http.StatusBadRequest, "invalid request: tool message without a call")
				}
				answered = true
			default:
				return refuse(http.StatusBadRequest, "invalid request: unknown role")
			}
		}
		if len(asList(body["tools"])) > 0 && !answered {
			return cohereToolCallReply(stream)
		}
		return cohereTextReply(stream, cohereUsageFixture)
	}
}

// asList returns value as a JSON array. Parameters: value is decoded JSON. Returns:
// nil for anything else.
func asList(value any) []any {
	list, _ := value.([]any)
	return list
}

// TestCohereToolLoop verifies both rounds of a tool loop on Cohere for every client
// format: the plan, the thinking and the call reach the client, the replayed call and
// its result reach the provider, and the billed units are what the caller pays.
func TestCohereToolLoop(t *testing.T) {
	for _, protocol := range toolLoopProtocols {
		for _, stream := range []bool{false, true} {
			t.Run(protocol+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
				run := toolLoopRun{channel: channeltype.Cohere, model: "command-a-reasoning-08-2025", protocol: protocol, stream: stream, reply: cohereV2Fixture(stream)}
				first := runToolLoop(t, run)
				require.Nil(t, first.apiErr, "%+v", first.apiErr)
				answer := parseToolLoopAnswer(t, protocol, stream, first.writer.Body.String())
				requireToolLoopCall(t, protocol, answer)
				require.Contains(t, answer.thought, "Need the weather. ", "the thinking reaches the client")
				require.Contains(t, answer.thought, "I will look it up.", "the plan reaches the client")
				require.EqualValues(t, 34, first.charge, "the billed units are charged, not the tokens")
				require.EqualValues(t, 64, first.wire["max_tokens"])
				require.Equal(t, stream, first.wire["stream"] == true)
				require.Equal(t, []any{map[string]any{"type": "function", "function": map[string]any{"name": "get_weather", "description": "Get the weather",
					"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"}}}}}, first.wire["tools"])

				run.second, run.thought = true, true
				second := runToolLoop(t, run)
				require.Nil(t, second.apiErr, "the second tool round must succeed: %+v", second.apiErr)
				final := parseToolLoopAnswer(t, protocol, stream, second.writer.Body.String())
				require.Equal(t, "ack", final.text)
				require.Equal(t, map[string]string{"chat": "stop", "responses": "completed", "messages": "end_turn"}[protocol], final.finish)
				require.EqualValues(t, 34, second.charge)
				messages := wireMessages(second.wire)
				require.Len(t, messages, 3)
				require.Equal(t, map[string]any{"role": "user", "content": "Weather in Paris?"}, messages[0])
				require.Equal(t, toolLoopThought, messages[1]["tool_plan"])
				call := asList(messages[1]["tool_calls"])[0].(map[string]any)
				require.JSONEq(t, `{"city":"Paris"}`, call["function"].(map[string]any)["arguments"].(string))
				require.Equal(t, call["id"], messages[2]["tool_call_id"])
				require.Equal(t, "sunny", messages[2]["content"])
			})
		}
	}
}

// TestCohereReplayedTextBesideToolCalls verifies that a history whose assistant message
// has text beside its tool calls, as other providers and Claude clients write it, is
// accepted by Cohere with the text, and any reasoning before it, in the tool plan.
func TestCohereReplayedTextBesideToolCalls(t *testing.T) {
	const text = "I will look up the weather."
	for _, tc := range []struct{ name, protocol, body, plan string }{
		{"chat", "chat", `{"model":"command-a-reasoning-08-2025","max_tokens":64,"messages":[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","content":"` + text + `","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},{"role":"tool","tool_call_id":"c1","content":"sunny"}]`, text},
		{"chat_reasoning", "chat", `{"model":"command-a-reasoning-08-2025","max_tokens":64,"messages":[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","reasoning_content":"Paris it is.","content":[{"type":"text","text":"` + text + `"}],"tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},{"role":"tool","tool_call_id":"c1","content":"sunny"}]`, "Paris it is.\n" + text},
		{"messages", "messages", `{"model":"command-a-reasoning-08-2025","max_tokens":64,"messages":[{"role":"user","content":"Weather in Paris?"},{"role":"assistant","content":[{"type":"text","text":"` + text + `"},{"type":"tool_use","id":"c1","name":"get_weather","input":{"city":"Paris"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c1","content":"sunny"}]}]`, text},
		{"responses", "responses", `{"model":"command-a-reasoning-08-2025","max_output_tokens":64,"input":[{"role":"user","content":"Weather in Paris?"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"` + text + `"}]},{"type":"function_call","call_id":"c1","name":"get_weather","arguments":"{\"city\":\"Paris\"}"},{"type":"function_call_output","call_id":"c1","output":"sunny"}]`, text},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
				out := runToolLoop(t, toolLoopRun{channel: channeltype.Cohere, model: "command-a-reasoning-08-2025", protocol: tc.protocol, stream: stream,
					body: tc.body + map[bool]string{false: `}`, true: `,"stream":true}`}[stream], reply: cohereV2Fixture(stream)})
				require.Nil(t, out.apiErr, "%+v", out.apiErr)
				require.Equal(t, "ack", parseToolLoopAnswer(t, tc.protocol, stream, out.writer.Body.String()).text)
				var said strings.Builder
				for _, message := range wireMessages(out.wire) {
					if message["role"] != "assistant" {
						continue
					}
					content, _ := message["content"].(string)
					plan, _ := message["tool_plan"].(string)
					said.WriteString(content + plan)
				}
				require.Equal(t, tc.plan, said.String(), "no replayed text is lost")
			})
		}
	}
}

// TestCohereChatBilling verifies which count a Cohere answer is charged by: the billed
// units, else the processed tokens, else an estimate of at least what was delivered.
func TestCohereChatBilling(t *testing.T) {
	body := map[string]string{
		"chat":      `{"model":"command-r7b-12-2024","messages":[{"role":"developer","content":"Be short."},{"role":"user","content":"Say ack"}],"max_tokens":64`,
		"responses": `{"model":"command-r7b-12-2024","instructions":"Be short.","input":"Say ack","max_output_tokens":64`,
		"messages":  `{"model":"command-r7b-12-2024","system":"Be short.","messages":[{"role":"user","content":"Say ack"}],"max_tokens":64`,
	}
	for _, protocol := range toolLoopProtocols {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, usage string
				charge      int64
			}{
				{"billed units", cohereUsageFixture, 34},
				{"free of charge", `{"billed_units":{"input_tokens":11,"output_tokens":0},"tokens":{"input_tokens":480,"output_tokens":31}}`, 22},
				{"tokens only", `{"tokens":{"input_tokens":7,"output_tokens":3}}`, 7*2 + 3*6},
				{"no usage", "", -1},
			} {
				t.Run(protocol+map[bool]string{false: "/json/", true: "/stream/"}[stream]+tc.name, func(t *testing.T) {
					request := body[protocol] + map[bool]string{false: `}`, true: `,"stream":true}`}[stream]
					out := runToolLoop(t, toolLoopRun{channel: channeltype.Cohere, model: "command-r7b-12-2024", protocol: protocol, stream: stream, body: request,
						reply: func(*http.Request, map[string]any) legacyWireReply { return cohereTextReply(stream, tc.usage) }})
					require.Nil(t, out.apiErr, "%+v", out.apiErr)
					require.Equal(t, "ack", parseToolLoopAnswer(t, protocol, stream, out.writer.Body.String()).text)
					messages := wireMessages(out.wire)
					require.Len(t, messages, 2)
					require.Equal(t, map[string]any{"role": "system", "content": "Be short."}, messages[0])
					if tc.charge < 0 {
						require.GreaterOrEqual(t, out.charge, int64(64*6), "an answer without usage never costs less than its reservation")
						return
					}
					require.Equal(t, tc.charge, out.charge)
				})
			}
		}
	}
}

// TestCohereInterruptedStreamIsBilled verifies that a stream that breaks after its
// first text is charged for what was delivered and is not reported as complete.
func TestCohereInterruptedStreamIsBilled(t *testing.T) {
	for _, protocol := range toolLoopProtocols {
		for name, truncate := range map[string]bool{"early end": false, "broken connection": true} {
			t.Run(protocol+"/"+name, func(t *testing.T) {
				out := runToolLoop(t, toolLoopRun{channel: channeltype.Cohere, model: "command-r7b-12-2024", protocol: protocol, stream: true, body: map[string]string{
					"chat":      `{"model":"command-r7b-12-2024","messages":[{"role":"user","content":"Say ack"}],"max_tokens":64,"stream":true}`,
					"responses": `{"model":"command-r7b-12-2024","input":"Say ack","max_output_tokens":64,"stream":true}`,
					"messages":  `{"model":"command-r7b-12-2024","messages":[{"role":"user","content":"Say ack"}],"max_tokens":64,"stream":true}`,
				}[protocol], reply: func(*http.Request, map[string]any) legacyWireReply {
					return legacyWireReply{ContentType: "text/event-stream", Body: cohereTextStart, Truncate: truncate}
				}})
				raw := out.writer.Body.String()
				require.Contains(t, raw, "ck", "the delivered text reached the client: %+v", out.apiErr)
				require.Positive(t, out.charge, "delivered output is never free")
				require.NotContains(t, raw, `"finish_reason":"stop"`)
				require.NotContains(t, raw, "message_stop")
				require.NotContains(t, raw, "response.completed")
				if protocol == "responses" {
					require.Contains(t, raw, "event: response.failed")
					require.Contains(t, raw, "upstream_stream_incomplete")
				}
			})
		}
	}
}

// TestCohereRequestFields verifies the mapping of request controls to Cohere's v2
// fields and that what v2 does not have is refused instead of dropped.
func TestCohereRequestFields(t *testing.T) {
	const model = "command-a-reasoning-08-2025"
	user := `"messages":[{"role":"user","content":"hi"}]`
	tool := `"tools":[{"type":"function","function":{"name":"now"}},{"type":"function","function":{"name":"get_weather","strict":true,"parameters":` + toolLoopSchema + `}}]`
	run := func(t *testing.T, protocol, modelName, fields string) toolLoopOutcome {
		t.Helper()
		return runToolLoop(t, toolLoopRun{channel: channeltype.Cohere, model: modelName, protocol: protocol, body: `{"model":"` + modelName + `",` + fields + `}`,
			reply: func(*http.Request, map[string]any) legacyWireReply { return cohereTextReply(false, cohereUsageFixture) }})
	}
	for _, tc := range []struct {
		name, protocol, fields, field string
		want                          any
	}{
		{"output limit", "chat", user + `,"max_completion_tokens":99`, "max_tokens", 99.0},
		{"stop text", "chat", user + `,"stop":"END"`, "stop_sequences", []any{"END"}},
		{"stop list", "chat", user + `,"stop":["A","B"]`, "stop_sequences", []any{"A", "B"}},
		{"claude stop", "messages", user + `,"max_tokens":64,"stop_sequences":["A"]`, "stop_sequences", []any{"A"}},
		{"json mode", "chat", user + `,"response_format":{"type":"json_object"}`, "response_format", map[string]any{"type": "json_object"}},
		{"json schema", "chat", user + `,"response_format":{"type":"json_schema","json_schema":{"name":"x","schema":` + toolLoopSchema + `}}`, "response_format",
			map[string]any{"type": "json_object", "json_schema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"}}}},
		{"required tool", "chat", user + `,` + tool + `,"tool_choice":"required"`, "tool_choice", "REQUIRED"},
		{"no tool", "chat", user + `,` + tool + `,"tool_choice":"none"`, "tool_choice", "NONE"},
		{"auto tool", "chat", user + `,` + tool + `,"tool_choice":"auto"`, "tool_choice", nil},
		{"named tool", "chat", user + `,` + tool + `,"tool_choice":{"type":"function","function":{"name":"get_weather"}}`, "tool_choice", "REQUIRED"},
		{"effort", "chat", user + `,"reasoning_effort":"high"`, "thinking", map[string]any{"type": "enabled"}},
		{"no effort", "chat", user + `,"reasoning_effort":"none"`, "thinking", map[string]any{"type": "disabled"}},
		{"responses effort", "responses", `"input":"hi","reasoning":{"effort":"none"}`, "thinking", map[string]any{"type": "disabled"}},
		{"claude budget", "messages", user + `,"max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048}`, "thinking", map[string]any{"type": "enabled", "token_budget": 2048.0}},
		{"claude disabled", "messages", user + `,"max_tokens":64,"thinking":{"type":"disabled"}`, "thinking", map[string]any{"type": "disabled"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := run(t, tc.protocol, model, tc.fields)
			require.Nil(t, out.apiErr, "%+v", out.apiErr)
			if tc.want == nil {
				require.NotContains(t, out.wire, tc.field)
				return
			}
			require.Equal(t, tc.want, out.wire[tc.field])
		})
	}

	t.Run("named tool is the only one offered", func(t *testing.T) {
		out := run(t, "chat", model, user+`,`+tool+`,"tool_choice":{"type":"function","function":{"name":"get_weather"}}`)
		tools := asList(out.wire["tools"])
		require.Len(t, tools, 1)
		require.Equal(t, "get_weather", tools[0].(map[string]any)["function"].(map[string]any)["name"])
	})
	t.Run("a tool without parameters has an empty schema", func(t *testing.T) {
		out := run(t, "chat", model, user+`,`+tool)
		tools := asList(out.wire["tools"])
		require.Len(t, tools, 2)
		require.Equal(t, map[string]any{"type": "object", "properties": map[string]any{}}, tools[0].(map[string]any)["function"].(map[string]any)["parameters"])
	})
	t.Run("image", func(t *testing.T) {
		image := `{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo=","detail":"low"}}`
		out := run(t, "chat", "command-a-vision-07-2025", `"messages":[{"role":"user","content":[{"type":"text","text":"What is it?"},`+image+`]}]`)
		require.Nil(t, out.apiErr, "%+v", out.apiErr)
		require.Equal(t, []any{map[string]any{"type": "text", "text": "What is it?"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0KGgo=", "detail": "low"}}}, wireMessages(out.wire)[0]["content"])
	})
	t.Run("no thinking control for a model without reasoning", func(t *testing.T) {
		out := run(t, "chat", "command-r7b-12-2024", user+`,"reasoning_effort":"high"`)
		require.Nil(t, out.apiErr, "%+v", out.apiErr)
		require.NotContains(t, out.wire, "thinking")
	})

	for name, tc := range map[string][2]string{
		"web search suffix": {"command-r-internet", user},
		"audio input":       {model, `"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]`},
		"custom tool":       {model, user + `,"tools":[{"type":"custom","custom":{"name":"shell"}}]`},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			out := run(t, "chat", tc[0], tc[1])
			require.NotNil(t, out.apiErr)
			require.Equal(t, http.StatusBadRequest, out.apiErr.StatusCode, "%+v", out.apiErr)
			require.Empty(t, out.requests, "the provider is not contacted")
			require.Zero(t, out.charge)
		})
	}
}

// TestCohereFailures verifies how failures of the v2 API reach the client: a refusal
// keeps its status and message, and a generation that failed is an error, not an
// empty answer.
func TestCohereFailures(t *testing.T) {
	const body = `{"model":"command-r7b-12-2024","messages":[{"role":"user","content":"hi"}],"max_tokens":64`
	t.Run("refused", func(t *testing.T) {
		out := runToolLoop(t, toolLoopRun{channel: channeltype.Cohere, model: "command-r7b-12-2024", protocol: "chat", body: body + `}`, reply: func(*http.Request, map[string]any) legacyWireReply {
			return legacyWireReply{Status: http.StatusBadRequest, ContentType: "application/json", Body: `{"id":"e1","message":"invalid request: bad field"}`}
		}})
		require.NotNil(t, out.apiErr)
		require.Equal(t, http.StatusBadRequest, out.apiErr.StatusCode)
		require.Contains(t, out.apiErr.Message, "invalid request: bad field")
		require.Zero(t, out.charge)
	})
	for _, stream := range []bool{false, true} {
		t.Run("failed generation"+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
			reply := legacyWireReply{ContentType: "application/json", Body: `{"id":"x","finish_reason":"ERROR","message":{"role":"assistant","content":[]},"usage":{"billed_units":{"input_tokens":0,"output_tokens":0}}}`}
			request := body + `}`
			if stream {
				request = body + `,"stream":true}`
				reply = legacyWireReply{ContentType: "text/event-stream", Body: strings.SplitAfterN(cohereTextStart, "\n\n", 2)[0] +
					cohereEvent("message-end", `{"type":"message-end","delta":{"error":"the model is overloaded","finish_reason":"ERROR","usage":{"billed_units":{"input_tokens":0,"output_tokens":0}}}}`)}
			}
			out := runToolLoop(t, toolLoopRun{channel: channeltype.Cohere, model: "command-r7b-12-2024", protocol: "chat", stream: stream, body: request, reply: func(*http.Request, map[string]any) legacyWireReply { return reply }})
			require.NotNil(t, out.apiErr, "body %s", out.writer.Body.String())
			require.Equal(t, http.StatusBadGateway, out.apiErr.StatusCode)
			if stream {
				require.Contains(t, out.apiErr.Message, "the model is overloaded")
			}
		})
	}
}
