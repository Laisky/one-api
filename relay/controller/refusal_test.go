package controller

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/claudeconformance"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// chatRefusalUsage is the receipt of the Chat providers in this file; it costs
// hostedTokenCost.
const chatRefusalUsage = `"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`

// TestRefusalOfChatUpstream proves that a refusal of a Chat provider reaches Chat,
// Claude and Responses clients in their own form, streamed or not, and costs what
// the receipt says.
func TestRefusalOfChatUpstream(t *testing.T) {
	const refusal = "I cannot help with that."
	for name, tc := range map[string]struct {
		message string
		deltas  []string
		text    string
		calls   int
		finish  string
	}{
		"alone": {message: `{"role":"assistant","content":null,"refusal":"I cannot help with that."}`, finish: "stop",
			deltas: []string{`{"role":"assistant","content":null,"refusal":""}`, `{"refusal":"I cannot"}`, `{"refusal":" help with that."}`}},
		"after_text": {message: `{"role":"assistant","content":"Well, no.","refusal":"I cannot help with that."}`, finish: "stop", text: "Well, no.",
			deltas: []string{`{"role":"assistant","content":"Well,"}`, `{"content":" no.","refusal":null}`, `{"refusal":"I cannot help with that."}`}},
		"with_a_call": {finish: "tool_calls", calls: 1,
			message: `{"role":"assistant","content":null,"refusal":"I cannot help with that.","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`,
			deltas: []string{`{"role":"assistant","refusal":"I cannot help with that."}`,
				`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`}},
		"filtered": {message: `{"role":"assistant","content":"Well,"}`, finish: "content_filter", text: "Well,",
			deltas: []string{`{"role":"assistant","content":"Well,"}`}},
		"null_refusal": {message: `{"role":"assistant","content":"Fine.","refusal":null}`, finish: "stop", text: "Fine.",
			deltas: []string{`{"role":"assistant","content":"","refusal":null}`, `{"content":"Fine."}`}},
	} {
		want := refusal
		if name == "null_refusal" || name == "filtered" {
			want = ""
		}
		response := fmt.Sprintf(`{"id":"chat_1","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"finish_reason":%q,"message":%s}],%s}`, tc.finish, tc.message, chatRefusalUsage)
		var events []string
		for _, delta := range tc.deltas {
			events = append(events, `{"id":"chat_1","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":`+delta+`}]}`)
		}
		events = append(events,
			fmt.Sprintf(`{"id":"chat_1","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{},"finish_reason":%q}]}`, tc.finish),
			`{"id":"chat_1","object":"chat.completion.chunk","created":1,"model":"gpt-4o-mini","choices":[],`+chatRefusalUsage+`}`)
		tools := map[string]string{
			"/v1/chat/completions": `[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{}}}}]`,
			"/v1/responses":        `[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{}}}]`,
			"/v1/messages":         `[{"name":"get_weather","input_schema":{"type":"object","properties":{}}}]`,
		}
		for _, stream := range []bool{false, true} {
			for path := range tools {
				for _, unmapped := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s%s/stream=%t/unmapped=%t", name, path, stream, unmapped), func(t *testing.T) {
						options := hostedHTTPOptions{Path: path, Channel: channeltype.OpenAICompatible, Body: hostedHTTPBody(path, tools[path], stream),
							Unmapped: unmapped, Stream: stream, Response: response, Events: append(events, "[DONE]")}
						if unmapped {
							options.Body = strings.Replace(options.Body, `"alias"`, `"gpt-4o-mini"`, 1)
						}
						run := runHostedHTTP(t, options)
						require.Nil(t, run.Err, fmt.Sprint(run.Err))
						require.True(t, strings.HasSuffix(run.Path, "/chat/completions"), run.Path)
						require.Equal(t, hostedTokenCost, run.Charge)
						switch path {
						case "/v1/chat/completions":
							requireChatRefusal(t, run.Reply, stream, tc.text, want, tc.finish, tc.calls)
						case "/v1/messages":
							requireClaudeRefusal(t, run.Reply, stream, tc.text, want, tc.calls, tc.finish)
						default:
							requireResponsesRefusal(t, run.Reply, stream, tc.text, want, tc.calls, tc.finish)
						}
					})
				}
			}
		}
	}
}

// requireChatRefusal checks a Chat answer. Parameters: t fails on a difference,
// reply is the body, stream its form, and text, refusal, finish and calls what the
// answer must hold. Returns: nothing.
func requireChatRefusal(t *testing.T, reply string, stream bool, text, refusal, finish string, calls int) {
	t.Helper()
	var answer assembledAnswer
	if stream {
		answer = assembleSDKStream(t, reply)
	} else {
		answer = readBufferedAnswer(t, reply)
	}
	for field, want := range map[string]string{"content": text, "refusal": refusal} {
		got, _ := answer.Message[field].(string)
		require.Equal(t, want, got, "%s: %s", field, reply)
	}
	require.Equal(t, finish, answer.Finish, reply)
	list, _ := answer.Message["tool_calls"].([]any)
	require.Len(t, list, calls, reply)
}

// requireClaudeRefusal checks a Claude answer. Parameters: t fails on a difference,
// reply is the body, stream its form, and text, refusal and calls what the answer
// must hold, and finish the reason of the provider. Returns: nothing.
func requireClaudeRefusal(t *testing.T, reply string, stream bool, text, refusal string, calls int, finish string) {
	t.Helper()
	validate := claudeconformance.ValidateMessage
	if stream {
		validate = claudeconformance.ValidateStream
	}
	report := validate([]byte(reply))
	require.Empty(t, report.Violations, reply)
	require.Equal(t, text+refusal, report.Message.Text(), reply)
	require.Len(t, report.Message.ToolUses(), calls, reply)
	stop := "end_turn"
	switch {
	case calls > 0:
		stop = "tool_use"
	case refusal != "", finish == "content_filter":
		stop = "refusal"
	}
	require.Equal(t, stop, report.Message.StopReason, reply)
}

// requireResponsesRefusal checks a Responses answer, and in a stream also that the
// events describe the same message. Parameters: t fails on a difference, reply is
// the body, stream its form, text, refusal and calls what the answer must hold, and
// finish the reason of the provider. Returns: nothing.
func requireResponsesRefusal(t *testing.T, reply string, stream bool, text, refusal string, calls int, finish string) {
	t.Helper()
	type part struct {
		Type    string  `json:"type"`
		Text    *string `json:"text"`
		Refusal *string `json:"refusal"`
	}
	type output struct {
		Type    string `json:"type"`
		Content []part `json:"content"`
	}
	var response struct {
		Status     string   `json:"status"`
		Output     []output `json:"output"`
		Incomplete struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	}
	var want []string
	if text != "" {
		want = append(want, "output_text:"+text)
	}
	if refusal != "" {
		want = append(want, "refusal:"+refusal)
	}
	describe := func(p part) string {
		if p.Type == "refusal" {
			require.NotNil(t, p.Refusal, reply)
			require.Nil(t, p.Text, "a refusal has no text")
			return "refusal:" + *p.Refusal
		}
		require.NotNil(t, p.Text, reply)
		return p.Type + ":" + *p.Text
	}
	if !stream {
		require.NoError(t, json.Unmarshal([]byte(reply), &response), reply)
	} else {
		open := map[[2]int]*part{}
		var closed []string
		for line := range strings.SplitSeq(reply, "\n") {
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok || data == "[DONE]" {
				continue
			}
			var event struct {
				Type     string          `json:"type"`
				Output   int             `json:"output_index"`
				Content  int             `json:"content_index"`
				Part     *part           `json:"part"`
				Delta    json.RawMessage `json:"delta"`
				Text     *string         `json:"text"`
				Refusal  *string         `json:"refusal"`
				Response json.RawMessage `json:"response"`
			}
			require.NoError(t, json.Unmarshal([]byte(data), &event), data)
			at := [2]int{event.Output, event.Content}
			var delta string
			switch event.Type {
			case "response.content_part.added":
				require.Nil(t, open[at], "a part opens once: %s", reply)
				require.Contains(t, []string{"output_text:", "refusal:"}, describe(*event.Part))
				open[at] = event.Part
			case "response.output_text.delta":
				require.NoError(t, json.Unmarshal(event.Delta, &delta))
				require.Equal(t, "output_text", open[at].Type, reply)
				*open[at].Text += delta
			case "response.refusal.delta":
				require.NoError(t, json.Unmarshal(event.Delta, &delta))
				require.NotNil(t, open[at], reply)
				require.Equal(t, "refusal", open[at].Type, reply)
				*open[at].Refusal += delta
			case "response.output_text.done":
				require.Equal(t, *open[at].Text, *event.Text, reply)
			case "response.refusal.done":
				require.Equal(t, *open[at].Refusal, *event.Refusal, reply)
			case "response.content_part.done":
				require.Equal(t, describe(*open[at]), describe(*event.Part), reply)
				closed = append(closed, describe(*event.Part))
			case "response.completed", "response.incomplete":
				require.NoError(t, json.Unmarshal(event.Response, &response), data)
			}
		}
		require.Equal(t, want, closed, reply)
	}
	status, reason := "completed", ""
	if finish == "content_filter" {
		status, reason = "incomplete", finish
	}
	require.Equal(t, status, response.Status, reply)
	require.Equal(t, reason, response.Incomplete.Reason, reply)
	var got []string
	functions := 0
	for _, item := range response.Output {
		if item.Type == "function_call" {
			functions++
			continue
		}
		require.Equal(t, "message", item.Type, reply)
		for _, content := range item.Content {
			got = append(got, describe(content))
		}
	}
	require.Equal(t, want, got, reply)
	require.Equal(t, calls, functions, reply)
}

// TestRefusalInHistory proves that a refusal the client sends back stays part of the
// conversation for each kind of provider.
func TestRefusalInHistory(t *testing.T) {
	const refusal = "I cannot help with that."
	histories := map[string]string{
		"string": `{"role":"assistant","content":null,"refusal":"I cannot help with that."}`,
		"part":   `{"role":"assistant","content":[{"type":"refusal","refusal":"I cannot help with that."}]}`,
	}
	chat := `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],` + chatRefusalUsage + `}`
	for name, tc := range map[string]struct {
		options hostedHTTPOptions
		model   string
	}{
		"chat_mapped":   {model: "alias", options: hostedHTTPOptions{Channel: channeltype.OpenAICompatible, Response: chat}},
		"chat_unmapped": {model: "gpt-4o-mini", options: hostedHTTPOptions{Channel: channeltype.OpenAICompatible, Response: chat, Unmapped: true}},
		"responses":     {model: "alias", options: hostedHTTPOptions{Response: hostedCompleted("resp_1", streamedMessage, "")}},
		"claude": {model: "alias", options: hostedHTTPOptions{Channel: channeltype.Anthropic, Model: "claude-sonnet-4-5",
			Response: `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":2}}`}},
	} {
		for form, history := range histories {
			t.Run(name+"/"+form, func(t *testing.T) {
				tc.options.Path = "/v1/chat/completions"
				tc.options.Body = fmt.Sprintf(`{"model":%q,"max_tokens":64,"messages":[{"role":"user","content":"hello"},%s,{"role":"user","content":"why?"}]}`, tc.model, history)
				run := runHostedHTTP(t, tc.options)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				var wire struct {
					Messages []map[string]any `json:"messages"`
					Input    []map[string]any `json:"input"`
				}
				require.NoError(t, json.Unmarshal([]byte(run.Sent), &wire), run.Sent)
				turns := append(wire.Messages, wire.Input...)
				require.Len(t, turns, 3, run.Sent)
				require.Equal(t, "assistant", turns[1]["role"], run.Sent)
				part := map[string]any{"type": "refusal", "refusal": refusal}
				switch {
				case name == "claude":
					require.Contains(t, fmt.Sprint(turns[1]["content"]), refusal, run.Sent)
				case name == "chat_mapped" && form == "string", name == "chat_unmapped" && form == "string":
					require.Equal(t, refusal, turns[1]["refusal"], run.Sent)
				default:
					require.Equal(t, []any{part}, turns[1]["content"], run.Sent)
				}
			})
		}
	}
}

// TestGeneratedTextWithoutReceiptIsCharged proves that a refusal, the reasoning text
// and the text of MCP items are part of the estimate when the provider reports no
// usage, whichever API the caller and the provider speak. The text is far larger than
// the reservation, so text that is not counted shows in the balance.
func TestGeneratedTextWithoutReceiptIsCharged(t *testing.T) {
	const (
		promptPrice     = 0.075 // quota per token of gpt-4o-mini
		completionPrice = 0.3
		words           = 4000
	)
	text := strings.TrimSpace(strings.Repeat("alpha beta gamma delta ", words/4))
	tokens := openai.CountTokenText(text, "gpt-4o-mini")
	require.GreaterOrEqual(t, tokens, words)
	for kind, tc := range map[string]struct {
		item, message, delta string
	}{
		"refusal": {item: `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":%q}]}`,
			message: `{"role":"assistant","content":null,"refusal":%q}`, delta: `{"role":"assistant","refusal":%q}`},
		"reasoning": {item: `{"id":"rs_1","type":"reasoning","status":"completed","summary":[],"content":[{"type":"reasoning_text","text":%q}]}`,
			message: `{"role":"assistant","content":"","reasoning_content":%q}`, delta: `{"role":"assistant","reasoning_content":%q}`},
		"mcp":       {item: `{"id":"mcp_1","type":"mcp_call","status":"completed","server_label":"docs","name":"search","arguments":"{}","output":%q}`},
		"mcp_error": {item: `{"id":"mcp_1","type":"mcp_call","status":"failed","server_label":"docs","name":"search","arguments":"{}","error":%q}`},
	} {
		type upstream struct {
			channel  int
			response string
			events   map[string][]string
		}
		item := newStreamedItem(t, 0, fmt.Sprintf(tc.item, text))
		response := `{"id":"resp_1","object":"response","status":"completed","output":[` + fmt.Sprintf(tc.item, text) + `]}`
		upstreams := map[string]upstream{"responses": {channel: channeltype.OpenAI, response: response, events: map[string][]string{
			"documented": append(streamedStyles["as_documented"](t, []streamedItem{item}), `{"type":"response.completed","response":`+response+`}`),
			"completed":  {`{"type":"response.completed","response":` + response + `}`},
			"no_end":     streamedStyles["as_documented"](t, []streamedItem{item}),
		}}}
		for name, channel := range map[string]int{"chat": channeltype.OpenAICompatible, "groq": channeltype.Groq} {
			if tc.message == "" {
				continue
			}
			upstreams[name] = upstream{channel: channel,
				response: `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":` + fmt.Sprintf(tc.message, text) + `}]}`,
				events: map[string][]string{"deltas": {
					`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":` + fmt.Sprintf(tc.delta, text) + `}]}`,
					`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				}}}
		}
		for provider, upstream := range upstreams {
			for path, tools := range map[string]string{
				"/v1/chat/completions": `[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}]`,
				"/v1/responses":        `[{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}]`,
				"/v1/messages":         `[{"name":"f","input_schema":{"type":"object","properties":{}}}]`,
			} {
				styles := map[string][]string{"buffered": nil}
				for style, events := range upstream.events {
					styles[style] = events
				}
				for style, events := range styles {
					t.Run(fmt.Sprintf("%s/%s_upstream%s/%s", kind, provider, path, style), func(t *testing.T) {
						options := hostedHTTPOptions{Path: path, Channel: upstream.channel, Body: hostedHTTPBody(path, tools, events != nil),
							Stream: events != nil, Response: upstream.response, Events: events}
						if provider == "groq" {
							options.Price = &model.ModelConfigLocal{Ratio: promptPrice, CompletionRatio: completionPrice / promptPrice}
						}
						run := runHostedHTTP(t, options)
						require.NotNil(t, run.Log, fmt.Sprint(run.Err))
						require.GreaterOrEqual(t, run.Log.CompletionTokens, words, "the text was generated")
						require.LessOrEqual(t, run.Log.CompletionTokens, tokens+25, "the text was generated once")
						want := math.Ceil(float64(run.Log.PromptTokens)*promptPrice + float64(run.Log.CompletionTokens)*completionPrice)
						require.InDelta(t, want, run.Charge, 1)
					})
				}
			}
		}
	}
}
