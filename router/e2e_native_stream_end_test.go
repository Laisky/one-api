package router

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// e2eNativeStream is a provider with its own stream format: the event with the text of the
// answer and the events that end it.
type e2eNativeStream struct {
	name, contentType, text, end string
	channel                      e2eChannel
}

// e2eNativeStreams returns one provider for each kind of stream end that an adaptor reads
// itself. It takes no parameters.
func e2eNativeStreams() []e2eNativeStream {
	channel := func(id, kind int, base, modelName string) e2eChannel {
		return e2eChannel{ID: id, Type: kind, Key: e2eNativeKey, Priority: 10, BaseURL: base, Models: modelName,
			ModelConfigs: `{"` + modelName + `":{"ratio":1,"completion_ratio":2}}`}
	}
	return []e2eNativeStream{
		{name: "ollama", contentType: "application/x-ndjson", channel: channel(939811, channeltype.Ollama, "https://ollama.fixture.invalid", "llama3"),
			text: `{"model":"llama3","message":{"role":"assistant","content":"ack"},"done":false}` + "\n",
			end:  `{"model":"llama3","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":10,"eval_count":3}` + "\n"},
		{name: "ali", contentType: "text/event-stream", channel: channel(939812, channeltype.Ali, "https://dashscope.aliyuncs.com", "qwen-turbo"),
			text: `data:{"request_id":"r","output":{"choices":[{"message":{"role":"assistant","content":"ack"},"finish_reason":"null"}]},"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}` + "\n\n",
			end:  `data:{"request_id":"r","output":{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]},"usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13}}` + "\n\n"},
		{name: "gemini", contentType: "text/event-stream", channel: channel(939813, channeltype.Gemini, "https://generativelanguage.googleapis.com", "gemini-2.5-flash"),
			text: `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ack"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"totalTokenCount":11}}` + "\n\n",
			end:  `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}` + "\n\n"},
		{name: "gemini_without_usage", contentType: "text/event-stream", channel: channel(939815, channeltype.Gemini, "https://generativelanguage.googleapis.com", "gemini-2.5-flash"),
			text: `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"ack"}]}}]}` + "\n\n",
			end:  `data: {"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":3,"totalTokenCount":13}}` + "\n\n"},
		{name: "cohere", contentType: "text/event-stream", channel: channel(939814, channeltype.Cohere, "https://api.cohere.com", "command-r7b-12-2024"),
			text: "event: message-start\ndata: {\"id\":\"m\",\"type\":\"message-start\",\"delta\":{\"message\":{\"role\":\"assistant\"}}}\n\nevent: content-delta\ndata: {\"type\":\"content-delta\",\"index\":0,\"delta\":{\"message\":{\"content\":{\"text\":\"ack\"}}}}\n\n",
			end:  "event: message-end\ndata: {\"type\":\"message-end\",\"delta\":{\"finish_reason\":\"COMPLETE\",\"usage\":{\"billed_units\":{\"input_tokens\":10,\"output_tokens\":3},\"tokens\":{\"input_tokens\":10,\"output_tokens\":3}}}}\n\n"},
	}
}

// TestE2ENativeStreamEnd checks the streams of providers with their own format in every
// client format. A complete one ends as the format says. One that breaks off after its text
// ends with one error event, never with the mark of a complete answer. The first costs its
// receipt and the second the reservation, as a labelled estimate.
func TestE2ENativeStreamEnd(t *testing.T) {
	ends := map[string]string{e2eChat: "data: [DONE]", e2eResponses: "event: response.completed", e2eMessages: "event: message_stop"}
	failures := map[string]string{e2eChat: `data: {"error":{`, e2eResponses: "event: response.failed", e2eMessages: "event: error"}
	for _, provider := range e2eNativeStreams() {
		for _, protocol := range e2eProtocols {
			for _, kind := range []string{"whole", "cut", "reset"} {
				t.Run(provider.name+"/"+protocol+"/"+kind, func(t *testing.T) {
					body, whole := provider.text, kind == "whole"
					if whole {
						body += provider.end
					}
					env := newE2EEnv(t, func(e2eCall) e2eReply {
						return e2eReply{ContentType: provider.contentType, Body: body, Reset: kind == "reset"}
					}, provider.channel)
					before := env.ledger(t)
					path, request := e2eClientRequest(protocol, provider.channel.Models, true, "")
					res := env.post(t, path, request)
					require.Equal(t, 200, res.Code, "body=%s", res.Body)
					require.Contains(t, res.Body, "ack")
					charge := before.UserQuota - env.ledger(t).UserQuota
					if whole {
						require.Equal(t, 1, strings.Count(res.Body, ends[protocol]), "body=%s", res.Body)
						require.NotContains(t, res.Body, failures[protocol])
						require.EqualValues(t, 10+3*2, charge, "the provider's receipt")
						return
					}
					require.Equal(t, 1, strings.Count(res.Body, failures[protocol]), "body=%s", res.Body)
					require.NotContains(t, res.Body, ends[protocol])
					hold := before.UserQuota - env.upstream.calls[0].UserQuota
					require.GreaterOrEqual(t, charge, hold, "the provider may have worked on after its last event")
					env.requireSettled(t, res, before, charge, true)
				})
			}
		}
	}
}
