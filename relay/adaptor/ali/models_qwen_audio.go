package ali

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// qwenAudioModels returns independently owned qwen audio defaults for ali.
// It takes no arguments and returns the complete family catalog.
// Source: https://help.aliyun.com/zh/model-studio/model-pricing
func qwenAudioModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		"qwen-audio-chat": {
			Ratio:                       0,
			CompletionRatio:             1,
			ContextLength:               8192,
			MaxOutputTokens:             2000,
			InputModalities:             []string{"text", "file"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Description:                 "Qwen-Audio Chat: legacy closed-weight audio chat model (free trial).",
		},
		"qwen-audio-turbo": {
			Ratio:                       0,
			CompletionRatio:             1,
			ContextLength:               8192,
			MaxOutputTokens:             2000,
			InputModalities:             []string{"text", "file"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Description:                 "Qwen-Audio Turbo: closed-weight audio-understanding model (currently free trial).",
		},
		"qwen-omni-turbo": {
			Ratio:                       nativeRate(0.4),
			CompletionRatio:             4,
			ContextLength:               32768,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text", "image", "file"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Description:                 "Qwen-Omni Turbo: closed-weight multimodal tier (text I/O rate billed here; audio billing is per-modality upstream).",
		},
		"qwen2-audio-instruct": {
			Ratio:                       0,
			CompletionRatio:             1,
			ContextLength:               8192,
			MaxOutputTokens:             2048,
			InputModalities:             []string{"text", "file"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			HuggingFaceID:               "Qwen/Qwen2-Audio-7B-Instruct",
			Description:                 "Qwen2-Audio Instruct: open-weight audio-understanding model (currently free trial).",
		},
		"qwen3-omni-flash": {
			Ratio:                       nativeRate(1.8),
			CompletionRatio:             6.9 / 1.8,
			Audio:                       &adaptor.AudioPricingConfig{PromptRatio: 15.8 / 1.8, CompletionRatio: 62.6 / 15.8},
			ContextLength:               262144,
			MaxOutputTokens:             16384,
			InputModalities:             []string{"text", "image", "file"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Description:                 "Qwen3-Omni Flash: closed-weight multimodal (text/image/audio/video) tier; audio input CNY 15.8 and audio output CNY 62.6 per 1M tokens.",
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
			Description:                 "Qwen3.5 Omni Plus: closed-weight multimodal model accepting text/image/audio/video inputs with text and audio outputs; 262K context. The text of a spoken reply is not billed, only its audio.",
		},
		"qwen3.5-omni-plus-realtime": {
			Ratio:                       nativeRate(10),
			CompletionRatio:             6,
			Audio:                       &adaptor.AudioPricingConfig{PromptRatio: 8, CompletionRatio: 300.0 / 80},
			ContextLength:               262144,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text", "image", "audio", "video"},
			OutputModalities:            []string{"text", "audio"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Description:                 "Qwen3.5 Omni Plus Realtime: closed-weight realtime multimodal model accepting text/image/audio/video inputs with text and audio outputs; 262K context; audio input CNY 80 and audio output CNY 300 per 1M tokens.",
		},
	}
}
