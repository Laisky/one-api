package relay

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// TestAudioTokenPricesMatchPublishedTariffs settles one million tokens of each kind
// through the production catalogs and compares the charge with the price that the
// provider publishes for it. Parameter t reports failures. Sources:
// https://developers.openai.com/api/docs/pricing
// https://ai.google.dev/gemini-api/docs/pricing
// https://openrouter.ai/api/v1/models
// http://web.archive.org/web/20260430122056/https://openrouter.ai/openai/gpt-4o-audio-preview
// https://help.aliyun.com/zh/model-studio/model-pricing (CNY, Beijing)
func TestAudioTokenPricesMatchPublishedTariffs(t *testing.T) {
	const million = 1_000_000
	cny := 1 / float64(ratio.ExchangeRateRmb)
	for _, tc := range []struct {
		channel, api              int
		model                     string
		unit                      float64
		text, input, reply, voice float64
	}{
		{channeltype.OpenAI, apitype.OpenAI, "gpt-audio", 1, 2.5, 32, 10, 64},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-audio-1.5", 1, 2.5, 32, 10, 64},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-audio-mini", 1, 0.6, 10, 2.4, 20},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-4o-transcribe", 1, 2.5, 6, 10, 0},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-4o-transcribe-diarize", 1, 2.5, 6, 10, 0},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-4o-mini-transcribe", 1, 1.25, 3, 5, 0},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-4o-mini-tts", 1, 0.6, 0, 0, 12},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-4o-mini-tts-2025-12-15", 1, 0.6, 0, 0, 12},
		{channeltype.OpenAI, apitype.OpenAI, "gpt-4o-mini-tts-2025-03-20", 1, 0.6, 0, 0, 12},
		{channeltype.OpenRouter, apitype.OpenRouter, "openai/gpt-audio", 1, 2.5, 32, 10, 64},
		{channeltype.OpenRouter, apitype.OpenRouter, "openai/gpt-4o-audio-preview", 1, 2.5, 40, 10, 80},
		{channeltype.OpenRouter, apitype.OpenRouter, "openai/gpt-audio-mini", 1, 0.6, 0.6, 2.4, 2.4},
		{channeltype.Gemini, apitype.Gemini, "gemini-2.5-flash", 1, 0.3, 1, 2.5, 0},
		{channeltype.Gemini, apitype.Gemini, "gemini-2.5-flash-lite", 1, 0.1, 0.3, 0.4, 0},
		{channeltype.Gemini, apitype.Gemini, "gemini-3.1-flash-lite", 1, 0.25, 0.5, 1.5, 0},
		{channeltype.Gemini, apitype.Gemini, "gemini-3-flash-preview", 1, 0.5, 1, 3, 0},
		{channeltype.VertextAI, apitype.VertexAI, "gemini-2.5-flash", 1, 0.3, 1, 2.5, 0},
		{channeltype.VertextAI, apitype.VertexAI, "gemini-3.1-flash-lite", 1, 0.25, 0.5, 1.5, 0},
		{channeltype.Ali, apitype.Ali, "qwen3.5-omni-plus", cny, 7, 53, 40, 213},
		{channeltype.Ali, apitype.Ali, "qwen3.5-omni-plus-realtime", cny, 10, 80, 60, 300},
		{channeltype.Ali, apitype.Ali, "qwen3-omni-flash", cny, 1.8, 15.8, 6.9, 62.6},
		{channeltype.AliBailian, apitype.OpenAI, "qwen3-omni-flash", cny, 1.8, 15.8, 6.9, 62.6},
		{channeltype.AliBailian, apitype.OpenAI, "qwen3.5-omni-plus", cny, 7, 53, 40, 213},
	} {
		t.Run(channeltype.IdToName(tc.channel)+"/"+tc.model, func(t *testing.T) {
			provider := GetAdaptor(tc.api)
			provider.Init(&meta.Meta{ChannelType: tc.channel, ActualModelName: tc.model})
			// The tiered Google tariffs end at 200k tokens, so the receipt stays below.
			const tokens = million / 10
			charge := func(prompt, completion *relaymodel.Usage) float64 {
				usage := &relaymodel.Usage{}
				if prompt != nil {
					usage.PromptTokens, usage.PromptTokensDetails = prompt.PromptTokens, prompt.PromptTokensDetails
				}
				if completion != nil {
					usage.CompletionTokens, usage.CompletionTokensDetails = completion.CompletionTokens, completion.CompletionTokensDetails
				}
				usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				result := quota.Compute(quota.ComputeInput{
					Usage: usage, ModelName: tc.model, GroupRatio: 1, PricingAdaptor: provider,
					ModelRatio:  provider.GetModelRatio(tc.model),
					RequestTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
				})
				require.Empty(t, result.UpperBoundReason, "published prices are not assumptions")
				return float64(result.TotalQuota) / ratio.QuotaPerUsd * million / tokens / tc.unit
			}
			require.InDelta(t, tc.text, charge(&relaymodel.Usage{PromptTokens: tokens, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: tokens}}, nil), 0.001, "text input")
			if tc.input > 0 {
				require.InDelta(t, tc.input, charge(&relaymodel.Usage{PromptTokens: tokens, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{AudioTokens: tokens}}, nil), 0.001, "audio input")
			}
			if tc.reply > 0 {
				require.InDelta(t, tc.reply, charge(nil, &relaymodel.Usage{CompletionTokens: tokens, CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{TextTokens: tokens}}), 0.001, "text output")
			}
			if tc.voice > 0 {
				require.InDelta(t, tc.voice, charge(nil, &relaymodel.Usage{CompletionTokens: tokens, CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{AudioTokens: tokens}}), 0.001, "audio output")
			}
		})
	}
}
