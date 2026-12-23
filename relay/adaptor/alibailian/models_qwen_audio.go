package alibailian

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// qwenAudioModels returns independently owned qwen audio defaults for alibailian.
// It takes no arguments and returns the complete family catalog.
// Source: https://help.aliyun.com/zh/model-studio/model-pricing
// qwen-omni-turbo and qwen3-omni-flash were never tagged 上下文缓存 nor listed
// for implicit cache, so cache hits bill as input:
// https://web.archive.org/web/20261006125822/https://help.aliyun.com/zh/model-studio/model-pricing
// https://web.archive.org/web/20260827135845/https://help.aliyun.com/zh/model-studio/context-cache
func qwenAudioModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		"qwen-omni-turbo": {
			Ratio:                       nativeRate(0.4),
			CompletionRatio:             4,
			ContextLength:               32768,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text", "image"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			Description:                 "Qwen-Omni Turbo on Bailian: closed-weight multimodal tier (text I/O rate billed here).",
		},
		"qwen3-omni-flash": {
			Ratio:                       nativeRate(1.8),
			CompletionRatio:             6.9 / 1.8,
			Audio:                       &adaptor.AudioPricingConfig{PromptRatio: 15.8 / 1.8, CompletionRatio: 62.6 / 15.8},
			ContextLength:               262144,
			MaxOutputTokens:             16384,
			InputModalities:             []string{"text", "image"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			Description:                 "Qwen3-Omni Flash on Bailian: closed-weight multimodal tier; audio input CNY 15.8 and audio output CNY 62.6 per 1M tokens.",
		},
		"qwen3.5-omni-plus": {
			Ratio:                       nativeRate(7),
			CompletionRatio:             40.0 / 7.0,
			Audio:                       &adaptor.AudioPricingConfig{PromptRatio: 53.0 / 7, CompletionRatio: 213.0 / 53, SpokenReplyTextFree: true},
			ContextLength:               262144,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text", "image", "audio", "video"},
			OutputModalities:            []string{"text", "audio"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Description:                 "Qwen3.5 Omni Plus on Bailian: closed-weight multimodal model accepting text/image/audio/video inputs with text and audio outputs; 262K context. The text of a spoken reply is not billed, only its audio.",
		}}
}
