package baiduv2

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// deepseekModels returns independently owned deepseek defaults for baiduv2.
// It takes no arguments and returns the complete family catalog.
// Sources checked 2026-10-12 and 2026-11-16:
// https://cloud.baidu.com/doc/qianfan/s/rmh4stp0j
// https://cloud.baidu.com/doc/qianfan/s/wmh4sv6ya
func deepseekModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		"DeepSeek-V4-Pro-0813": {
			Ratio:            nativeRate(4.5),
			CompletionRatio:  3,
			CachedInputRatio: nativeRate(0.15),
			TimeWindows: []adaptor.TimeWindow{{
				Name:     "qianfan-holiday-peak",
				TimeZone: "Asia/Shanghai",
				Ranges: []adaptor.ClockRange{{
					Start: "08:00",
					End:   "22:00",
				},
				},
				DateFrom: "2026-09-24",
				DateTo:   "2026-10-08",
				Overlay: adaptor.ModelConfig{
					Ratio:            nativeRate(5.4),
					CompletionRatio:  3,
					CachedInputRatio: nativeRate(0.18),
				},
			},
				{
					Name:     "qianfan-holiday-offpeak",
					TimeZone: "Asia/Shanghai",
					Ranges: []adaptor.ClockRange{{
						Start: "22:00",
						End:   "08:00",
					},
					},
					DateFrom: "2026-09-24",
					DateTo:   "2026-10-08",
					Overlay: adaptor.ModelConfig{
						Ratio:            nativeRate(2.7),
						CompletionRatio:  3,
						CachedInputRatio: nativeRate(0.09),
					},
				},
				{
					Name:     "qianfan-peak",
					TimeZone: "Asia/Shanghai",
					Ranges: []adaptor.ClockRange{{
						Start: "08:00",
						End:   "22:00",
					},
					},
					Overlay: adaptor.ModelConfig{
						Ratio:            nativeRate(9),
						CompletionRatio:  3,
						CachedInputRatio: nativeRate(0.3),
					},
				},
			},
			Description: "DeepSeek-V4-Pro-0813 on baiduv2; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"DeepSeek-V4.1-Flash": {
			Ratio:            nativeRate(1),
			CompletionRatio:  4,
			CachedInputRatio: nativeRate(0.02),
			TimeWindows: []adaptor.TimeWindow{{
				Name:     "qianfan-holiday-peak",
				TimeZone: "Asia/Shanghai",
				Ranges: []adaptor.ClockRange{{
					Start: "08:00",
					End:   "22:00",
				},
				},
				DateFrom: "2026-09-24",
				DateTo:   "2026-10-08",
				Overlay: adaptor.ModelConfig{
					Ratio:            nativeRate(1.2),
					CompletionRatio:  4,
					CachedInputRatio: nativeRate(0.024),
				},
			},
				{
					Name:     "qianfan-holiday-offpeak",
					TimeZone: "Asia/Shanghai",
					Ranges: []adaptor.ClockRange{{
						Start: "22:00",
						End:   "08:00",
					},
					},
					DateFrom: "2026-09-24",
					DateTo:   "2026-10-08",
					Overlay: adaptor.ModelConfig{
						Ratio:            nativeRate(0.6),
						CompletionRatio:  4,
						CachedInputRatio: nativeRate(0.012),
					},
				},
				{
					Name:     "qianfan-peak",
					TimeZone: "Asia/Shanghai",
					Ranges: []adaptor.ClockRange{{
						Start: "08:00",
						End:   "22:00",
					},
					},
					Overlay: adaptor.ModelConfig{
						Ratio:            nativeRate(2),
						CompletionRatio:  4,
						CachedInputRatio: nativeRate(0.04),
					},
				},
			},
			Description: "DeepSeek-V4.1-Flash on baiduv2; official catalog snapshot 2026-09-24. Provider access and deployment configuration remain administrator-controlled.",
		},
		"deepseek-r1": {
			Ratio:                       nativeRate(4),
			CompletionRatio:             4,
			ContextLength:               65536,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "frequency_penalty", "presence_penalty", "stop", "seed", "max_tokens"},
			MaxReasoningTokens:          32768,
			Quantization:                "fp8",
			HuggingFaceID:               "deepseek-ai/DeepSeek-R1",
			Description:                 "DeepSeek R1 hosted on Baidu Qianfan v2: open-weight reasoning chat model (thinking mode). Deprecated: retired 2026-06-30 (registered 2026-05-26, R1-250528 build; earlier R1-250120 build retired 2026-04-28), replacements DeepSeek-V4-Pro/DeepSeek-V4-Flash/DeepSeek-V3.2.",
		},
		"deepseek-r1-distill-qwen-14b": {
			Ratio:                       nativeRate(3),
			CompletionRatio:             1,
			ContextLength:               32768,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "frequency_penalty", "presence_penalty", "stop", "seed", "max_tokens"},
			MaxReasoningTokens:          32768,
			Quantization:                "bf16",
			HuggingFaceID:               "deepseek-ai/DeepSeek-R1-Distill-Qwen-14B",
			Description:                 "DeepSeek R1 distilled into Qwen-14B, hosted on Baidu Qianfan v2. Deprecated: retired 2026-07-02 (registered 2026-06-11), replacements DeepSeek-V4-Pro/DeepSeek-V4-Flash.",
		},
		"deepseek-r1-distill-qwen-32b": {
			Ratio:                       nativeRate(4),
			CompletionRatio:             1,
			ContextLength:               32768,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "frequency_penalty", "presence_penalty", "stop", "seed", "max_tokens"},
			MaxReasoningTokens:          32768,
			Quantization:                "bf16",
			HuggingFaceID:               "deepseek-ai/DeepSeek-R1-Distill-Qwen-32B",
			Description:                 "DeepSeek R1 distilled into Qwen-32B, hosted on Baidu Qianfan v2. Deprecated: retired 2026-07-02 (registered 2026-06-11), replacements DeepSeek-V4-Pro/DeepSeek-V4-Flash.",
		},
		"deepseek-v3": {
			Ratio:                       nativeRate(2),
			CompletionRatio:             4,
			ContextLength:               65536,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "frequency_penalty", "presence_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "fp8",
			HuggingFaceID:               "deepseek-ai/DeepSeek-V3",
			Description:                 "DeepSeek V3 hosted on Baidu Qianfan v2: open-weight MoE chat model (non-thinking mode). Deprecated: retired 2026-06-30 (registered 2026-05-26), replacements DeepSeek-V4-Pro/DeepSeek-V4-Flash/DeepSeek-V3.2.",
		},
		"deepseek-v3.2": {
			Ratio:            nativeRate(2),
			CompletionRatio:  1.5,
			CachedInputRatio: nativeRate(0.4),
			// Qianfan published 输入Token数：[0,32k] at 2/0.4/3 and (32k,128k] at
			// 4/0.4/6 CNY per 1M (https://cloud.baidu.com/doc/qianfan/s/wmh4sv6ya,
			// archived 2026-06-11 through 2026-09-15). The surcharge starts above
			// 32k; k is normalized to 1000 like the sibling ERNIE tiers, which is
			// the smaller reading and therefore never under-bills.
			Tiers: []adaptor.ModelRatioTier{{
				Ratio:               nativeRate(4),
				CompletionRatio:     1.5,
				CachedInputRatio:    nativeRate(0.4),
				InputTokenThreshold: 32001,
			},
			},
			ContextLength:               131072,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "frequency_penalty", "presence_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "fp8",
			HuggingFaceID:               "deepseek-ai/DeepSeek-V3.2",
			Description:                 "DeepSeek V3.2 hosted on Baidu Qianfan v2: open-weight MoE chat model; recommended replacement for retiring DeepSeek-V3/DeepSeek-R1. 128K context with tiered pricing.",
		},
		"deepseek-v4-flash": {
			Ratio:                       nativeRate(1),
			CompletionRatio:             2,
			CachedInputRatio:            nativeRate(0.2),
			ContextLength:               131072,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "frequency_penalty", "presence_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "fp8",
			HuggingFaceID:               "deepseek-ai/DeepSeek-V4",
			Description:                 "DeepSeek V4 Flash hosted on Baidu Qianfan v2: open-weight cost-efficient chat model; replacement for retiring DeepSeek/ERNIE tiers.",
		},
		"deepseek-v4-pro": {
			Ratio:                       nativeRate(12),
			CompletionRatio:             2,
			CachedInputRatio:            nativeRate(1),
			ContextLength:               131072,
			MaxOutputTokens:             8192,
			InputModalities:             []string{"text"},
			OutputModalities:            []string{"text"},
			SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
			SupportedSamplingParameters: []string{"temperature", "top_p", "frequency_penalty", "presence_penalty", "stop", "seed", "max_tokens"},
			Quantization:                "fp8",
			HuggingFaceID:               "deepseek-ai/DeepSeek-V4",
			Description:                 "DeepSeek V4 Pro hosted on Baidu Qianfan v2: open-weight flagship chat model; primary replacement for many retiring ERNIE/DeepSeek models.",
		},
		"deepseek-v4.1-flash": {
			Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02),
			ContextLength: 1_000_000, MaxOutputTokens: 393_216,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			TimeWindows: []adaptor.TimeWindow{{
				Name: "qianfan-peak", TimeZone: "Asia/Shanghai",
				Ranges:  []adaptor.ClockRange{{Start: "08:00", End: "22:00"}},
				Overlay: adaptor.ModelConfig{Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04)},
			}},
			Description: "DeepSeek V4.1 Flash on Qianfan v2 using the published lowercase API ID. 1M context and 393216 total output tokens. CNY/M input/cache/output 2/0.04/8 at 08:00-22:00 Asia/Shanghai, otherwise 1/0.02/4. No inherited holiday promotion, direct-provider USD price or native tool policy applies.",
		},
		"deepseek-v4.1-flash-1017": {
			Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02),
			ContextLength: 1_000_000, MaxOutputTokens: 393_216,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			TimeWindows: []adaptor.TimeWindow{{
				Name: "qianfan-peak", TimeZone: "Asia/Shanghai",
				Ranges:  []adaptor.ClockRange{{Start: "08:00", End: "22:00"}},
				Overlay: adaptor.ModelConfig{Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04)},
			}},
			Description: "DeepSeek V4.1 Flash on Qianfan v2 using the published lowercase API ID. 1M context and 393216 total output tokens. CNY/M input/cache/output 2/0.04/8 at 08:00-22:00 Asia/Shanghai, otherwise 1/0.02/4. No inherited holiday promotion, direct-provider USD price or native tool policy applies.",
		},
		// https://cloud.baidu.com/doc/qianfan/s/rmh4stp0j
		// https://cloud.baidu.com/doc/qianfan/s/wmh4sv6ya
		"deepseek-v4.1-flash-1214": {
			Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02),
			ContextLength: 1_000_000, MaxOutputTokens: 393_216,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			TimeWindows: adaptor.ChinaWeekdayPeakWindows(
				adaptor.ModelConfig{Ratio: nativeRate(1), CompletionRatio: 4, CachedInputRatio: nativeRate(.02)},
				adaptor.ModelConfig{Ratio: nativeRate(2), CompletionRatio: 4, CachedInputRatio: nativeRate(.04)},
			),
			Description: "Qianfan v2 DeepSeek V4.1 Flash 1214, published lowercase API ID. CNY/M 1/0.02/4 off-peak, 2/0.04/8 weekdays 09–12 and 14–18 Shanghai except holidays. The 1017 and unversioned Qianfan schedules remain distinct. Text gateway transport; no claim of native image/effort forwarding.",
		},
		"deepseek-v4-pro-0813": {
			Ratio: nativeRate(4.5), CompletionRatio: 3, CachedInputRatio: nativeRate(.15),
			ContextLength: 1_000_000, MaxOutputTokens: 393_216,
			InputModalities: []string{"text"}, OutputModalities: []string{"text"},
			SupportedFeatures: []string{"reasoning"}, SupportedSamplingParameters: []string{"max_tokens", "max_completion_tokens"},
			TimeWindows: []adaptor.TimeWindow{{
				Name: "qianfan-peak", TimeZone: "Asia/Shanghai", Ranges: []adaptor.ClockRange{{Start: "08:00", End: "22:00"}},
				Overlay: adaptor.ModelConfig{Ratio: nativeRate(9), CompletionRatio: 3, CachedInputRatio: nativeRate(.3)},
			}},
			Description: "Qianfan v2 published lowercase DeepSeek V4 Pro 0813 snapshot, CNY/M 4.5/0.15/13.5 night and 9/0.3/27 08–22 Shanghai daily. Distinct from the unversioned V4 Pro model; legacy uppercase metadata retained.",
		},
	}
}
