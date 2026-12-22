package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// audioChatExchange is one chat-style request answered by a scripted provider.
type audioChatExchange struct {
	channel           int
	path, model       string
	request, response string
	stream            bool
	config            *model.ModelConfigLocal
	group             float64
}

// audioChatOutcome is what one exchange cost and what the client and the consume
// log were told about it.
type audioChatOutcome struct {
	held, charged int64
	// sent is the body that the provider received.
	sent, body string
	log        model.Log
	err        *relaymodel.ErrorWithStatusCode
}

// relay runs the exchange through the production helper of its path on a fresh
// ledger. Parameters: t is the test. Returns: the reservation, the charge, the
// client response and the only consume log.
func (e audioChatExchange) relay(t *testing.T) audioChatOutcome {
	t.Helper()
	const balance = int64(500_000_000)
	xaiVideoSetup(t, balance, false)
	contentType := "application/json"
	if e.stream {
		contentType = "text/event-stream"
	}
	received := loopbackProvider(t, contentType, e.response)
	base := "https://api.openai.com"
	if e.channel == channeltype.Azure {
		base = "https://audio-test.openai.azure.com"
	}
	c, w, id := protocolContext(t, e.channel, e.model, e.path, e.request, base, balance, e.group, false, e.config)
	if e.channel == channeltype.Azure {
		c.Set(ctxkey.Config, model.ChannelConfig{APIVersion: "2025-04-01-preview"})
	}
	clearNativeSettledLedger(t, id)
	outcome := audioChatOutcome{err: regionalEndpoint{path: e.path}.relay(c)}
	drainCriticalTasks(t)
	outcome.held = c.GetInt64(ctxkey.PreConsumedQuotaAmount)
	outcome.charged = balance - reloadUserQuota(t)
	outcome.sent, outcome.body = received(), w.Body.String()
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&logs).Error)
	if outcome.charged > 0 {
		require.Len(t, logs, 1, "one consume log per charge")
		outcome.log = logs[0]
		require.EqualValues(t, outcome.charged, logs[0].Quota)
		require.Equal(t, outcome.charged, requestCostQuota(t, id))
	}
	return outcome
}

// chatAudioUsage renders a Chat Completions usage object. Parameters: prompt and
// completion are the totals, and promptDetails and completionDetails the raw
// breakdown members, omitted when empty.
func chatAudioUsage(prompt, completion int, promptDetails, completionDetails string) string {
	usage := fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d`, prompt, completion, prompt+completion)
	if promptDetails != "" {
		usage += `,"prompt_tokens_details":{` + promptDetails + `}`
	}
	if completionDetails != "" {
		usage += `,"completion_tokens_details":{` + completionDetails + `}`
	}
	return usage + "}"
}

// chatAudioResponse renders a provider answer that carries usage. Parameters:
// stream selects server-sent events over one JSON body.
func chatAudioResponse(stream bool, usage string) string {
	if !stream {
		return `{"id":"c1","object":"chat.completion","created":1,"model":"gpt-audio","choices":[{"index":0,"message":{"role":"assistant","content":null,"audio":{"id":"a1","data":"AAAA","transcript":"hello there","expires_at":1}},"finish_reason":"stop"}],"usage":` + usage + `}`
	}
	chunk := func(choices, usage string) string {
		return `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-audio","choices":` + choices + `,"usage":` + usage + "}\n\n"
	}
	return chunk(`[{"index":0,"delta":{"role":"assistant","audio":{"id":"a1","transcript":"hello there"}},"finish_reason":null}]`, "null") +
		chunk(`[{"index":0,"delta":{"audio":{"data":"AAAA"}},"finish_reason":null}]`, "null") +
		chunk(`[{"index":0,"delta":{},"finish_reason":"stop"}]`, "null") +
		chunk(`[]`, usage) + "data: [DONE]\n\n"
}

// audioChatRequest renders a request with audio input that asks for spoken output.
func audioChatRequest(stream bool) string {
	return fmt.Sprintf(`{"model":"alias","modalities":["text","audio"],"audio":{"voice":"alloy","format":"pcm16"},"stream":%t,"messages":[{"role":"user","content":[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":{"data":"%s","format":"wav"}}]}]}`,
		stream, silentWAVBase64)
}

// TestChatAudioTokensSettleAtTheirOwnPrices proves that one receipt costs the same
// whether it is buffered or streamed, from OpenAI or Azure, and that the client and
// the consume log keep the provider's token counts. gpt-audio costs $2.50/$32 per
// 1M text/audio input tokens and $10/$64 per 1M text/audio output tokens
// (https://developers.openai.com/api/docs/pricing): 1.25, 16, 5 and 32 quota.
func TestChatAudioTokensSettleAtTheirOwnPrices(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		prompt, completion               int
		promptDetails, completionDetails string
		want                             int64
		estimateReason                   string
	}{
		{"complete breakdown", 1000, 500, `"text_tokens":100,"audio_tokens":900,"cached_tokens":0`, `"text_tokens":100,"audio_tokens":400,"reasoning_tokens":0`, 27825, ""},
		// "Audio input tokens present in the prompt": the rest is text.
		{"text count absent", 1000, 500, `"cached_tokens":0,"audio_tokens":900`, `"reasoning_tokens":0,"audio_tokens":400`, 27825, ""},
		{"tokens missing from the breakdown", 1000, 500, `"text_tokens":100,"audio_tokens":800`, `"text_tokens":60,"audio_tokens":400`, 100*1.25 + 900*16 + 60*5 + 440*32, "unattributed_tokens_at_audio_price"},
		{"no breakdown", 1000, 500, "", "", 1000*16 + 500*32, "unattributed_tokens_at_audio_price"},
	} {
		for _, stream := range []bool{false, true} {
			for _, channel := range []int{channeltype.OpenAI, channeltype.Azure} {
				t.Run(fmt.Sprintf("%s/stream=%t/channel=%d", tc.name, stream, channel), func(t *testing.T) {
					usage := chatAudioUsage(tc.prompt, tc.completion, tc.promptDetails, tc.completionDetails)
					got := audioChatExchange{channel: channel, path: "/v1/chat/completions", model: "gpt-audio", group: 1, stream: stream,
						request: audioChatRequest(stream), response: chatAudioResponse(stream, usage)}.relay(t)
					require.Nil(t, got.err)
					require.Equal(t, tc.want, got.charged)
					require.Equal(t, tc.prompt, got.log.PromptTokens, "the log keeps the provider's count")
					require.Equal(t, tc.completion, got.log.CompletionTokens)
					require.Contains(t, got.body, fmt.Sprintf(`"prompt_tokens":%d,"completion_tokens":%d`, tc.prompt, tc.completion), "the client sees the provider's count")
					if tc.estimateReason == "" {
						require.NotContains(t, got.log.Metadata, "billing_estimated")
						return
					}
					require.Equal(t, true, got.log.Metadata["billing_estimated"])
					require.Equal(t, tc.estimateReason, got.log.Metadata["billing_estimate_reason"])
				})
			}
		}
	}
}

// TestChatAudioTokensThroughOtherClientFormats proves that a Claude Messages client
// and a Responses client pay the audio prices of the same upstream receipt.
func TestChatAudioTokensThroughOtherClientFormats(t *testing.T) {
	usage := chatAudioUsage(1000, 500, `"text_tokens":100,"audio_tokens":900`, `"text_tokens":100,"audio_tokens":400`)
	for _, stream := range []bool{false, true} {
		for path, request := range map[string]string{
			"/v1/messages":  `{"model":"alias","max_tokens":128,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`,
			"/v1/responses": `{"model":"alias","max_output_tokens":128,"stream":%t,"input":"hi"}`,
		} {
			for _, channel := range []int{channeltype.OpenAI, channeltype.OpenAICompatible} {
				t.Run(fmt.Sprintf("%s/stream=%t/channel=%d", path, stream, channel), func(t *testing.T) {
					got := audioChatExchange{channel: channel, path: path, model: "gpt-audio", group: 1, stream: stream,
						request: fmt.Sprintf(request, stream), response: chatAudioResponse(stream, usage)}.relay(t)
					require.Nil(t, got.err)
					require.EqualValues(t, 27825, got.charged)
					require.Equal(t, 1000, got.log.PromptTokens)
					require.Equal(t, 500, got.log.CompletionTokens)
				})
			}
		}
	}
}

// TestChatAudioReservationCoversSpokenExchange proves that a request with audio
// input and spoken output reserves what a typical answer costs, not the text price.
func TestChatAudioReservationCoversSpokenExchange(t *testing.T) {
	usage := chatAudioUsage(110, 260, `"text_tokens":10,"audio_tokens":100`, `"text_tokens":60,"audio_tokens":200`)
	request := strings.Replace(audioChatRequest(false), `"modalities"`, `"max_completion_tokens":300,"modalities"`, 1)
	got := audioChatExchange{channel: channeltype.OpenAI, path: "/v1/chat/completions", model: "gpt-audio", group: 1,
		request: request, response: chatAudioResponse(false, usage)}.relay(t)
	require.Nil(t, got.err)
	require.GreaterOrEqual(t, got.held, got.charged)
	// Without a stated limit the hold covers a minute of speech.
	got = audioChatExchange{channel: channeltype.OpenAI, path: "/v1/chat/completions", model: "gpt-audio", group: 1,
		request: audioChatRequest(false), response: chatAudioResponse(false, usage)}.relay(t)
	require.Nil(t, got.err)
	require.GreaterOrEqual(t, got.held, got.charged)
}

// TestInterruptedAudioStreamPaysForReceivedSpeech proves that a stream that ends
// before its usage chunk still pays for the audio that was delivered. The provider
// counts 20 output tokens per second of 24 kHz 16-bit audio
// (https://developers.openai.com/api/docs/guides/realtime-costs).
func TestInterruptedAudioStreamPaysForReceivedSpeech(t *testing.T) {
	speech := strings.Repeat("AAAA", 10*48000/3) // ten seconds of PCM16
	chunk := func(delta string) string {
		return `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-audio","choices":[{"index":0,"delta":` + delta + `,"finish_reason":null}]}` + "\n\n"
	}
	got := audioChatExchange{channel: channeltype.OpenAI, path: "/v1/chat/completions", model: "gpt-audio", group: 1, stream: true,
		request: audioChatRequest(true), response: chunk(`{"role":"assistant","audio":{"id":"a1","transcript":"hello there"}}`) + chunk(`{"audio":{"data":"`+speech+`"}}`)}.relay(t)
	require.GreaterOrEqual(t, got.charged, int64(200*32), "ten seconds are 200 audio tokens at 32 quota")
	require.Equal(t, true, got.log.Metadata["billing_estimated"])
}

// silentWAVBase64 is a 0.1 second silent recording: 8 kHz, 16-bit, mono.
var silentWAVBase64 = func() string {
	const samples = 800
	header := []byte("RIFF\x64\x06\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x40\x06\x00\x00")
	encoded, err := json.Marshal(append(header, make([]byte, samples*2)...))
	if err != nil {
		panic(err)
	}
	return strings.Trim(string(encoded), `"`)
}()

// TestSpokenReplyTextIsFreeWhereTheProviderSaysSo relays a spoken reply of
// qwen3.5-omni-plus with the usage of Alibaba's example. Its output is sold as "text +
// audio, only audio is billed" (https://help.aliyun.com/zh/model-studio/model-pricing):
// 1,000 text tokens in at CNY 7 and 8,300 audio tokens out at CNY 213 per 1M tokens, at
// 7 CNY per USD. A reply without audio pays for its text. Only the OpenAI-compatible
// Bailian channel can return speech; the native protocol serves text.
func TestSpokenReplyTextIsFreeWhereTheProviderSaysSo(t *testing.T) {
	spoken := chatAudioUsage(1000, 10_300, `"text_tokens":1000`, `"audio_tokens":8300,"text_tokens":2000`)
	written := chatAudioUsage(1000, 2000, `"text_tokens":1000`, `"text_tokens":2000`)
	for _, stream := range []bool{false, true} {
		for usage, want := range map[string]int64{spoken: 500 + 126279, written: 500 + 5715} {
			got := audioChatExchange{channel: channeltype.AliBailian, path: "/v1/chat/completions", model: "qwen3.5-omni-plus", group: 1, stream: stream,
				request: audioChatRequest(stream), response: chatAudioResponse(stream, usage)}.relay(t)
			require.Nil(t, got.err)
			require.InDelta(t, want, got.charged, 1, "stream=%t usage=%s", stream, usage)
			require.NotContains(t, got.log.Metadata, "billing_estimated")
		}
	}
}
