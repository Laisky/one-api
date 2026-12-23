package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// lastConsumeLog returns the consume log of the request that ran last.
func lastConsumeLog(t *testing.T) model.Log {
	t.Helper()
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id DESC").First(&log).Error)
	return log
}

// TestProprietaryProviderUsage replays answers of providers with their own wire
// format through the Chat Completions and Claude Messages controllers. Every count
// that the provider reports is charged as reported. A missing one is counted from
// the answer, labeled, and never charged below the reservation. A refusal is not a
// finished answer: its hold stays open for the retry loop, which refunds it.
func TestProprietaryProviderUsage(t *testing.T) {
	const (
		// receipt is 11 input tokens at 2 and 2 output tokens at 6.
		receipt = int64(34)
		tencent = `{"Response":{"Choices":[{"FinishReason":"stop","Message":{"Role":"assistant","Content":"ack"}}]%s,"RequestId":"r1"}}`
		chunks  = "data:{\"Choices\":[{\"Delta\":{\"Role\":\"assistant\",\"Content\":\"ack\"},\"FinishReason\":\"\"}]}\n\ndata:{\"Choices\":[{\"Delta\":{\"Content\":\"\"},\"FinishReason\":\"stop\"}]%s}\n\n"
		done    = `{"id":"p1","status":"succeeded","output":["a","ck"],"metrics":%s,"urls":{"get":"https://example.com/v1/predictions/p1","stream":"https://example.com/v1/streams/p1"}}`
	)
	for _, tc := range []struct {
		name, fixture, path, body string
		stream                    bool
		prompt, completion        int
		measured, refused         bool
	}{
		{name: "tencent_total_only", fixture: "tencent", path: "/", body: fmt.Sprintf(tencent, `,"Usage":{"PromptTokens":11,"TotalTokens":211}`), prompt: 11, completion: 200},
		{name: "tencent_none", fixture: "tencent", path: "/", body: fmt.Sprintf(tencent, ""), completion: 1},
		{name: "tencent_stream_none", fixture: "tencent", path: "/", body: fmt.Sprintf(chunks, ""), stream: true, completion: 1},
		{name: "tencent_stream_no_total", fixture: "tencent", path: "/", body: fmt.Sprintf(chunks, `,"Usage":{"PromptTokens":11,"CompletionTokens":2}`), stream: true, prompt: 11, completion: 2, measured: true},
		{name: "tencent_stream_total_only", fixture: "tencent", path: "/", body: fmt.Sprintf(chunks, `,"Usage":{"PromptTokens":11,"TotalTokens":211}`), stream: true, prompt: 11, completion: 200},
		{name: "replicate_metrics", fixture: "replicate", path: "/v1/predictions/p1", body: fmt.Sprintf(done, `{"input_token_count":11,"output_token_count":2}`), prompt: 11, completion: 2, measured: true},
		{name: "replicate_stream_metrics", fixture: "replicate", path: "/v1/predictions/p1", body: fmt.Sprintf(done, `{"input_token_count":11,"output_token_count":2}`), stream: true, prompt: 11, completion: 2, measured: true},
		{name: "replicate_no_metrics", fixture: "replicate", path: "/v1/predictions/p1", body: fmt.Sprintf(done, `{"predict_time":1.5}`), completion: 1},
		{name: "coze_none", fixture: "coze", path: "/open_api/v2/chat", body: `{"code":0,"messages":[{"role":"assistant","type":"answer","content":"ack","content_type":"text"}]}`, completion: 1},
		{name: "palm_none", fixture: "palm", path: "/v1beta2/models/chat-bison-001:generateMessage", body: `{"candidates":[{"author":"1","content":"ack"}]}`, completion: 1},
		{name: "aiproxy_none", fixture: "aiproxy_library", path: "/api/library/ask", body: `{"success":true,"answer":"ack","documents":[{"title":"T","url":"https://example.com/a/long/address/that/is/no/output"}]}`, completion: 1},
		{name: "coze_refused", fixture: "coze", path: "/open_api/v2/chat", body: `{"code":700012006,"msg":"access token invalid"}`, refused: true},
	} {
		for _, protocol := range []string{"chat", "messages"} {
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				fx := legacyClaudeFixtureNamed(t, tc.fixture)
				native := fx.reply
				fx.reply = func(stream bool, r *http.Request) legacyWireReply {
					answer := native(stream, r)
					if r.URL.Path == tc.path {
						answer.Body = tc.body
					}
					return answer
				}
				got := runLegacyClaudeFixture(t, fx, protocol, tc.stream)
				if tc.refused {
					require.NotNil(t, got.apiErr)
					require.Zero(t, got.consume)
					return
				}
				require.Nil(t, got.apiErr)
				log := lastConsumeLog(t)
				require.Equal(t, tc.completion, log.CompletionTokens)
				if tc.prompt > 0 {
					require.Equal(t, tc.prompt, log.PromptTokens)
				} else {
					require.Equal(t, got.promptQuote, log.PromptTokens, "the admitted prompt stands in")
				}
				if tc.measured {
					require.Equal(t, receipt, got.charge)
					require.NotContains(t, log.Metadata, "billing_estimated")
					return
				}
				requireEstimateLabels(t, log)
				reservation := int64(2*got.promptQuote + 6*64)
				if protocol == "chat" {
					reservation += 2 * config.PreConsumedQuota
				}
				require.Equal(t, max(reservation, int64(2*log.PromptTokens+6*log.CompletionTokens)), got.charge)
			})
		}
	}
}

// TestDeepInfraCompletionUsage verifies the legacy completions endpoint: reasoning
// outside completion_tokens is output, and an answer without usage is counted and
// labeled, also when its stream broke.
func TestDeepInfraCompletionUsage(t *testing.T) {
	const name = "fixture-text"
	text, err := json.Marshal(longAnswer)
	require.NoError(t, err)
	visible := openai.CountTokenText(longAnswer, name)
	chunk := `{"id":"cmpl","object":"text_completion","choices":[{"index":0,"text":` + string(text) + `}]%s}`
	const outside = `,"usage":{"prompt_tokens":9,"completion_tokens":124,"total_tokens":1674,"completion_tokens_details":{"reasoning_tokens":1541}}`
	for _, tc := range []struct {
		name, usage        string
		prompt, completion int
		truncate           bool
	}{
		{name: "reasoning_outside", usage: outside, prompt: 9, completion: 1665},
		{name: "no_total", usage: `,"usage":{"prompt_tokens":9,"completion_tokens":124}`, prompt: 9, completion: 124},
		{name: "none", completion: visible},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				raw := fmt.Sprintf(chunk, tc.usage)
				if stream {
					raw = "data: " + raw + "\n\ndata: [DONE]\n\n"
				}
				got := runUsageLedger(t, usageLedgerCase{channel: channeltype.DeepInfra, model: name, protocol: "completions", stream: stream,
					raw: raw, local: usageLedgerPrices()})
				require.Equal(t, tc.completion, got.log.CompletionTokens)
				priced := int64(got.log.PromptTokens + 2*got.log.CompletionTokens)
				if tc.prompt == 0 {
					requireEstimateLabels(t, got.log)
					require.GreaterOrEqual(t, got.charge, priced)
					return
				}
				require.Equal(t, tc.prompt, got.log.PromptTokens)
				require.Equal(t, priced, got.charge)
				require.NotContains(t, got.log.Metadata, "billing_estimated")
			})
		}
	}
}

// TestGeminiAnswerWithoutUsageCountsEverything verifies that a Gemini answer without
// usageMetadata is charged for its thoughts and its function-call arguments, for
// Chat and Claude clients, and that the charge is labeled.
func TestGeminiAnswerWithoutUsageCountsEverything(t *testing.T) {
	const name = "gemini-2.5-flash"
	text, err := json.Marshal(longAnswer)
	require.NoError(t, err)
	shown := openai.CountTokenText(longAnswer, name)
	raw := `{"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":` + string(text) + `,"thought":true},` +
		`{"functionCall":{"name":"write","args":{"text":` + string(text) + `}}}]}}]}`
	for _, protocol := range []string{"chat", "claude"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", protocol, stream), func(t *testing.T) {
				body := raw
				if stream {
					body = "data: " + raw + "\n\n"
				}
				got := runUsageLedger(t, usageLedgerCase{channel: channeltype.Gemini, model: name, protocol: protocol, stream: stream,
					raw: body, local: usageLedgerPrices()})
				require.GreaterOrEqual(t, got.log.CompletionTokens, 2*shown-10, "thoughts and arguments are output")
				require.Greater(t, got.charge, int64(4*shown-20))
				requireEstimateLabels(t, got.log)
			})
		}
	}
	require.Greater(t, shown, 100)
	require.True(t, strings.HasSuffix(longAnswer, " "))
}
