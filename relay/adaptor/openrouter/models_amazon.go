package openrouter

import "github.com/Laisky/one-api/relay/adaptor"

// amazonModels returns independently owned amazon defaults for openrouter.
// It takes no arguments and keeps each model definition directly editable in its family.
// Source: https://openrouter.ai/api/v1/models
func amazonModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		"amazon/nova-2-lite-v1": {
			Ratio:                       nativeRate(0.33),
			CompletionRatio:             2.75 / 0.33,
			ContextLength:               1000000,
			MaxOutputTokens:             65535,
			InputModalities:             []string{"text", "image", "video", "file"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "reasoning"},
			SupportedSamplingParameters: []string{"include_reasoning", "max_tokens", "reasoning", "stop", "temperature", "tool_choice", "tools", "top_k", "top_p"},
			Description:                 "amazon/nova-2-lite-v1 on openrouter; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled. [Flat host token quote rechecked 2027-01-02.]",
		},
		"amazon/nova-lite-v1": {
			Ratio:                       nativeRate(0.06),
			CompletionRatio:             4,
			ContextLength:               300000,
			MaxOutputTokens:             5120,
			InputModalities:             []string{"text", "image"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools"},
			SupportedSamplingParameters: []string{"max_tokens", "stop", "temperature", "tools", "top_k", "top_p"},
			Description:                 "amazon/nova-lite-v1 on openrouter; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"amazon/nova-micro-v1": {
			Ratio:                       nativeRate(0.035),
			CompletionRatio:             4,
			ContextLength:               128000,
			MaxOutputTokens:             5120,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools"},
			SupportedSamplingParameters: []string{"max_tokens", "stop", "temperature", "tools", "top_k", "top_p"},
			Description:                 "amazon/nova-micro-v1 on openrouter; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"amazon/nova-premier-v1": {
			Ratio:                       nativeRate(2.5),
			CompletionRatio:             5,
			CachedInputRatio:            nativeRate(0.625),
			ContextLength:               1000000,
			MaxOutputTokens:             32000,
			InputModalities:             []string{"text", "image"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools"},
			SupportedSamplingParameters: []string{"max_tokens", "stop", "temperature", "tools", "top_k", "top_p"},
			Description:                 "amazon/nova-premier-v1 on openrouter; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"amazon/nova-pro-v1": {
			Ratio:                       nativeRate(0.8),
			CompletionRatio:             4,
			ContextLength:               300000,
			MaxOutputTokens:             5120,
			InputModalities:             []string{"text", "image"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools"},
			SupportedSamplingParameters: []string{"max_tokens", "stop", "temperature", "tools", "top_k", "top_p"},
			Description:                 "amazon/nova-pro-v1 on openrouter; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"amazon/ergo-1.0": {
			Ratio:                       nativeRate(1),
			CompletionRatio:             3 / 1,
			CachedInputRatio:            nativeRate(0.03),
			ContextLength:               1048576,
			MaxOutputTokens:             131072,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning", "logprobs"},
			SupportedSamplingParameters: []string{"frequency_penalty", "include_reasoning", "logit_bias", "logprobs", "max_tokens", "min_p", "parallel_tool_calls", "presence_penalty", "reasoning", "repetition_penalty", "response_format", "seed", "stop", "structured_outputs", "temperature", "tool_choice", "tools", "top_k", "top_logprobs", "top_p"},
			HuggingFaceID:               "Amazon-FMR/Ergo",
			Description:                 "amazon/ergo-1.0 on OpenRouter; published routing-default tariff and capabilities checked 2027-01-02. Provider routing and separately metered tools can change charges.",
		},
	}
}
