package controller

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// nativeAnswerWire renders an answer in the wire format of a provider with its own API.
type nativeAnswerWire struct {
	// buffered takes the text and the usage member, which starts with a comma.
	buffered string
	// delta is a stream event with text, end the provider's last event with the usage.
	delta, end string
	// promptOnly is a usage member that counts 11 input tokens and no output.
	promptOnly string
}

// nativeAnswerWires are the wire formats of the fixtures in legacyClaudeFixtures.
var nativeAnswerWires = map[string]nativeAnswerWire{
	"ali": {
		buffered:   `{"output":{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"%s"}}]},"request_id":"r1"%s}`,
		delta:      `data:{"output":{"choices":[{"message":{"role":"assistant","content":"%s"},"finish_reason":"null"}]},"request_id":"r1"}` + "\n\n",
		end:        `data:{"output":{"choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]},"request_id":"r1"%s}` + "\n\n",
		promptOnly: `,"usage":{"input_tokens":11}`,
	},
	"baidu": {
		buffered:   `{"id":"as-1","object":"chat.completion","created":1,"result":"%s"%s}`,
		delta:      `data: {"id":"as-1","result":"%s","is_end":false}` + "\n\n",
		end:        `data: {"id":"as-1","result":"","is_end":true%s}` + "\n\n",
		promptOnly: `,"usage":{"prompt_tokens":11}`,
	},
	"cohere": {
		buffered:   `{"id":"r1","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"%s"}]}%s}`,
		delta:      "event: content-delta\n" + `data: {"type":"content-delta","index":0,"delta":{"message":{"content":{"text":"%s"}}}}` + "\n\n",
		end:        "event: message-end\n" + `data: {"type":"message-end","delta":{"finish_reason":"COMPLETE"%s}}` + "\n\n",
		promptOnly: `,"usage":{"tokens":{"input_tokens":11}}`,
	},
	"ollama": {
		buffered:   `{"model":"llama3","message":{"role":"assistant","content":"%s"},"done":true%s}`,
		delta:      `{"model":"llama3","message":{"role":"assistant","content":"%s"},"done":false}` + "\n",
		end:        `{"model":"llama3","message":{"role":"assistant","content":""},"done":true%s}` + "\n",
		promptOnly: `,"prompt_eval_count":11`,
	},
	"zhipu_v3": {
		buffered:   `{"code":200,"msg":"ok","success":true,"data":{"task_id":"t1","choices":[{"role":"assistant","content":"%s"}]%s}}`,
		delta:      "data:%s\n\n",
		end:        `meta:{"request_id":"r1","task_id":"t1","task_status":"SUCCESS"%s}` + "\n\n",
		promptOnly: `,"usage":{"prompt_tokens":11}`,
	},
	"tencent": {
		buffered:   `{"Response":{"Choices":[{"FinishReason":"stop","Message":{"Role":"assistant","Content":"%s"}}],"RequestId":"r1"%s}}`,
		delta:      `data:{"Choices":[{"Delta":{"Role":"assistant","Content":"%s"},"FinishReason":""}]}` + "\n\n",
		end:        `data:{"Choices":[{"Delta":{"Content":""},"FinishReason":"stop"}]%s}` + "\n\n",
		promptOnly: `,"Usage":{"PromptTokens":11}`,
	},
	"coze": {
		buffered: `{"conversation_id":"c1","code":0,"msg":"success","messages":[{"role":"assistant","type":"answer","content":"%s","content_type":"text"}]%s}`,
		delta:    `data:{"event":"message","message":{"role":"assistant","type":"answer","content":"%s","content_type":"text"},"is_finish":false,"index":0,"conversation_id":"c1"}` + "\n\n",
		end:      `data:{"event":"done"%s}` + "\n\n",
	},
	"aiproxy_library": {
		buffered: `{"success":true,"answer":"%s","documents":[]%s}`,
		delta:    `data:{"content":"%s","finish":false,"model":"gpt-4o-mini"}` + "\n\n",
		end:      `data:{"content":"","finish":true,"model":"gpt-4o-mini"%s}` + "\n\n",
	},
}

// TestNativeAnswerWithoutOutputCountIsCounted proves one rule for every provider with
// its own wire format. When the provider leaves out the output count, or its stream
// breaks before the usage, the charge covers the whole answer that it produced, keeps
// a reported input count, and is labeled as an estimate. Each answer is longer than
// the 64 tokens that the reservation holds, so a charge of the reservation fails.
func TestNativeAnswerWithoutOutputCountIsCounted(t *testing.T) {
	text := strings.TrimSpace(longAnswer)
	half := len(text) / 2
	for name, wire := range nativeAnswerWires {
		stream := fmt.Sprintf(wire.delta, text[:half]) + fmt.Sprintf(wire.delta, text[half:])
		answers := map[string]struct {
			body            string
			stream, cut     bool
			reportsTheInput bool
		}{
			"buffered_none": {body: fmt.Sprintf(wire.buffered, text, "")},
			"stream_none":   {body: stream + fmt.Sprintf(wire.end, ""), stream: true},
			"stream_cut":    {body: stream, stream: true, cut: true},
		}
		if wire.promptOnly != "" {
			added := answers["buffered_none"]
			added.body, added.reportsTheInput = fmt.Sprintf(wire.buffered, text, wire.promptOnly), true
			answers["buffered_input_only"] = added
			added = answers["stream_none"]
			added.body, added.reportsTheInput = stream+fmt.Sprintf(wire.end, wire.promptOnly), true
			answers["stream_input_only"] = added
		}
		for kind, answer := range answers {
			for _, protocol := range []string{"chat", "messages", "responses"} {
				t.Run(name+"/"+kind+"/"+protocol, func(t *testing.T) {
					fx := legacyClaudeFixtureNamed(t, name)
					native := fx.reply
					generation := fx.chatPath
					if answer.stream && fx.streamPath != "" {
						generation = fx.streamPath
					}
					fx.reply = func(stream bool, r *http.Request) legacyWireReply {
						reply := native(stream, r)
						if r.URL.Path == generation {
							reply.Body, reply.Truncate = answer.body, answer.cut
						}
						return reply
					}
					got := runLegacyClaudeFixture(t, fx, protocol, answer.stream)
					if !answer.cut {
						require.Nil(t, got.apiErr)
					}
					visible := openai.CountTokenText(text, fx.model)
					require.Greater(t, visible, 100)
					log := lastConsumeLog(t)
					require.Equal(t, visible, log.CompletionTokens, "everything the provider produced is output")
					prompt := got.promptQuote
					if answer.reportsTheInput {
						prompt = 11
					}
					require.Equal(t, prompt, log.PromptTokens)
					requireEstimateLabels(t, log)
					reservation := int64(2*got.promptQuote + 6*64)
					if protocol != "messages" {
						reservation += 2 * config.PreConsumedQuota
					}
					require.Equal(t, max(reservation, int64(2*prompt+6*visible)), got.charge)
					require.Equal(t, got.charge, got.consume)
				})
			}
		}
	}
}

// TestCloudflareUsageDecidesTheCharge pins the live path of Workers AI, which answers
// in the OpenAI format. A reported count wins over the length of the answer. Without
// one, reasoning and tool-call arguments are output too, and a stream that breaks
// costs at least what was delivered.
func TestCloudflareUsageDecidesTheCharge(t *testing.T) {
	reasoning := strings.TrimSpace(longAnswer)
	const (
		arguments = `{\"city\":\"Paris\",\"unit\":\"celsius\"}`
		usage     = `,"usage":{"prompt_tokens":11,"completion_tokens":20,"total_tokens":31}`
		call      = `"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"weather","arguments":"` + arguments + `"}}]`
	)
	member := `"role":"assistant","content":null,"reasoning_content":"` + reasoning + `",` + call
	buffered := func(usage string) string {
		return `{"id":"cf","object":"chat.completion","created":1,"model":"fixture","choices":[{"index":0,"message":{` + member + `},"finish_reason":"tool_calls"}]` + usage + `}`
	}
	chunk := func(choices, usage string) string {
		return `data: {"id":"cf","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[` + choices + `]` + usage + "}\n\n"
	}
	delivered := chunk(`{"index":0,"delta":{`+member+`},"finish_reason":null}`, "")
	finish := chunk(`{"index":0,"delta":{},"finish_reason":"tool_calls"}`, "")
	produced := openai.CountTokenText(reasoning, "gpt-4o") + openai.CountTokenText(strings.ReplaceAll(arguments, `\"`, `"`), "gpt-4o")
	require.Greater(t, produced, 100)
	for name, tc := range map[string]struct {
		body                  string
		stream, cut, reported bool
	}{
		"buffered":      {body: buffered(usage), reported: true},
		"buffered_none": {body: buffered("")},
		"stream":        {body: delivered + finish + chunk("", usage) + "data: [DONE]\n\n", stream: true, reported: true},
		"stream_none":   {body: delivered + finish + "data: [DONE]\n\n", stream: true},
		"stream_cut":    {body: delivered, stream: true, cut: true},
	} {
		for _, protocol := range []string{"chat", "responses", "claude"} {
			t.Run(name+"/"+protocol, func(t *testing.T) {
				got := runUsageLedger(t, usageLedgerCase{channel: channeltype.Cloudflare, model: "@cf/zai-org/glm-4.7-flash",
					protocol: protocol, stream: tc.stream, raw: tc.body, truncate: tc.cut, local: usageLedgerPrices()})
				if tc.reported {
					require.EqualValues(t, 11+2*20, got.charge)
					require.NotContains(t, got.log.Metadata, "billing_estimated")
					return
				}
				require.GreaterOrEqual(t, got.log.CompletionTokens, produced, "reasoning and tool calls are output")
				require.GreaterOrEqual(t, got.charge, int64(got.log.PromptTokens+2*got.log.CompletionTokens))
				requireEstimateLabels(t, got.log)
			})
		}
	}
}
