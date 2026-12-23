package controller

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// durationChatRequest renders a request with recordings. Parameters: stream selects
// server-sent events and recordings are the raw JSON values of input_audio.
func durationChatRequest(stream bool, recordings ...string) string {
	parts := `{"type":"text","text":"listen"}`
	for _, recording := range recordings {
		parts += `,{"type":"input_audio","input_audio":` + recording + `}`
	}
	return fmt.Sprintf(`{"model":"alias","max_tokens":200,"stream":%t,"messages":[{"role":"user","content":[%s]}]}`, stream, parts)
}

// durationChatResponse renders an answer of a model that bills recordings by their
// duration. Parameters: stream selects server-sent events and usage is the receipt.
func durationChatResponse(stream bool, usage string) string {
	if !stream {
		return `{"id":"c1","object":"chat.completion","created":1,"model":"voxtral-small-2507","choices":[{"index":0,"message":{"role":"assistant","content":"hello there"},"finish_reason":"stop"}],"usage":` + usage + `}`
	}
	return `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"voxtral-small-2507","choices":[{"index":0,"delta":{"role":"assistant","content":"hello there"},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"voxtral-small-2507","choices":[{"index":0,"delta":{"content":""},"finish_reason":"stop"}],"usage":` + usage + "}\n\ndata: [DONE]\n\n"
}

// TestChatAudioSoldByDuration proves that a chat model whose recordings are sold by
// the minute and whose text is sold by the token charges both. voxtral-small-2507 costs
// $0.004 per audio minute and $0.10/$0.30 per 1M text tokens
// (https://docs.mistral.ai/models/voxtral-small-25-07): 2,000 quota per minute, 0.05
// per input token and 0.15 per output token. The receipt states the duration in
// prompt_audio_seconds (https://docs.mistral.ai/api/endpoint/chat).
func TestChatAudioSoldByDuration(t *testing.T) {
	const unknown = "audio_duration_unknown_at_longest_recording"
	encoded := base64.StdEncoding.EncodeToString(silentWAV(t, 90))
	object := `{"data":"` + encoded + `","format":"wav"}`
	const text = 1000*0.05 + 200*0.15
	receipt := func(extra string) string {
		return `{"prompt_tokens":1000,"completion_tokens":200,"total_tokens":1200` + extra + `}`
	}
	for _, tc := range []struct {
		name       string
		recordings []string
		usage      string
		config     *model.ModelConfigLocal
		group      float64
		want       int64
		reason     any
	}{
		{name: "reported duration", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60`), want: 2000 + text},
		{name: "reported duration and audio tokens", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60,"prompt_tokens_details":{"audio_tokens":740,"cached_tokens":0}`), want: 2000 + 260*0.05 + 200*0.15},
		{name: "duration measured by the gateway", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":null`), want: 3000 + text},
		// Mistral documents an empty object as a possible duration. It states no length.
		{name: "empty duration measured by the gateway", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":{}`), want: 3000 + text},
		{name: "empty duration of unknown length", recordings: []string{`"https://example.com/speech.mp3"`}, usage: receipt(`,"prompt_audio_seconds":{}`), want: 87382 + text, reason: unknown},
		{name: "empty duration without a recording", usage: receipt(`,"prompt_audio_seconds":{}`), want: text},
		{name: "base64 text", recordings: []string{`"` + encoded + `"`}, usage: receipt(``), want: 3000 + text},
		{name: "data URL", recordings: []string{`"data:audio/wav;base64,` + encoded + `"`}, usage: receipt(``), want: 3000 + text},
		{name: "two recordings", recordings: []string{object, object}, usage: receipt(``), want: 6000 + text},
		// 32,768 tokens of context hold 2,621.44 seconds at 12.5 tokens per second.
		{name: "unknown duration", recordings: []string{`"https://example.com/speech.mp3"`}, usage: receipt(``), want: 87382 + text, reason: unknown},
		{name: "unknown duration with audio tokens", recordings: []string{`"https://example.com/speech.mp3"`}, usage: receipt(`,"prompt_tokens_details":{"audio_tokens":740,"cached_tokens":0}`), want: 1974 + 260*0.05 + 200*0.15, reason: unknown},
		{name: "unreadable recording", recordings: []string{object, `{"data":"%%%","format":"wav"}`}, usage: receipt(``), want: 87382 + text, reason: unknown},
		{name: "group", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60`), group: 2, want: 2 * (2000 + text)},
		{name: "free group", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60`), group: -1, want: 0},
		{name: "text only", usage: receipt(``), want: text},
		{name: "operator duration price", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60`), want: 60*50 + text,
			config: &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{UsdPerSecond: 0.0001}}},
		{name: "operator price per minute", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60`), want: 5000 + text,
			config: &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{InputUnit: "seconds", InputPriceUsd: 0.01, InputPriceQuantity: 60}}},
		{name: "operator text price", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60`), want: 2000 + 1000 + 200*2,
			config: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2}},
		// An operator who sells recordings by the token replaces the duration price.
		{name: "operator token price", recordings: []string{object}, usage: receipt(`,"prompt_audio_seconds":60,"prompt_tokens_details":{"audio_tokens":740,"text_tokens":260}`), want: 740*4 + 260*2 + 200*2,
			config: &model.ModelConfigLocal{Ratio: 2, CompletionRatio: 1, Audio: &model.AudioPricingLocal{PromptRatio: 2, CompletionRatio: 1}}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				group := max(tc.group, 0)
				if tc.group == 0 {
					group = 1
				}
				got := audioChatExchange{channel: channeltype.Mistral, path: "/v1/chat/completions", model: "voxtral-small-2507", group: group, stream: stream,
					request: durationChatRequest(stream, tc.recordings...), response: durationChatResponse(stream, tc.usage), config: tc.config}.relay(t)
				require.Nil(t, got.err)
				require.Equal(t, tc.want, got.charged)
				if tc.want == 0 {
					return
				}
				require.Equal(t, 1000, got.log.PromptTokens, "the log keeps the provider's count")
				require.Equal(t, 200, got.log.CompletionTokens)
				require.Equal(t, tc.reason, got.log.Metadata["billing_estimate_reason"])
				if strings.Contains(tc.usage, `"prompt_audio_seconds":60`) {
					require.Contains(t, got.body, `"prompt_audio_seconds":60`, "the client sees the provider's duration")
				} else if len(tc.recordings) > 0 {
					require.GreaterOrEqual(t, got.held, got.charged-text, "the reservation covers the recording")
				}
			})
		}
	}
}

// TestInterruptedChatPaysForItsRecording proves that a stream that ends before its
// receipt still pays for the recording that the provider has heard.
func TestInterruptedChatPaysForItsRecording(t *testing.T) {
	recording := `{"data":"` + base64.StdEncoding.EncodeToString(silentWAV(t, 90)) + `","format":"wav"}`
	got := audioChatExchange{channel: channeltype.Mistral, path: "/v1/chat/completions", model: "voxtral-small-2507", group: 1, stream: true,
		request: durationChatRequest(true, recording), response: `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"voxtral-small-2507","choices":[{"index":0,"delta":{"role":"assistant","content":"hello there"},"finish_reason":null}]}` + "\n\n"}.relay(t)
	require.GreaterOrEqual(t, got.charged, int64(3000), "90 seconds cost 3,000 quota")
	require.Equal(t, true, got.log.Metadata["billing_estimated"])
}
