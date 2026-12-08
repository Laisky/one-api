package alibailian

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// qwenCoderModels returns independently owned qwen coder defaults for alibailian.
// It takes no arguments and returns the complete family catalog.
// Source: https://help.aliyun.com/zh/model-studio/model-pricing
// The legacy qwen-coder-plus and qwen-coder-turbo rows and their -latest
// aliases share CNY 3.5 / 7 and CNY 2 / 6 per million input/output tokens
// (https://web.archive.org/web/20260119052546/https://help.aliyun.com/zh/model-studio/model-pricing).
// Neither they nor qwen3-coder-next were ever tagged 上下文缓存 or listed for
// implicit cache, so cache hits bill as input:
// https://web.archive.org/web/20261006125822/https://help.aliyun.com/zh/model-studio/model-pricing
// https://web.archive.org/web/20260827135845/https://help.aliyun.com/zh/model-studio/context-cache
func qwenCoderModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		"qwen-coder-plus": {
			Ratio:                       nativeRate(3.5),
			CompletionRatio:             2,
			ContextLength:               131072,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			HuggingFaceID:               "Qwen/Qwen2.5-Coder-32B-Instruct",
			Description:                 "qwen-coder-plus on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen-coder-plus-latest": {
			Ratio:                       nativeRate(3.5),
			CompletionRatio:             2,
			ContextLength:               131072,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			HuggingFaceID:               "Qwen/Qwen2.5-Coder-32B-Instruct",
			Description:                 "Qwen Coder Plus (latest alias) on Bailian.",
		},
		"qwen-coder-turbo": {
			Ratio:                       nativeRate(2),
			CompletionRatio:             3,
			ContextLength:               131072,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			HuggingFaceID:               "Qwen/Qwen2.5-Coder-7B-Instruct",
			Description:                 "qwen-coder-turbo on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen-coder-turbo-latest": {
			Ratio:                       nativeRate(2),
			CompletionRatio:             3,
			ContextLength:               131072,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			HuggingFaceID:               "Qwen/Qwen2.5-Coder-7B-Instruct",
			Description:                 "Qwen Coder Turbo (latest alias) on Bailian.",
		},
		"qwen3-coder-30b-a3b-instruct": {
			Ratio:           nativeRate(1.5),
			CompletionRatio: 4,
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(2.25),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(3.75),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
			},
			Description: "qwen3-coder-30b-a3b-instruct on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen3-coder-480b-a35b-instruct": {
			Ratio:           nativeRate(6),
			CompletionRatio: 4,
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(9),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(15),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
			},
			Description: "qwen3-coder-480b-a35b-instruct on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen3-coder-flash": {
			Ratio:            nativeRate(1),
			CompletionRatio:  4,
			CachedInputRatio: nativeRate(0.2),
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(1.5),
				CachedInputRatio:    nativeRate(0.3),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(2.5),
					CachedInputRatio:    nativeRate(0.5),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
				{
					Ratio:               nativeRate(5),
					CachedInputRatio:    nativeRate(1),
					CompletionRatio:     5,
					InputTokenThreshold: 256001,
				},
			},
			ContextLength:               1000000,
			MaxOutputTokens:             65536,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			Description:                 "qwen3-coder-flash on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen3-coder-flash-2025-07-28": {
			Ratio:           nativeRate(1),
			CompletionRatio: 4,
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(1.5),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(2.5),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
				{
					Ratio:               nativeRate(5),
					CompletionRatio:     5,
					InputTokenThreshold: 256001,
				},
			},
			Description: "qwen3-coder-flash-2025-07-28 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen3-coder-next": {
			Ratio:           nativeRate(1),
			CompletionRatio: 4,
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(1.5),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(2.5),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
			},
			ContextLength:               262144,
			MaxOutputTokens:             65536,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			HuggingFaceID:               "Qwen/Qwen3-Coder-Next",
			Description:                 "qwen3-coder-next on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen3-coder-plus": {
			Ratio:            nativeRate(4),
			CompletionRatio:  4,
			CachedInputRatio: nativeRate(0.8),
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(6),
				CachedInputRatio:    nativeRate(1.2),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(10),
					CachedInputRatio:    nativeRate(2),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
				{
					Ratio:               nativeRate(20),
					CachedInputRatio:    nativeRate(4),
					CompletionRatio:     10,
					InputTokenThreshold: 256001,
				},
			},
			ContextLength:               1000000,
			MaxOutputTokens:             65536,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "bf16",
			Description:                 "qwen3-coder-plus on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen3-coder-plus-2025-07-22": {
			Ratio:           nativeRate(4),
			CompletionRatio: 4,
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(6),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(10),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
				{
					Ratio:               nativeRate(20),
					CompletionRatio:     10,
					InputTokenThreshold: 256001,
				},
			},
			Description: "qwen3-coder-plus-2025-07-22 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"qwen3-coder-plus-2025-09-23": {
			Ratio:           nativeRate(4),
			CompletionRatio: 4,
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(6),
				CompletionRatio:     4,
				InputTokenThreshold: 32001,
			},
				{
					Ratio:               nativeRate(10),
					CompletionRatio:     4,
					InputTokenThreshold: 128001,
				},
				{
					Ratio:               nativeRate(20),
					CompletionRatio:     10,
					InputTokenThreshold: 256001,
				},
			},
			Description: "qwen3-coder-plus-2025-09-23 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
	}
}
