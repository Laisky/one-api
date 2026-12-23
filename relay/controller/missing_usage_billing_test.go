package controller

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// longAnswer is an answer whose token count is well above the counts that the
// partial receipts of these tests report.
var longAnswer = strings.Repeat("The quick brown fox jumps over the lazy dog. ", 12)

// requireEstimateLabels verifies that a consume log names its charge an estimate.
func requireEstimateLabels(t *testing.T, log model.Log) {
	t.Helper()
	require.Equal(t, true, log.Metadata["billing_estimated"])
	require.Equal(t, true, log.Metadata[model.LogMetadataKeyEstimatedCharge])
	require.NotEmpty(t, log.Metadata["billing_estimate_reason"])
}

// TestPartialUsageKeepsReportedCounts verifies that a provider count is used even
// when the receipt lacks another one, that only the missing count is made from the
// answer, and that such a charge is labeled and never below the reservation.
func TestPartialUsageKeepsReportedCounts(t *testing.T) {
	const name = "fixture-text"
	visible := openai.CountTokenText(longAnswer, name)
	require.Greater(t, visible, 100)
	for _, tc := range []struct {
		name, usage        string
		prompt, completion int
		estimated          bool
	}{
		{name: "complete", usage: `{"prompt_tokens":32,"completion_tokens":9,"total_tokens":41}`, prompt: 32, completion: 9},
		{name: "missing_total", usage: `{"prompt_tokens":32,"completion_tokens":9}`, prompt: 32, completion: 9},
		{name: "zero_total", usage: `{"prompt_tokens":32,"completion_tokens":9,"total_tokens":0}`, prompt: 32, completion: 9},
		{name: "completion_from_total", usage: `{"prompt_tokens":32,"total_tokens":732}`, prompt: 32, completion: 700, estimated: true},
		{name: "missing_completion", usage: `{"prompt_tokens":32}`, prompt: 32, completion: visible, estimated: true},
		{name: "missing_prompt", usage: `{"completion_tokens":900}`, completion: 900, estimated: true},
		{name: "empty", usage: `{}`, completion: visible, estimated: true},
		{name: "none", completion: visible, estimated: true},
	} {
		for _, protocol := range []string{"chat", "responses", "claude"} {
			for _, stream := range []bool{false, true} {
				for _, channel := range []int{channeltype.OpenAICompatible, channeltype.XAI, channeltype.Fireworks} {
					if protocol == "claude" && channel == channeltype.Fireworks {
						continue // Fireworks answers in the native Messages format.
					}
					t.Run(fmt.Sprintf("%s/%s/stream=%v/channel=%d", tc.name, protocol, stream, channel), func(t *testing.T) {
						responses := strings.NewReplacer("prompt_tokens", "input_tokens", "completion_tokens", "output_tokens").Replace(tc.usage)
						got := runUsageLedger(t, usageLedgerCase{channel: channel, model: name, protocol: protocol, stream: stream,
							chatUsage: tc.usage, responsesUsage: responses, answer: longAnswer, local: usageLedgerPrices()})
						if tc.prompt > 0 {
							require.Equal(t, tc.prompt, got.log.PromptTokens)
						} else {
							require.Positive(t, got.log.PromptTokens, "the admitted prompt stands in")
						}
						require.Equal(t, tc.completion, got.log.CompletionTokens)
						priced := int64(got.log.PromptTokens + 2*got.log.CompletionTokens)
						if tc.estimated {
							requireEstimateLabels(t, got.log)
							require.GreaterOrEqual(t, got.charge, priced)
							return
						}
						require.Equal(t, priced, got.charge)
						require.NotContains(t, got.log.Metadata, "billing_estimated")
					})
				}
			}
		}
	}
}

// TestUnreportedOutputCountsEverythingShown verifies the local count of an answer
// without usage: tool-call arguments and reasoning text are output, and the prompt
// includes the image that admission counted.
func TestUnreportedOutputCountsEverythingShown(t *testing.T) {
	const name = "fixture-text"
	arguments, err := json.Marshal(map[string]string{"text": longAnswer})
	require.NoError(t, err)
	encoded, err := json.Marshal(string(arguments))
	require.NoError(t, err)
	reasoning, err := json.Marshal("Think. " + longAnswer)
	require.NoError(t, err)
	shown := openai.CountTokenText(string(arguments), name) + openai.CountTokenText("Think. "+longAnswer, name)
	message := `{"role":"assistant","content":null,"reasoning_content":` + string(reasoning) +
		`,"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write","arguments":` + string(encoded) + `}}]}`
	buffered := `{"id":"fixture","object":"chat.completion","created":1,"model":"fixture","choices":[{"index":0,"message":` + message + `,"finish_reason":"tool_calls"}]}`
	streamed := `data: {"id":"fixture","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":` + message + `,"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"fixture","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n"
	const pixel = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	image := `[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":"` + pixel + `"}}]`
	for _, channel := range []int{channeltype.OpenAICompatible, channeltype.XAI, channeltype.Fireworks, channeltype.DeepInfra, channeltype.TogetherAI} {
		for _, protocol := range []string{"chat", "claude"} {
			if protocol == "claude" && (channel == channeltype.Fireworks || channel == channeltype.DeepInfra) {
				continue // These providers answer in the native Messages format.
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/channel=%d", protocol, stream, channel), func(t *testing.T) {
					tc := usageLedgerCase{channel: channel, model: name, protocol: protocol, stream: stream, raw: buffered, content: image, local: usageLedgerPrices()}
					if stream {
						tc.raw = streamed
					}
					if protocol == "claude" {
						tc.content = `[{"type":"text","text":"hello"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + strings.TrimPrefix(pixel, "data:image/png;base64,") + `"}}]`
					}
					got := runUsageLedger(t, tc)
					require.GreaterOrEqual(t, got.log.CompletionTokens, shown-10, "arguments and reasoning are output")
					require.LessOrEqual(t, got.log.CompletionTokens, shown+20, "nothing is counted twice")
					require.Greater(t, got.log.PromptTokens, 80, "the image is part of the prompt")
					require.GreaterOrEqual(t, got.charge, int64(got.log.PromptTokens+2*got.log.CompletionTokens))
					requireEstimateLabels(t, got.log)
				})
			}
		}
	}
}

// TestRefusalWithoutUsageIsCharged verifies that the explanation of a model that
// declines to answer is output like any other text when the provider reports no usage.
func TestRefusalWithoutUsageIsCharged(t *testing.T) {
	const name = "fixture-text"
	refusal, err := json.Marshal(longAnswer)
	require.NoError(t, err)
	message := `{"role":"assistant","content":null,"refusal":` + string(refusal) + `}`
	buffered := `{"id":"fixture","object":"chat.completion","created":1,"model":"fixture","choices":[{"index":0,"message":` + message + `,"finish_reason":"stop"}]}`
	streamed := `data: {"id":"fixture","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":` + message + `,"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"fixture","object":"chat.completion.chunk","created":1,"model":"fixture","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	shown := openai.CountTokenText(longAnswer, name)
	for _, channel := range []int{channeltype.OpenAICompatible, channeltype.XAI} {
		for _, protocol := range []string{"chat", "claude"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/channel=%d", protocol, stream, channel), func(t *testing.T) {
					tc := usageLedgerCase{channel: channel, model: name, protocol: protocol, stream: stream, raw: buffered, local: usageLedgerPrices()}
					if stream {
						tc.raw = streamed
					}
					got := runUsageLedger(t, tc)
					require.InDelta(t, shown, got.log.CompletionTokens, 5, "the refusal counts once")
					require.GreaterOrEqual(t, got.charge, int64(got.log.PromptTokens+2*got.log.CompletionTokens))
					requireEstimateLabels(t, got.log)
				})
			}
		}
	}
}

// TestUnseenReasoningIsCharged verifies the charge of a stream that broke before
// its usage arrived. The visible output is always charged. A model that can reason
// without showing it also costs the reasoning it can plausibly have generated: at
// least DEFAULT_MAX_TOKEN, more after a long run, and never more than the output
// limit of the request or the model.
func TestUnseenReasoningIsCharged(t *testing.T) {
	const answer = "It is 42."
	floor, rest := config.DefaultMaxToken, 1<<30
	for _, tc := range []struct {
		name, model, fields, reasoning string
		channel                        int
		age                            time.Duration
		// hidden is the expected addition before limit, the most output, applies.
		hidden, limit int
		maximum       int32
	}{
		{name: "openai", channel: channeltype.OpenAI, model: "gpt-5", hidden: floor},
		{name: "openai_long_run", channel: channeltype.OpenAI, model: "gpt-5", age: time.Minute, hidden: 60 * defaultOutputTokensPerSecond},
		{name: "openai_limit", channel: channeltype.OpenAI, model: "gpt-5", fields: `,"max_completion_tokens":300,"max_output_tokens":300`, hidden: rest, limit: 300},
		{name: "model_maximum", channel: channeltype.OpenAI, model: "gpt-5", age: time.Hour, maximum: 5000, hidden: rest, limit: 5000},
		{name: "reasoning_off", channel: channeltype.OpenAI, model: "gpt-5.6-luna", fields: `,"reasoning_effort":"none","reasoning":{"effort":"none"}`},
		{name: "off_by_default", channel: channeltype.OpenAI, model: "gpt-5.2"},
		{name: "ordinary_model", channel: channeltype.OpenAI, model: "gpt-4o", age: time.Minute},
		{name: "raw_reasoning_shown", channel: channeltype.DeepSeek, model: "deepseek-reasoner", reasoning: "Because of the book."},
		{name: "openrouter_summary_shown", channel: channeltype.OpenRouter, model: "openai/gpt-5", fields: `,"reasoning_effort":"high"`, reasoning: "Short summary.", hidden: floor},
		{name: "grok_limit_excludes_reasoning", channel: channeltype.XAI, model: "grok-4-fast-reasoning", fields: `,"max_completion_tokens":100,"max_output_tokens":100`, hidden: floor},
		{name: "groq_is_faster", channel: channeltype.Groq, model: "openai/gpt-oss-120b", age: time.Minute, hidden: 60 * groqOutputTokensPerSecond},
		{name: "unknown_model", channel: channeltype.OpenAICompatible, model: "fixture-text"},
		{name: "unknown_model_asked", channel: channeltype.OpenAICompatible, model: "fixture-text", fields: `,"reasoning_effort":"high","reasoning":{"effort":"high"}`, hidden: floor},
	} {
		for _, protocol := range []string{"chat", "responses"} {
			if protocol == "responses" && tc.reasoning != "" {
				continue
			}
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				local := usageLedgerPrices()
				local.MaxTokens = tc.maximum
				got := runUsageLedger(t, usageLedgerCase{channel: tc.channel, model: tc.model, protocol: protocol, stream: true, truncate: true,
					answer: answer, reasoning: tc.reasoning, fields: tc.fields, age: tc.age, local: local})
				visible := openai.CountTokenText(answer, tc.model) + openai.CountTokenText(tc.reasoning, tc.model)
				limit, reserved := tc.limit, 0
				if protocol == "chat" && slices.Contains([]int{channeltype.OpenAI, channeltype.OpenAICompatible, channeltype.OpenRouter}, tc.channel) {
					// Without a client limit these converters send the default one,
					// which the reservation covers.
					if tc.fields == "" || limit == 0 {
						limit = floor
					}
					reserved = limit
				} else if protocol == "responses" && tc.channel == channeltype.OpenAICompatible {
					limit = floor
				}
				if tc.limit == 300 {
					reserved = limit
				}
				hidden, slack := tc.hidden, 0
				if tc.age > 0 && hidden > 0 {
					// The run itself takes time, which counts at the same speed.
					slack = 30 * outputTokenRate(tc.channel)
				}
				if limit > 0 {
					hidden = min(hidden, limit-visible)
				}
				require.GreaterOrEqual(t, got.log.CompletionTokens, visible+hidden-3)
				require.LessOrEqual(t, got.log.CompletionTokens, visible+hidden+3+slack)
				require.InDelta(t, got.log.PromptTokens+2*max(got.log.CompletionTokens, reserved), got.charge, 4)
				requireEstimateLabels(t, got.log)
				if hidden == 0 {
					require.NotContains(t, got.log.Metadata, hiddenOutputMetadataKey)
					return
				}
				recorded, ok := got.log.Metadata[hiddenOutputMetadataKey].(float64)
				require.True(t, ok)
				require.InDelta(t, got.log.CompletionTokens-visible, recorded, 3)
			})
		}
	}
}

// TestBrokenTieredStreamIsNotChargedTheModelMaximum verifies a tiered model without
// a client limit. Its reservation covers the published 128,000 output tokens, but a
// stream that broke early costs the plausible output at the reserved prices.
func TestBrokenTieredStreamIsNotChargedTheModelMaximum(t *testing.T) {
	const answer = "It is 42."
	tiered := func(maximum int32) *model.ModelConfigLocal {
		return &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2, MaxTokens: maximum,
			Tiers: []model.ModelRatioTierLocal{{Ratio: 2, CompletionRatio: 2, InputTokenThreshold: 200000}}}
	}
	for _, tc := range []struct {
		name, model, protocol string
		channel, hidden       int
	}{
		{"reasoning", "gpt-5", "responses", channeltype.OpenAI, config.DefaultMaxToken},
		{"ordinary", "gpt-4o", "responses", channeltype.OpenAI, 0},
		{"reasoning", "grok-4-fast-reasoning", "responses", channeltype.XAI, config.DefaultMaxToken},
		{"reasoning", "grok-4-fast-reasoning", "chat", channeltype.XAI, config.DefaultMaxToken},
		{"ordinary", "grok-4-fast-non-reasoning", "chat", channeltype.XAI, 0},
	} {
		t.Run(tc.name+"/"+tc.model+"/"+tc.protocol, func(t *testing.T) {
			got := runUsageLedger(t, usageLedgerCase{channel: tc.channel, model: tc.model, protocol: tc.protocol, stream: true, truncate: true,
				answer: answer, local: tiered(100000)})
			visible := openai.CountTokenText(answer, tc.model)
			require.InDelta(t, visible+tc.hidden, got.log.CompletionTokens, 3)
			require.InDelta(t, got.log.PromptTokens+2*got.log.CompletionTokens, got.charge, 1)
			requireEstimateLabels(t, got.log)
		})
	}
}

// TestLostAnswerCostsThePlausibleOutput verifies a request that the provider accepted
// and whose answer and usage never arrived. Any model may have answered, so the
// charge is the prompt and the default output limit. A client limit is what the
// reservation holds, so that is the charge then.
func TestLostAnswerCostsThePlausibleOutput(t *testing.T) {
	const (
		created = `data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[],"usage":null}}` + "\n\n"
		blank   = `{"id":"x","object":"chat.completion","created":1,"model":"m"}`
	)
	for _, tc := range []struct {
		name, model, protocol, fields, raw string
		channel, output                    int
		stream                             bool
	}{
		{name: "ordinary", channel: channeltype.OpenAI, model: "gpt-4o", protocol: "responses", stream: true, raw: created, output: config.DefaultMaxToken},
		{name: "reasoning", channel: channeltype.OpenAI, model: "gpt-5", protocol: "responses", stream: true, raw: created, output: config.DefaultMaxToken},
		{name: "client_limit", channel: channeltype.OpenAI, model: "gpt-4o", protocol: "responses", stream: true, raw: created, fields: `,"max_output_tokens":300`, output: 300},
		{name: "converted_done_only", channel: channeltype.OpenAICompatible, model: "fixture-text", protocol: "responses", stream: true, raw: "data: [DONE]\n\n", output: config.DefaultMaxToken},
		{name: "converted_blank_body", channel: channeltype.OpenAICompatible, model: "fixture-text", protocol: "responses", raw: blank, output: config.DefaultMaxToken},
		{name: "chat_blank_body", channel: channeltype.OpenAICompatible, model: "fixture-text", protocol: "chat", raw: blank, output: config.DefaultMaxToken},
		{name: "chat_client_limit", channel: channeltype.OpenAICompatible, model: "fixture-text", protocol: "chat", raw: blank, fields: `,"max_tokens":300`, output: 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runUsageLedger(t, usageLedgerCase{channel: tc.channel, model: tc.model, protocol: tc.protocol, stream: tc.stream, truncate: true,
				raw: tc.raw, fields: tc.fields, local: usageLedgerPrices()})
			require.InDelta(t, 8+2*tc.output, got.charge, 2, "the prompt of 8 to 10 tokens and the output")
			requireEstimateLabels(t, got.log)
			if tc.fields == "" && tc.protocol == "responses" {
				require.Equal(t, tc.output, got.log.CompletionTokens)
				require.EqualValues(t, tc.output, got.log.Metadata[hiddenOutputMetadataKey])
			}
		})
	}
}
