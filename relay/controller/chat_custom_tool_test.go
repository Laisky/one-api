package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// chatCustomBody renders a Chat request. Parameters: tools is the raw tools array,
// history the messages after the first one, extra further fields, and stream asks
// for a stream. Returns: the body.
func chatCustomBody(tools, history, extra string, stream bool) string {
	return fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":"hello"}%s],"max_tokens":64,"stream":%t,"tools":%s%s}`, history, stream, tools, extra)
}

// TestChatCustomToolRequestOnResponses proves that Chat custom tools reach a
// Responses upstream in its own form: definitions with their input format, a choice
// that forces or allows them, earlier calls, and the results of those calls.
func TestChatCustomToolRequestOnResponses(t *testing.T) {
	const (
		function     = `{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{}}}}`
		custom       = `{"type":"custom","custom":{"name":"apply_patch"}}`
		flatCustom   = `{"type":"custom","name":"apply_patch"}`
		user         = `{"role":"user","content":[{"type":"input_text","text":"hello"}]}`
		functionCall = `{"id":"call_w","type":"function","function":{"name":"get_weather","arguments":"{}"}}`
	)
	response := hostedCompleted("resp_request", streamedMessage, "")
	for name, tc := range map[string]struct {
		tools, history, extra string
		// wantCustom is the custom definition the provider receives.
		wantCustom, wantChoice, wantInput string
	}{
		"without_format": {tools: `[{"type":"custom","custom":{"name":"apply_patch","description":"Edit files."}}]`,
			wantCustom: `{"type":"custom","name":"apply_patch","description":"Edit files."}`},
		"text_format": {tools: `[{"type":"custom","custom":{"name":"apply_patch","format":{"type":"text"}}}]`,
			wantCustom: `{"type":"custom","name":"apply_patch","format":{"type":"text"}}`},
		"grammar": {tools: `[` + function + `,{"type":"custom","custom":{"name":"apply_patch","format":{"type":"grammar","grammar":{"definition":"start: \"a\"","syntax":"lark"}}}}]`,
			wantCustom: `{"type":"custom","name":"apply_patch","format":{"type":"grammar","definition":"start: \"a\"","syntax":"lark"}}`},
		"responses_form": {tools: `[{"type":"custom","name":"apply_patch","description":"Edit files.","format":{"type":"grammar","definition":"[a-z]+","syntax":"regex"}}]`,
			wantCustom: `{"type":"custom","name":"apply_patch","description":"Edit files.","format":{"type":"grammar","definition":"[a-z]+","syntax":"regex"}}`},
		"forced": {tools: `[` + function + `,` + custom + `]`, extra: `,"tool_choice":{"type":"custom","custom":{"name":"apply_patch"}}`,
			wantCustom: flatCustom, wantChoice: flatCustom},
		"forced_responses_form": {tools: `[` + custom + `]`, extra: `,"tool_choice":{"type":"custom","name":"apply_patch"}`, wantCustom: flatCustom, wantChoice: flatCustom},
		"forced_function": {tools: `[` + function + `,` + custom + `]`, extra: `,"tool_choice":{"type":"function","function":{"name":"get_weather"}}`,
			wantCustom: flatCustom, wantChoice: `{"type":"function","name":"get_weather"}`},
		"required": {tools: `[` + custom + `]`, extra: `,"tool_choice":"required"`, wantCustom: flatCustom, wantChoice: `"required"`},
		"allowed": {tools: `[` + function + `,` + custom + `]`,
			extra:      `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"get_weather"}},{"type":"custom","custom":{"name":"apply_patch"}}]}}`,
			wantCustom: flatCustom, wantChoice: `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"get_weather"},{"type":"custom","name":"apply_patch"}]}`},
		"history": {tools: `[` + function + `,` + custom + `]`,
			history: `,{"role":"assistant","content":null,"tool_calls":[` + functionCall + `,{"id":"call_p","type":"custom","custom":{"name":"apply_patch","input":"*** \"Begin\"\n"}},{"id":"other","type":"custom","custom":{"name":"apply_patch","input":""}}]},` +
				`{"role":"tool","tool_call_id":"call_p","content":"patched"},{"role":"tool","tool_call_id":"call_w","content":"sunny"},{"role":"tool","tool_call_id":"other","content":[{"type":"text","text":"no"},{"type":"text","text":" change"}]}`,
			wantCustom: flatCustom,
			wantInput: `[` + user + `,{"type":"function_call","id":"fc_w","call_id":"call_w","name":"get_weather","arguments":"{}"},` +
				`{"type":"custom_tool_call","call_id":"call_p","name":"apply_patch","input":"*** \"Begin\"\n"},{"type":"custom_tool_call","call_id":"call_other","name":"apply_patch","input":""},` +
				`{"type":"custom_tool_call_output","call_id":"call_p","output":"patched"},{"type":"function_call_output","id":"fc_w","call_id":"call_w","output":"sunny"},{"type":"custom_tool_call_output","call_id":"call_other","output":"no change"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Body: chatCustomBody(tc.tools, tc.history, tc.extra, false), Response: response})
			require.Nil(t, run.Err)
			require.True(t, strings.HasSuffix(run.Path, "/v1/responses"), run.Path)
			require.Equal(t, hostedTokenCost, run.Charge)
			var wire struct {
				Tools      []json.RawMessage `json:"tools"`
				ToolChoice json.RawMessage   `json:"tool_choice"`
				Input      json.RawMessage   `json:"input"`
			}
			require.NoError(t, json.Unmarshal([]byte(run.Sent), &wire))
			require.JSONEq(t, tc.wantCustom, string(wire.Tools[len(wire.Tools)-1]))
			if tc.wantChoice == "" {
				require.Empty(t, wire.ToolChoice)
			} else {
				require.JSONEq(t, tc.wantChoice, string(wire.ToolChoice))
			}
			if tc.wantInput == "" {
				tc.wantInput = `[` + user + `]`
			}
			require.JSONEq(t, tc.wantInput, string(wire.Input))
		})
	}
}

// TestNativeResponsesToolChoiceKeepsItsType proves that a Responses caller can
// force or allow tools that are not functions.
func TestNativeResponsesToolChoiceKeepsItsType(t *testing.T) {
	const tools = `[{"type":"custom","name":"apply_patch"},{"type":"file_search","vector_store_ids":["vs_1"]},{"type":"image_generation"},{"type":"web_search_preview"},{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}]`
	response := hostedCompleted("resp_choice", streamedMessage, "")
	for name, choice := range map[string]string{
		"custom":           `{"type":"custom","name":"apply_patch"}`,
		"allowed_tools":    `{"type":"allowed_tools","mode":"auto","tools":[{"type":"custom","name":"apply_patch"},{"type":"file_search"}]}`,
		"file_search":      `{"type":"file_search"}`,
		"image_generation": `{"type":"image_generation"}`,
		"search_preview":   `{"type":"web_search_preview"}`,
		"function":         `{"type":"function","name":"f"}`,
		"mode":             `"required"`,
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.TrimSuffix(hostedHTTPBody("/v1/responses", tools, false), "}") + `,"tool_choice":` + choice + `}`
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Body: body, Response: response, Balance: 50_000_000})
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.JSONEq(t, choice, string(readConvertedWire(t, run.Sent).ToolChoice))
		})
	}
}

// TestChatCustomToolElsewhere proves that an upstream with the Chat format gets the
// official custom tool unchanged and its calls reach the client, and that a
// provider API without free-form tools is refused by name instead of losing them.
func TestChatCustomToolElsewhere(t *testing.T) {
	const (
		tools   = `[{"type":"custom","custom":{"name":"apply_patch","format":{"type":"grammar","grammar":{"definition":"start: \"a\"","syntax":"lark"}}}}]`
		call    = `{"id":"call_p","type":"custom","custom":{"name":"apply_patch","input":"a"}}`
		history = `,{"role":"assistant","content":"ok","tool_calls":[` + call + `]},{"role":"tool","tool_call_id":"call_p","content":"done"}`
		usage   = `"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`
	)
	for name, tc := range map[string]struct {
		channel int
		model   string
	}{
		"typed_request": {channel: channeltype.Groq, model: "openai/gpt-oss-120b"},
		"passthrough":   {channel: channeltype.OpenAICompatible, model: "alias"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Channel: tc.channel, Model: tc.model, Stream: stream,
					Body:     chatCustomBody(tools, history, "", stream),
					Response: `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[` + call + `]}}],` + usage + `}`,
					Events: []string{
						`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_p","type":"custom","custom":{"name":"apply_patch","input":""}}]}}]}`,
						`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"custom":{"input":"a"}}]}}]}`,
						`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],` + usage + `}`,
					}})
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.True(t, strings.HasSuffix(run.Path, "/chat/completions"), run.Path)
				var wire struct {
					Tools    json.RawMessage   `json:"tools"`
					Messages []json.RawMessage `json:"messages"`
				}
				require.NoError(t, json.Unmarshal([]byte(run.Sent), &wire))
				require.JSONEq(t, tools, string(wire.Tools))
				require.Contains(t, string(wire.Messages[1]), `"custom":{"name":"apply_patch","input":"a"}`)
				require.Contains(t, run.Reply, `"custom":{"name":"apply_patch","input":"`)
				require.Positive(t, run.Charge)
			})
		}
	}
	for name, channel := range map[string]struct {
		id    int
		model string
	}{
		"claude": {channeltype.Anthropic, "claude-sonnet-4-5"},
		"gemini": {channeltype.Gemini, "gemini-2.5-flash"},
	} {
		for kind, body := range map[string]string{
			"definition": chatCustomBody(tools, "", "", false),
			"history":    chatCustomBody(`[]`, history, "", false),
		} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Channel: channel.id, Model: channel.model, Body: body, Response: `{}`})
				require.Zero(t, run.Calls)
				require.NotNil(t, run.Err)
				require.Equal(t, http.StatusBadRequest, run.Err.StatusCode, run.Err.Message)
				if kind == "definition" || name == "claude" { // Gemini names its own rule for calls
					require.Contains(t, run.Err.Message, `"custom"`)
				}
				require.Zero(t, run.Charge)
			})
		}
	}
}

// TestChatCustomToolNameRoundTrip proves that a custom tool name the provider would
// reject is rewritten everywhere in the request, as function names are, and that the
// client gets its own name back, buffered and streamed.
func TestChatCustomToolNameRoundTrip(t *testing.T) {
	const (
		own     = "files.apply/patch"
		sent    = "files_apply_patch"
		history = `,{"role":"assistant","content":"ok","tool_calls":[{"id":"call_p","type":"custom","custom":{"name":"` + own + `","input":"a"}}]},{"role":"tool","tool_call_id":"call_p","content":"done"}`
		usage   = `"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`
		call    = `{"index":0,"id":"call_q","type":"custom","custom":{"name":"` + sent + `","input":"b"}}`
	)
	item := newStreamedItem(t, 0, `{"id":"ctc_1","type":"custom_tool_call","status":"completed","call_id":"call_q","name":"`+sent+`","input":"b"}`)
	raw, err := json.Marshal(item.raw)
	require.NoError(t, err)
	completed := hostedCompleted("resp_name", string(raw), "")
	for form, request := range map[string]struct{ definition, choice string }{
		"chat":              {`{"type":"custom","custom":{"name":"` + own + `"}}`, `{"type":"custom","custom":{"name":"` + own + `"}}`},
		"responses":         {`{"type":"custom","name":"` + own + `"}`, `{"type":"custom","name":"` + own + `"}`},
		"responses_allowed": {`{"type":"custom","name":"` + own + `"}`, `{"type":"allowed_tools","mode":"required","tools":[{"type":"custom","name":"` + own + `"}]}`},
		"allowed": {`{"type":"custom","custom":{"name":"` + own + `"}}`,
			`{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"custom","custom":{"name":"` + own + `"}}]}}`},
	} {
		for provider, upstream := range map[string]struct {
			channel  int
			model    string
			response string
			events   []string
		}{
			"responses": {channel: channeltype.OpenAI, response: completed,
				events: append(streamedStyles["as_documented"](t, []streamedItem{item}), `{"type":"response.completed","response":`+completed+`}`)},
			"chat": {channel: channeltype.OpenAI, model: "gpt-4o-mini-search-preview",
				response: `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[` + call + `]}}],` + usage + `}`,
				events: []string{
					`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[` + call + `]}}]}`,
					`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],` + usage + `}`,
				}},
		} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s_upstream/stream=%t", form, provider, stream), func(t *testing.T) {
					run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Channel: upstream.channel, Model: upstream.model, Stream: stream,
						Body:     chatCustomBody("["+request.definition+"]", history, `,"tool_choice":`+request.choice, stream),
						Response: upstream.response, Events: upstream.events})
					require.Nil(t, run.Err, fmt.Sprint(run.Err))
					require.Equal(t, provider == "chat", strings.HasSuffix(run.Path, "/chat/completions"), run.Path)
					require.NotContains(t, run.Sent, own)
					require.Equal(t, 3, strings.Count(run.Sent, `"`+sent+`"`), "definition, choice and history: %s", run.Sent)
					if provider == "chat" {
						require.Equal(t, 3, strings.Count(run.Sent, `"custom":{"name":"`+sent+`"`), "Chat nests all of them: %s", run.Sent)
					}
					require.Contains(t, run.Reply, own)
					require.NotContains(t, run.Reply, sent)
				})
			}
		}
	}
}

// TestChatToolChoiceOnChatUpstream proves that a forced tool reaches an upstream
// with the Chat format in Chat's nested form, also on channel types whose other
// models use the Responses API, whichever form the caller used.
func TestChatToolChoiceOnChatUpstream(t *testing.T) {
	const (
		tools    = `[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]`
		nested   = `{"type":"function","function":{"name":"lookup"}}`
		response = `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`
	)
	for provider, upstream := range map[string]struct {
		channel int
		model   string
	}{
		"openai": {channeltype.OpenAI, "gpt-4o-mini-search-preview"},
		"azure":  {channeltype.Azure, "gpt-4o-mini"},
	} {
		for name, tc := range map[string]struct{ choice, want string }{
			"nested":    {choice: nested, want: nested},
			"flat":      {choice: `{"type":"function","name":"lookup"}`, want: nested},
			"claude":    {choice: `{"type":"tool","name":"lookup"}`, want: nested},
			"mode":      {choice: `"required"`, want: `"required"`},
			"allowed":   {choice: `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`, want: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[` + nested + `]}}`},
			"allowed_2": {choice: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[` + nested + `]}}`, want: `{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[` + nested + `]}}`},
		} {
			t.Run(provider+"/"+name, func(t *testing.T) {
				run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Channel: upstream.channel, Model: upstream.model,
					Body: chatCustomBody(tools, "", `,"tool_choice":`+tc.choice, false), Response: response})
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.True(t, strings.HasSuffix(run.Path, "/chat/completions"), run.Path)
				require.JSONEq(t, tc.want, string(readConvertedWire(t, run.Sent).ToolChoice))
			})
		}
	}
}

// TestAllowedToolsOnResponsesFallback proves that a Responses caller's restriction to
// some of its tools holds on an upstream with the Chat format, where the other tools
// are not offered to the model. Before, it became a function choice without a name.
func TestAllowedToolsOnResponsesFallback(t *testing.T) {
	const (
		tools    = `[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}},{"type":"function","name":"delete","parameters":{"type":"object","properties":{}}},{"type":"custom","name":"apply_patch"}]`
		response = `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`
	)
	for name, tc := range map[string]struct {
		allowed string
		names   []string
		choice  string
	}{
		"function": {allowed: `[{"type":"function","name":"lookup"}]`, names: []string{"lookup"}, choice: `"required"`},
		"custom":   {allowed: `[{"type":"custom","name":"apply_patch"},{"type":"function","name":"lookup"}]`, names: []string{"lookup", "apply_patch"}, choice: `"required"`},
		"none":     {allowed: `[{"type":"file_search"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.TrimSuffix(hostedHTTPBody("/v1/responses", tools, false), "}") + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":` + tc.allowed + `}}`
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Channel: channeltype.Groq, Model: "openai/gpt-oss-120b", Body: body, Response: response})
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			var wire struct {
				Tools []struct {
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tools"`
				ToolChoice json.RawMessage `json:"tool_choice"`
			}
			require.NoError(t, json.Unmarshal([]byte(run.Sent), &wire))
			var names []string
			for _, tool := range wire.Tools {
				names = append(names, tool.Function.Name)
			}
			require.Equal(t, tc.names, names)
			require.Equal(t, tc.choice, string(wire.ToolChoice))
		})
	}
}
