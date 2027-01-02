package alibailian

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// deepseekModels returns independently owned deepseek defaults for alibailian.
// It takes no arguments and returns the complete family catalog.
// Source: https://help.aliyun.com/zh/model-studio/model-pricing
// Additional model and cache sources checked 2026-11-16:
// https://help.aliyun.com/zh/model-studio/context-cache
// https://help.aliyun.com/zh/model-studio/qwen-api-via-openai-chat-completions
// Cache rule (checked 2026-12-08): the price list defers cache support to the
// context-cache page, which listed deepseek-r1, deepseek-v3, deepseek-v3.2 and
// deepseek-v4-flash for implicit cache at 20% of input before their 2026-10-10
// retirement; deepseek-v4-pro's hit price is console-only, so its hits bill as
// input (never under-bill). Sources:
// https://web.archive.org/web/20261006125822/https://help.aliyun.com/zh/model-studio/model-pricing
// https://web.archive.org/web/20260827135845/https://help.aliyun.com/zh/model-studio/context-cache
func deepseekModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		// https://help.aliyun.com/zh/model-studio/deepseek-v4-1-flash-by-vanchin
		"vanchin/deepseek-v4.1-flash-1214": {
			Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04),
			ContextLength: 1_048_576, MaxOutputTokens: 393_216,
			InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			Description:                 "Vanchin supplier deployment in Beijing, flat CNY 2 input, 0.04 cache hit, 8 output per million tokens. No native web search or direct DeepSeek peak/off-peak schedule.",
		},
		// https://help.aliyun.com/zh/model-studio/deepseek-v4-1-flash-by-vanchin
		"vanchin/deepseek-v4.1-flash-1017": {
			Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04),
			ContextLength: 1_048_576, MaxOutputTokens: 393_216,
			InputModalities: []string{"text", "image"}, OutputModalities: []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			Description:                 "Vanchin supplier deployment in Beijing, flat CNY 2 input, 0.04 cache hit, 8 output per million tokens. No native web search or direct DeepSeek peak/off-peak schedule.",
		},
		"deepseek-r1": {
			Ratio:                       nativeRate(4),
			CompletionRatio:             4,
			CachedInputRatio:            nativeRate(0.8),
			ContextLength:               65536,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			MaxReasoningTokens:          32768,
			Quantization:                "fp8",
			HuggingFaceID:               "deepseek-ai/DeepSeek-R1",
			Description:                 "deepseek-r1 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-r1-0528": {
			Ratio:           nativeRate(4),
			CompletionRatio: 4,
			Description:     "deepseek-r1-0528 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-r1-distill-qwen-1.5b": {
			Ratio:           0,
			CompletionRatio: 1,
			Description:     "deepseek-r1-distill-qwen-1.5b on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-r1-distill-qwen-14b": {
			Ratio:           nativeRate(1),
			CompletionRatio: 3,
			Description:     "deepseek-r1-distill-qwen-14b on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-r1-distill-qwen-32b": {
			Ratio:           nativeRate(2),
			CompletionRatio: 3,
			Description:     "deepseek-r1-distill-qwen-32b on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-r1-distill-qwen-7b": {
			Ratio:           nativeRate(0.5),
			CompletionRatio: 2,
			Description:     "deepseek-r1-distill-qwen-7b on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-v3": {
			Ratio:                       nativeRate(2),
			CompletionRatio:             4,
			CachedInputRatio:            nativeRate(0.4),
			ContextLength:               65536,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "top_k", "frequency_penalty", "presence_penalty", "repetition_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "fp8",
			HuggingFaceID:               "deepseek-ai/DeepSeek-V3",
			Description:                 "deepseek-v3 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-v3.1": {
			Ratio:           nativeRate(4),
			CompletionRatio: 3,
			Description:     "deepseek-v3.1 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-v3.2": {
			Ratio:            nativeRate(2),
			CompletionRatio:  1.5,
			CachedInputRatio: nativeRate(0.4),
			Description:      "deepseek-v3.2 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-v3.2-exp": {
			Ratio:           nativeRate(2),
			CompletionRatio: 1.5,
			Description:     "deepseek-v3.2-exp on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-v4-flash": {
			Ratio:            nativeRate(1),
			CompletionRatio:  2,
			CachedInputRatio: nativeRate(0.2),
			Description:      "deepseek-v4-flash on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-v4-flash-0731": {
			Ratio:           nativeRate(1.5),
			CompletionRatio: 3,
			TimeWindows: []adaptor.TimeWindow{{
				Name:     "beijing-peak",
				TimeZone: "Asia/Shanghai",
				Ranges: []adaptor.ClockRange{{
					Start: "08:00",
					End:   "22:00",
				},
				},
				Overlay: adaptor.ModelConfig{
					Ratio:           nativeRate(3),
					CompletionRatio: 3,
				},
			},
			},
			Description: "deepseek-v4-flash-0731 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		// Alibaba lists deepseek-v4-pro for implicit cache but states its hit
		// price is NOT the usual 20% of input and publishes it only in the
		// console (https://help.aliyun.com/zh/model-studio/context-cache, checked
		// 2026-11-24). An unpublished rate cannot be confirmed, so cache hits
		// bill as input (never under-bill); configure the console rate as a
		// channel override.
		"deepseek-v4-pro": {
			Ratio:           nativeRate(12),
			CompletionRatio: 2,
			Description:     "deepseek-v4-pro on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-v4-pro-0813": {
			Ratio:           nativeRate(4.5),
			CompletionRatio: 3,
			TimeWindows: []adaptor.TimeWindow{{
				Name:     "beijing-peak",
				TimeZone: "Asia/Shanghai",
				Ranges: []adaptor.ClockRange{{
					Start: "08:00",
					End:   "22:00",
				},
				},
				Overlay: adaptor.ModelConfig{
					Ratio:           nativeRate(9),
					CompletionRatio: 3,
				},
			},
			},
			Description: "deepseek-v4-pro-0813 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		// https://help.aliyun.com/en/model-studio/deepseek-v4-1-flash
		"deepseek-v4.1-flash": {
			Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02),
			ContextLength: 1_000_000, MaxOutputTokens: 393_216,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			TimeWindows: adaptor.ChinaWeekdayPeakWindows(
				adaptor.ModelConfig{Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02)},
				adaptor.ModelConfig{Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04)},
			),
			Description: "DeepSeek V4.1 Flash alias currently serves 1214. Alibaba Beijing/global CNY/M input/cache/output 1/0.02/4 off-peak, 2/0.04/8 weekday peak 09–12 and 14–18 Shanghai, holidays and weekends off-peak. Singapore international tariff differs; operator overrides remain authoritative. The gateway qualifies the OpenAI-compatible text route; upstream image and other wire controls are not implied.",
		},
		"deepseek-v4.1-flash-1017": {
			Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02),
			ContextLength: 1_000_000, MaxOutputTokens: 393_216,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			TimeWindows: adaptor.ChinaWeekdayPeakWindows(
				adaptor.ModelConfig{Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02)},
				adaptor.ModelConfig{Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04)},
			),
			Description: "DeepSeek V4.1 Flash 1017 historical callable snapshot. Alibaba Beijing/global CNY/M input/cache/output 1/0.02/4 off-peak, 2/0.04/8 weekday peak 09–12 and 14–18 Shanghai, holidays and weekends off-peak. Singapore international tariff differs; operator overrides remain authoritative. The gateway qualifies the OpenAI-compatible text route; upstream image and other wire controls are not implied.",
		},
		"deepseek-v4.1-flash-1214": {
			Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02),
			ContextLength: 1_000_000, MaxOutputTokens: 393_216,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			TimeWindows: adaptor.ChinaWeekdayPeakWindows(
				adaptor.ModelConfig{Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02)},
				adaptor.ModelConfig{Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04)},
			),
			Description: "DeepSeek V4.1 Flash 1214 December callable snapshot. Alibaba Beijing/global CNY/M input/cache/output 1/0.02/4 off-peak, 2/0.04/8 weekday peak 09–12 and 14–18 Shanghai, holidays and weekends off-peak. Singapore international tariff differs; operator overrides remain authoritative. The gateway qualifies the OpenAI-compatible text route; upstream image and other wire controls are not implied.",
		},
		"siliconflow/deepseek-r1-0528": {
			Ratio:           nativeRate(4),
			CompletionRatio: 4,
			Description:     "siliconflow/deepseek-r1-0528 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"siliconflow/deepseek-v3-0324": {
			Ratio:           nativeRate(2),
			CompletionRatio: 4,
			Description:     "siliconflow/deepseek-v3-0324 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"siliconflow/deepseek-v3.1-terminus": {
			Ratio:           nativeRate(4),
			CompletionRatio: 3,
			Description:     "siliconflow/deepseek-v3.1-terminus on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"siliconflow/deepseek-v3.2": {
			Ratio:           nativeRate(2),
			CompletionRatio: 1.5,
			Description:     "siliconflow/deepseek-v3.2 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"vanchin/deepseek-r1": {
			Ratio:           nativeRate(4),
			CompletionRatio: 4,
			Description:     "vanchin/deepseek-r1 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"vanchin/deepseek-v3": {
			Ratio:           nativeRate(2),
			CompletionRatio: 4,
			Description:     "vanchin/deepseek-v3 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"vanchin/deepseek-v3.1-terminus": {
			Ratio:           nativeRate(4),
			CompletionRatio: 3,
			Description:     "vanchin/deepseek-v3.1-terminus on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"vanchin/deepseek-v3.2-think": {
			Ratio:           nativeRate(2),
			CompletionRatio: 1.5,
			Description:     "vanchin/deepseek-v3.2-think on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"vanchin/deepseek-v4-pro": {
			Ratio:           nativeRate(12),
			CompletionRatio: 2,
			Description:     "vanchin/deepseek-v4-pro on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"vanchin/deepseek-v4-pro-0813": {
			Ratio:           nativeRate(9),
			CompletionRatio: 3,
			Description:     "vanchin/deepseek-v4-pro-0813 on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"vanchin/deepseek-v4.1-flash": {
			Ratio:           nativeRate(2),
			CompletionRatio: 4,
			Description:     "vanchin/deepseek-v4.1-flash on alibailian; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
	}
}
