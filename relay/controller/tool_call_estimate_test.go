package controller

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestToolCallWithoutReceiptIsCharged proves that the text of a function or custom
// tool call is part of the estimate when the provider reports no usage, once and in
// full, whichever API the caller and the provider speak. The call is far larger
// than the reservation, so a call that is not counted shows in the balance.
func TestToolCallWithoutReceiptIsCharged(t *testing.T) {
	const (
		promptPrice     = 0.075 // quota per token of gpt-4o-mini
		completionPrice = 0.3
	)
	text := strings.Repeat("alpha beta gamma delta ", 1000)
	arguments, err := json.Marshal(map[string]string{"text": text})
	require.NoError(t, err)
	quote := func(value string) string {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		return string(encoded)
	}
	for kind, call := range map[string]struct {
		text                       string
		item, chatCall, chatDeltas string
	}{
		"function": {text: string(arguments),
			item:     `{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"apply_patch","arguments":%s}`,
			chatCall: `{"index":0,"id":"call_1","type":"function","function":{"name":"apply_patch","arguments":%s}}`},
		"custom": {text: text,
			item:     `{"id":"ctc_1","type":"custom_tool_call","status":"completed","call_id":"call_1","name":"apply_patch","input":%s}`,
			chatCall: `{"index":0,"id":"call_1","type":"custom","custom":{"name":"apply_patch","input":%s}}`},
	} {
		// The estimators differ, but none may count less than one token per word.
		const words = 4000
		tokens := openai.CountTokenText(call.text, "gpt-4o-mini")
		require.Greater(t, tokens, words)
		item := newStreamedItem(t, 0, fmt.Sprintf(call.item, quote(call.text)))
		itemJSON, err := json.Marshal(item.raw)
		require.NoError(t, err)
		responses := `{"id":"resp_1","object":"response","status":"completed","output":[` + string(itemJSON) + `]}`
		chatCall := fmt.Sprintf(call.chatCall, quote(call.text))
		upstreams := map[string]struct {
			channel  int
			response string
			events   map[string][]string
		}{
			"responses": {channel: channeltype.OpenAI, response: responses, events: map[string][]string{
				"deltas":    append(streamedStyles["as_documented"](t, []streamedItem{item}), `{"type":"response.completed","response":`+responses+`}`),
				"completed": {`{"type":"response.completed","response":` + responses + `}`},
				"no_end":    streamedStyles["as_documented"](t, []streamedItem{item}),
			}},
			"chat": {channel: channeltype.OpenAICompatible,
				response: `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[` + chatCall + `]}}]}`,
				events: map[string][]string{"deltas": {
					`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[` + chatCall + `]}}]}`,
					`{"id":"chat_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
				}}},
		}
		for provider, upstream := range upstreams {
			for path, tools := range map[string]string{
				"/v1/chat/completions": `[{"type":"function","function":{"name":"apply_patch","parameters":{"type":"object","properties":{}}}}]`,
				"/v1/responses":        `[{"type":"function","name":"apply_patch","parameters":{"type":"object","properties":{}}}]`,
				"/v1/messages":         `[{"name":"apply_patch","input_schema":{"type":"object","properties":{}}}]`,
			} {
				if kind == "custom" {
					if path == "/v1/messages" || (path == "/v1/responses" && provider == "chat") {
						continue // these conversions have no custom calls
					}
				}
				styles := map[string][]string{"buffered": nil}
				for style, events := range upstream.events {
					styles[style] = events
				}
				for style, events := range styles {
					t.Run(fmt.Sprintf("%s/%s_upstream%s/%s", kind, provider, path, style), func(t *testing.T) {
						run := runHostedHTTP(t, hostedHTTPOptions{Path: path, Channel: upstream.channel, Body: hostedHTTPBody(path, tools, events != nil),
							Stream: events != nil, Response: upstream.response, Events: events})
						require.NotNil(t, run.Log, fmt.Sprint(run.Err))
						require.Greater(t, run.Log.CompletionTokens, words, "the call was generated")
						require.LessOrEqual(t, run.Log.CompletionTokens, tokens+10, "the call was generated once")
						want := math.Ceil(float64(run.Log.PromptTokens)*promptPrice + float64(run.Log.CompletionTokens)*completionPrice)
						require.InDelta(t, want, run.Charge, 1)
					})
				}
			}
		}
	}
}
