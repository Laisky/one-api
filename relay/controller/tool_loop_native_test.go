package controller

import (
	"cmp"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// nativeToolProvider is a provider with its own wire format and with function tools.
type nativeToolProvider struct {
	run toolLoopRun
	// thinks marks a provider whose fixture answers with reasoning.
	thinks bool
	// callID is the provider's identity of the call, empty when it has none.
	callID string
	// tools and history check the wire of the first and of the second round.
	tools, history func(t *testing.T, body map[string]any)
}

// toolLoopSchemaObject returns the decoded parameter schema of the caller's tool.
func toolLoopSchemaObject() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"}}
}

// nativeWireReply builds a fixture answer. Parameters: stream selects the stream
// type and the event texts, and events are joined with their terminators. Returns: the
// provider reply.
func nativeWireReply(stream bool, streamType, buffered string, events ...string) legacyWireReply {
	if !stream {
		return legacyWireReply{ContentType: "application/json", Body: buffered}
	}
	return legacyWireReply{ContentType: streamType, Body: strings.Join(events, "")}
}

// aliToolFixture answers like DashScope's native text generation: it refuses a tool
// message without its call, streams a call in pieces whose later parts have an empty id
// and no index, and reports the usage of the whole answer in every event. Parameters:
// stream selects SSE. Returns: the reply function.
func aliToolFixture(stream bool) func(*http.Request, map[string]any) legacyWireReply {
	event := func(message, finish string) string {
		return `data:{"output":{"choices":[{"message":` + message + `,"finish_reason":"` + finish + `"}]},"usage":{"input_tokens":11,"output_tokens":2,"total_tokens":13},"request_id":"r1"}` + "\n\n"
	}
	return func(r *http.Request, body map[string]any) legacyWireReply {
		input, _ := body["input"].(map[string]any)
		calls, answered := map[any]bool{}, false
		for _, raw := range asList(input["messages"]) {
			message := raw.(map[string]any)
			if _, text := message["content"].(string); !text {
				return legacyWireReply{Status: http.StatusBadRequest, ContentType: "application/json", Body: `{"code":"InvalidParameter","message":"messages.content must be a string","request_id":"r1"}`}
			}
			for _, call := range asList(message["tool_calls"]) {
				calls[call.(map[string]any)["id"]] = true
			}
			if message["role"] == "tool" {
				if !calls[message["tool_call_id"]] {
					return legacyWireReply{Status: http.StatusBadRequest, ContentType: "application/json", Body: `{"code":"InvalidParameter","message":"messages with role tool must follow tool_calls","request_id":"r1"}`}
				}
				answered = true
			}
		}
		parameters, _ := body["parameters"].(map[string]any)
		if len(asList(parameters["tools"])) == 0 || answered {
			return nativeWireReply(stream, "text/event-stream",
				`{"output":{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ack"}}]},"usage":{"input_tokens":11,"output_tokens":2,"total_tokens":13},"request_id":"r1"}`,
				event(`{"role":"assistant","content":"ack"}`, "null"), event(`{"role":"assistant","content":""}`, "stop"))
		}
		return nativeWireReply(stream, "text/event-stream",
			`{"output":{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","reasoning_content":"`+toolLoopThought+`","tool_calls":[{"id":"`+toolLoopCallID+`","type":"function","index":0,"function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]}}]},"usage":{"input_tokens":11,"output_tokens":2,"total_tokens":13},"request_id":"r1"}`,
			event(`{"role":"assistant","content":"","reasoning_content":"`+toolLoopThought+`"}`, "null"),
			event(`{"role":"assistant","content":"","tool_calls":[{"id":"`+toolLoopCallID+`","type":"function","function":{"name":"get_weather","arguments":""}}]}`, "null"),
			event(`{"role":"assistant","content":"","tool_calls":[{"id":"","type":"function","function":{"arguments":"{\"city\":"}}]}`, "null"),
			event(`{"role":"assistant","content":"","tool_calls":[{"id":"","type":"function","function":{"arguments":"\"Paris\"}"}}]}`, "null"),
			event(`{"role":"assistant","content":""}`, "tool_calls"))
	}
}

// tencentToolFixture answers like Hunyuan's ChatCompletions action: schemas are JSON
// text, every stream piece repeats the identity of its call, and a message with replayed
// reasoning is refused. Parameters: stream selects SSE. Returns: the reply function.
func tencentToolFixture(stream bool) func(*http.Request, map[string]any) legacyWireReply {
	refuse := func(message string) legacyWireReply {
		return legacyWireReply{ContentType: "application/json", Body: `{"Response":{"Error":{"Code":"InvalidParameter","Message":"` + message + `"},"RequestId":"r1"}}`}
	}
	event := func(delta, finish string) string {
		return `data:{"Choices":[{"Index":0,"Delta":` + delta + `,"FinishReason":"` + finish + `"}],"Usage":{"PromptTokens":11,"CompletionTokens":2,"TotalTokens":13},"Id":"r1"}` + "\n\n"
	}
	return func(_ *http.Request, body map[string]any) legacyWireReply {
		answered := false
		for _, raw := range asList(body["Messages"]) {
			message := raw.(map[string]any)
			if message["ReasoningContent"] != nil {
				return refuse("ReasoningContent is not allowed in Messages")
			}
			answered = answered || message["Role"] == "tool"
		}
		for _, raw := range asList(body["Tools"]) {
			function, _ := raw.(map[string]any)["Function"].(map[string]any)
			if _, text := function["Parameters"].(string); !text {
				return refuse("Tools.Function.Parameters must be a string")
			}
		}
		if len(asList(body["Tools"])) == 0 || answered {
			return nativeWireReply(stream, "text/event-stream",
				`{"Response":{"Choices":[{"FinishReason":"stop","Message":{"Role":"assistant","Content":"ack"}}],"Usage":{"PromptTokens":11,"CompletionTokens":2,"TotalTokens":13},"RequestId":"r1"}}`,
				event(`{"Role":"assistant","Content":"ack"}`, ""), event(`{"Role":"assistant","Content":""}`, "stop"))
		}
		piece := func(name, arguments string) string {
			return event(`{"Role":"assistant","Content":"","ToolCalls":[{"Id":"`+toolLoopCallID+`","Type":"function","Index":0,"Function":{"Name":"`+name+`","Arguments":"`+arguments+`"}}]}`, "")
		}
		return nativeWireReply(stream, "text/event-stream",
			`{"Response":{"Choices":[{"FinishReason":"tool_calls","Message":{"Role":"assistant","Content":"","ReasoningContent":"`+toolLoopThought+`","ToolCalls":[{"Id":"`+toolLoopCallID+`","Type":"function","Index":0,"Function":{"Name":"get_weather","Arguments":"{\"city\":\"Paris\"}"}}]}}],"Usage":{"PromptTokens":11,"CompletionTokens":2,"TotalTokens":13},"RequestId":"r1"}}`,
			event(`{"Role":"assistant","ReasoningContent":"`+toolLoopThought+`"}`, ""),
			piece("get_weather", ""), piece("get_weather", `{\"city\":`), piece("get_weather", `\"Paris\"}`),
			event(`{"Role":"assistant","Content":""}`, "tool_calls"))
	}
}

// ollamaToolFixture answers like POST /api/chat: arguments are JSON objects in both
// directions, a call has no identity, and the reason of an answer with calls is "stop".
// Parameters: stream selects NDJSON. Returns: the reply function.
func ollamaToolFixture(stream bool) func(*http.Request, map[string]any) legacyWireReply {
	const usage = `"done_reason":"stop","done":true,"prompt_eval_count":11,"eval_count":2}`
	return func(_ *http.Request, body map[string]any) legacyWireReply {
		answered := false
		for _, message := range wireMessages(body) {
			for _, call := range asList(message["tool_calls"]) {
				function, _ := call.(map[string]any)["function"].(map[string]any)
				if _, object := function["arguments"].(map[string]any); !object {
					return legacyWireReply{Status: http.StatusBadRequest, ContentType: "application/json", Body: `{"error":"json: cannot unmarshal string into Go struct field ToolCallFunctionArguments"}`}
				}
			}
			answered = answered || message["role"] == "tool"
		}
		if len(asList(body["tools"])) == 0 || answered {
			return nativeWireReply(stream, "application/x-ndjson",
				`{"model":"llama3","message":{"role":"assistant","content":"ack"},`+usage,
				`{"model":"llama3","message":{"role":"assistant","content":"ack"},"done":false}`+"\n", `{"model":"llama3","message":{"role":"assistant","content":""},`+usage+"\n")
		}
		const call = `"tool_calls":[{"function":{"index":0,"name":"get_weather","arguments":{"city":"Paris"}}}]`
		return nativeWireReply(stream, "application/x-ndjson",
			`{"model":"llama3","message":{"role":"assistant","content":"","thinking":"`+toolLoopThought+`",`+call+`},`+usage,
			`{"model":"llama3","message":{"role":"assistant","content":"","thinking":"`+toolLoopThought+`"},"done":false}`+"\n",
			`{"model":"llama3","message":{"role":"assistant","content":"",`+call+`},"done":false}`+"\n",
			`{"model":"llama3","message":{"role":"assistant","content":""},`+usage+"\n")
	}
}

// nativeToolProviders returns the providers under test. Parameters: stream selects the
// kind of their answers. Returns: the cases by name.
func nativeToolProviders(stream bool) map[string]nativeToolProvider {
	chatTools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "get_weather", "description": "Get the weather", "parameters": toolLoopSchemaObject()}}}
	return map[string]nativeToolProvider{
		"ali": {
			run:    toolLoopRun{channel: channeltype.Ali, model: "qwen-plus", reply: aliToolFixture(stream)},
			thinks: true, callID: toolLoopCallID,
			tools: func(t *testing.T, body map[string]any) {
				parameters := body["parameters"].(map[string]any)
				require.Equal(t, chatTools, parameters["tools"])
				require.EqualValues(t, 64, parameters["max_tokens"])
				require.Equal(t, "message", parameters["result_format"])
			},
			history: func(t *testing.T, body map[string]any) {
				messages := asList(body["input"].(map[string]any)["messages"])
				require.Len(t, messages, 3)
				call := messages[1].(map[string]any)
				require.Equal(t, "assistant", call["role"])
				require.Equal(t, "", call["content"])
				require.Equal(t, toolLoopThought, call["reasoning_content"])
				made := asList(call["tool_calls"])[0].(map[string]any)
				require.Equal(t, "function", made["type"])
				require.Equal(t, map[string]any{"name": "get_weather", "arguments": `{"city":"Paris"}`}, made["function"])
				require.Equal(t, map[string]any{"role": "tool", "content": "sunny", "tool_call_id": made["id"]}, messages[2])
			},
		},
		"tencent": {
			run:    toolLoopRun{channel: channeltype.Tencent, model: "hunyuan-turbos-latest", key: "1|tencent-secret-id|tencent-secret-key", reply: tencentToolFixture(stream)},
			thinks: true, callID: toolLoopCallID,
			tools: func(t *testing.T, body map[string]any) {
				tools := asList(body["Tools"])
				require.Len(t, tools, 1)
				function := tools[0].(map[string]any)["Function"].(map[string]any)
				require.Equal(t, "function", tools[0].(map[string]any)["Type"])
				require.Equal(t, "get_weather", function["Name"])
				require.Equal(t, "Get the weather", function["Description"])
				require.JSONEq(t, toolLoopSchema, function["Parameters"].(string))
				require.NotContains(t, body, "tools")
			},
			history: func(t *testing.T, body map[string]any) {
				messages := asList(body["Messages"])
				require.Len(t, messages, 3)
				call := messages[1].(map[string]any)
				require.Equal(t, "assistant", call["Role"])
				made := asList(call["ToolCalls"])[0].(map[string]any)
				require.Equal(t, "function", made["Type"])
				require.Equal(t, map[string]any{"Name": "get_weather", "Arguments": `{"city":"Paris"}`}, made["Function"])
				require.Equal(t, map[string]any{"Role": "tool", "Content": "sunny", "ToolCallId": made["Id"]}, messages[2])
			},
		},
		"ollama": {
			run:    toolLoopRun{channel: channeltype.Ollama, model: "llama3", reply: ollamaToolFixture(stream)},
			thinks: true,
			tools: func(t *testing.T, body map[string]any) {
				require.Equal(t, chatTools, body["tools"])
				require.EqualValues(t, 64, body["options"].(map[string]any)["num_predict"])
				require.Equal(t, stream, body["stream"])
			},
			history: func(t *testing.T, body map[string]any) {
				messages := wireMessages(body)
				require.Len(t, messages, 3)
				require.Equal(t, "assistant", messages[1]["role"])
				require.Equal(t, toolLoopThought, messages[1]["thinking"])
				made := asList(messages[1]["tool_calls"])[0].(map[string]any)["function"].(map[string]any)
				require.Equal(t, "get_weather", made["name"])
				require.Equal(t, map[string]any{"city": "Paris"}, made["arguments"])
				require.Equal(t, "tool", messages[2]["role"])
				require.Equal(t, "sunny", messages[2]["content"])
				require.Equal(t, "get_weather", messages[2]["tool_name"], "Ollama finds the call by its name")
			},
		},
	}
}

// TestNativeProviderToolLoop verifies both rounds of a tool loop for the providers with
// their own wire format, for every client format. The declared tool, the call and its
// result reach the provider, the call and the reasoning reach the client, and the
// reported tokens are the charge.
func TestNativeProviderToolLoop(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for name, provider := range nativeToolProviders(stream) {
			for _, protocol := range toolLoopProtocols {
				t.Run(name+"/"+protocol+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
					run := provider.run
					run.protocol, run.stream = protocol, stream
					first := runToolLoop(t, run)
					require.Nil(t, first.apiErr, "%+v", first.apiErr)
					provider.tools(t, first.wire)
					answer := parseToolLoopAnswer(t, protocol, stream, first.writer.Body.String())
					require.Len(t, answer.calls, 1, first.writer.Body.String())
					require.JSONEq(t, `{"city":"Paris"}`, answer.calls["get_weather"], first.writer.Body.String())
					require.Len(t, answer.ids, 1)
					require.NotEmpty(t, answer.ids[0], "a client answers the call by its identity")
					if provider.callID != "" {
						require.Contains(t, answer.ids[0], strings.TrimPrefix(provider.callID, "call_"))
					}
					require.Equal(t, map[string]string{"chat": "tool_calls", "responses": "completed", "messages": "tool_use"}[protocol], answer.finish)
					require.Contains(t, answer.thought, toolLoopThought, "the reasoning reaches the client")
					require.EqualValues(t, 34, first.charge)

					run.second, run.thought = true, true
					second := runToolLoop(t, run)
					require.Nil(t, second.apiErr, "the second tool round must succeed: %+v", second.apiErr)
					provider.history(t, second.wire)
					final := parseToolLoopAnswer(t, protocol, stream, second.writer.Body.String())
					require.Equal(t, "ack", final.text)
					require.Empty(t, final.calls)
					require.Equal(t, map[string]string{"chat": "stop", "responses": "completed", "messages": "end_turn"}[protocol], final.finish)
					require.EqualValues(t, 34, second.charge)
				})
			}
		}
	}
}

// TestNativeProviderToolChoice verifies that each tool choice reaches the provider in
// its own form, and that a choice which the provider cannot express is refused.
func TestNativeProviderToolChoice(t *testing.T) {
	const named = `{"type":"function","function":{"name":"get_weather"}}`
	wireChoice := map[string]func(body map[string]any) any{
		"ali":     func(body map[string]any) any { return body["parameters"].(map[string]any)["tool_choice"] },
		"tencent": func(body map[string]any) any { return body["ToolChoice"] },
		"ollama":  func(body map[string]any) any { return len(asList(body["tools"])) },
	}
	aliNamed := map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}}
	for _, tc := range []struct {
		provider, choice string
		protocol         string // chat when empty
		want             any
		refused          bool
	}{
		{provider: "ali", protocol: "responses", choice: `{"type":"function","name":"get_weather"}`, want: aliNamed},
		{provider: "ali", protocol: "messages", choice: `{"type":"tool","name":"get_weather"}`, want: aliNamed},
		{provider: "tencent", protocol: "messages", choice: `{"type":"any"}`, want: "custom"},
		{provider: "ollama", protocol: "messages", choice: `{"type":"any"}`, refused: true},
		{provider: "ali", choice: `"auto"`},
		{provider: "ali", choice: `"none"`, want: "none"},
		{provider: "ali", choice: named, want: aliNamed},
		{provider: "ali", choice: `"required"`, want: aliNamed}, // Qwen knows only the named form
		{provider: "ali", choice: `{"type":"function","function":{"name":"unknown"}}`, refused: true},
		{provider: "tencent", choice: `"auto"`, want: "auto"},
		{provider: "tencent", choice: `"none"`, want: "none"},
		{provider: "tencent", choice: named, want: "custom"},
		{provider: "tencent", choice: `"required"`, want: "custom"},
		{provider: "ollama", choice: `"auto"`, want: 1},
		{provider: "ollama", choice: `"none"`, want: 0},
		{provider: "ollama", choice: named, refused: true},
		{provider: "ollama", choice: `"required"`, refused: true},
	} {
		protocol := cmp.Or(tc.protocol, "chat")
		t.Run(tc.provider+"/"+protocol+"/"+tc.choice, func(t *testing.T) {
			run := nativeToolProviders(false)[tc.provider].run
			run.protocol, run.choice = protocol, tc.choice
			out := runToolLoop(t, run)
			if tc.refused {
				require.NotNil(t, out.apiErr)
				require.Equal(t, http.StatusBadRequest, out.apiErr.StatusCode, "%+v", out.apiErr)
				require.Contains(t, out.apiErr.Message, "tool_choice")
				require.Empty(t, out.requests)
				require.Zero(t, out.charge)
				return
			}
			require.Nil(t, out.apiErr, "%+v", out.apiErr)
			require.Equal(t, tc.want, wireChoice[tc.provider](out.wire))
			if tc.want == "custom" {
				require.Equal(t, asList(out.wire["Tools"])[0], out.wire["CustomTool"], "the forced tool is stated next to the choice")
			}
		})
	}
}

// nativeProvidersWithoutTools are the channels whose API has no function tools, with
// what they need to accept a request. Xunfei is not among them: its websocket host is
// fixed, so a fixture cannot answer it, and its own package tests the conversion.
func nativeProvidersWithoutTools() map[string]toolLoopRun {
	return map[string]toolLoopRun{
		"baidu":     {channel: channeltype.Baidu, model: "ERNIE-4.0-8K", key: "baidu-tool-client|baidu-tool-secret"},
		"replicate": {channel: channeltype.Replicate, model: "meta/meta-llama-3-70b-instruct"},
		"coze":      {channel: channeltype.Coze, model: "bot-fixture", config: model.ChannelConfig{UserID: "coze-user"}},
		"palm":      {channel: channeltype.PaLM, model: "chat-bison-001"},
		"aiproxy":   {channel: channeltype.AIProxyLibrary, model: "gpt-4o-mini", config: model.ChannelConfig{LibraryID: "library-fixture"}},
	}
}

// TestNativeProvidersWithoutToolsRefuse verifies that a provider API without function
// tools refuses them with HTTP 400 for every client format instead of dropping them.
func TestNativeProvidersWithoutToolsRefuse(t *testing.T) {
	for name, run := range nativeProvidersWithoutTools() {
		t.Run(name, func(t *testing.T) { requireToolsRefused(t, run) })
	}
}

// TestTextOnlyProvidersRefuseImages verifies that a text-only provider API refuses an
// image for every client format. Without it the model answers about an image that it
// never saw, and the caller pays for that answer.
func TestTextOnlyProvidersRefuseImages(t *testing.T) {
	const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	runs := nativeProvidersWithoutTools()
	runs["ali"] = toolLoopRun{channel: channeltype.Ali, model: "qwen-plus"}
	for name, run := range runs {
		for protocol, body := range map[string]string{
			"chat":      `{"model":"` + run.model + `","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"What is it?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + pixel + `"}}]}]}`,
			"messages":  `{"model":"` + run.model + `","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"What is it?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pixel + `"}}]}]}`,
			"responses": `{"model":"` + run.model + `","max_output_tokens":64,"input":[{"role":"user","content":[{"type":"input_text","text":"What is it?"},{"type":"input_image","image_url":"data:image/png;base64,` + pixel + `"}]}]}`,
		} {
			t.Run(name+"/"+protocol, func(t *testing.T) {
				run.protocol, run.body = protocol, body
				run.reply = func(*http.Request, map[string]any) legacyWireReply {
					return legacyWireReply{Status: http.StatusInternalServerError}
				}
				out := runToolLoop(t, run)
				require.NotNil(t, out.apiErr, "the image must not be dropped silently: %+v", out.requests)
				require.Equal(t, http.StatusBadRequest, out.apiErr.StatusCode, "%+v", out.apiErr)
				require.Contains(t, out.apiErr.Message, "image")
				require.Empty(t, out.requests, "the provider is not contacted")
				require.Zero(t, out.charge)
			})
		}
	}
}

// TestNativeProviderControls verifies that the controls which Chat and the provider
// share reach the provider in its own form.
func TestNativeProviderControls(t *testing.T) {
	const controls = `,"stop":["END"],"top_k":7,"seed":5,"response_format":{"type":"json_object"},"reasoning_effort":"none"`
	want := map[string]string{
		"ali":     `{"stop":["END"],"top_k":7,"seed":5,"response_format":{"type":"json_object"},"enable_thinking":false}`,
		"tencent": `{"Stop":["END"],"Seed":5,"EnableThinking":false}`,
		"ollama":  `{"format":"json","think":false}`,
	}
	for name, provider := range nativeToolProviders(false) {
		t.Run(name, func(t *testing.T) {
			run := provider.run
			run.protocol = "chat"
			if name == "ali" {
				run.model = "qwen4-max" // it reasons, so it takes the switch
			}
			run.body = `{"model":"` + run.model + `","max_tokens":64,"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":[{"type":"text","text":"Say "},{"type":"text","text":"ack"}]}]` + controls + `}`
			out := runToolLoop(t, run)
			require.Nil(t, out.apiErr, "%+v", out.apiErr)
			var expected map[string]any
			require.NoError(t, json.Unmarshal([]byte(want[name]), &expected))
			got, messages := out.wire, asList(out.wire["messages"])
			switch name {
			case "ali":
				got, messages = out.wire["parameters"].(map[string]any), asList(out.wire["input"].(map[string]any)["messages"])
			case "tencent":
				messages = asList(out.wire["Messages"])
			case "ollama":
				options := out.wire["options"].(map[string]any)
				require.Equal(t, []any{"END"}, options["stop"])
				require.EqualValues(t, 7, options["top_k"])
			}
			for field, value := range expected {
				require.Equal(t, value, got[field], field)
			}
			require.Len(t, messages, 2)
			last := messages[1].(map[string]any)
			text, _ := last["content"].(string)
			if name == "tencent" {
				text, _ = last["Content"].(string)
			}
			require.Equal(t, "Say ack", text, "every text part reaches the provider")
		})
	}
}

// TestNativeProviderImages verifies that an image reaches the providers whose native API
// takes one, in the provider's own form and next to its text.
func TestNativeProviderImages(t *testing.T) {
	const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	for _, name := range []string{"tencent", "ollama"} {
		t.Run(name, func(t *testing.T) {
			run := nativeToolProviders(false)[name].run
			run.protocol = "messages"
			run.body = `{"model":"` + run.model + `","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"What is it?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + pixel + `"}}]}]}`
			out := runToolLoop(t, run)
			require.Nil(t, out.apiErr, "%+v", out.apiErr)
			if name == "ollama" {
				require.Equal(t, map[string]any{"role": "user", "content": "What is it?", "images": []any{pixel}}, wireMessages(out.wire)[0])
				return
			}
			require.Equal(t, map[string]any{"Role": "user", "Contents": []any{
				map[string]any{"Type": "text", "Text": "What is it?"},
				map[string]any{"Type": "image_url", "ImageUrl": map[string]any{"Url": "data:image/png;base64," + pixel}},
			}}, asList(out.wire["Messages"])[0])
		})
	}
}

// TestNativeToolCallWithoutUsageIsCounted verifies that an answer that is only reasoning
// and a tool call is charged for both when the provider leaves out its token counts, and
// that the charge is labeled as an estimate.
func TestNativeToolCallWithoutUsageIsCounted(t *testing.T) {
	usage := regexp.MustCompile(`,"(usage|Usage)":\{[^}]*\}|,"prompt_eval_count":\d+,"eval_count":\d+`)
	city := strings.TrimSpace(longAnswer)
	arguments := `{"city":"` + city + `"}`
	for _, stream := range []bool{false, true} {
		for name, provider := range nativeToolProviders(stream) {
			t.Run(name+map[bool]string{false: "/json", true: "/stream"}[stream], func(t *testing.T) {
				run := provider.run
				run.protocol, run.stream = "chat", stream
				native := run.reply
				run.reply = func(r *http.Request, body map[string]any) legacyWireReply {
					reply := native(r, body)
					reply.Body = usage.ReplaceAllString(strings.ReplaceAll(reply.Body, "Paris", city), "")
					require.NotContains(t, strings.ToLower(reply.Body), `"usage"`)
					return reply
				}
				out := runToolLoop(t, run)
				require.Nil(t, out.apiErr, "%+v", out.apiErr)
				answer := parseToolLoopAnswer(t, "chat", stream, out.writer.Body.String())
				require.JSONEq(t, arguments, answer.calls["get_weather"])
				log := lastConsumeLog(t)
				require.GreaterOrEqual(t, log.CompletionTokens, openai.CountTokenText(arguments, run.model)+openai.CountTokenText(toolLoopThought, run.model)-2)
				require.GreaterOrEqual(t, out.charge, int64(6*log.CompletionTokens))
				requireEstimateLabels(t, log)
			})
		}
	}
}
