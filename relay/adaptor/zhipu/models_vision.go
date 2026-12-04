package zhipu

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// flagshipVisionModels enumerates Zhipu's flagship multimodal vision-understanding models
// with tiered pricing. Sources:
//   - https://docs.bigmodel.cn/cn/guide/models/vlm/glm-5v-turbo
//   - https://docs.bigmodel.cn/cn/guide/models/vlm/autoglm-phone
//   - https://docs.bigmodel.cn/cn/guide/models/vlm/glm-4.6v
//   - https://docs.bigmodel.cn/cn/guide/models/free/glm-4.6v-flash
//   - https://docs.bigmodel.cn/cn/guide/models/free/glm-4v-flash
//
// Tier boundaries (re-verified 2026-11-18 on https://docs.bigmodel.cn/cn/guide/start/pricing):
// rows read 输入长度 [0, 32K) / ≥32K (or [32K, 128K), [32K, 64K)), so the long tier
// applies FROM 32K. K is undefined there; 32_000 is the smaller, never under-billing reading.
var flagshipVisionModels = map[string]adaptor.ModelConfig{
	// https://docs.bigmodel.cn/cn/guide/start/pricing
	// https://docs.z.ai/guides/llm/glm-5.4
	"glm-5.4": {
		Ratio: 8 * ratio.MilliTokensRmb, CompletionRatio: 28.0 / 8,
		CachedInputRatio: 2 * ratio.MilliTokensRmb,
		ContextLength:    1_000_000, MaxOutputTokens: 131_072,
		InputModalities: textImageVideoFileInput(), OutputModalities: textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode", "reasoning"},
		SupportedSamplingParameters: []string{"temperature", "top_p", "max_tokens", "stop", "reasoning_effort"},
		SupportedReasoningEfforts:   []string{"low", "high", "max"},
		Description:                 "GLM-5.4 on BigModel: 1M context, 128K output and always-on thinking. CNY 8 input, 2 cache hit and 28 output per million tokens; cache writes are currently promotional.",
	},
	// AutoGLM-Phone: vision-language AI phone assistant (free for a limited time).
	"autoglm-phone": {
		Ratio:                       0,
		CompletionRatio:             1,
		CachedInputRatio:            0,
		ContextLength:               20_000,
		MaxOutputTokens:             2_048,
		InputModalities:             textImageInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode"},
		SupportedSamplingParameters: chatSamplingParameters(),
		Description:                 "AutoGLM-Phone: vision-language AI phone assistant that understands screens and drives Android devices via ADB; 20K context, 2048 max output; free for a limited time.",
	},
	// Metadata audited 2026-10-12; see docs/zhipu-model-catalog.md.
	// GLM-5.3-Flash: launched 2026-08-26 with a two-week 50% launch promotion
	// (「5折限时两周」, promo ¥0.4/¥0.115/¥1.4 per 1M input/cached input/output).
	// The base rates below are the standard list prices — ¥0.8/¥0.23/¥2.8 — and
	// the promotion rides on top as a time window so billing reverts to list on
	// its own when the promotion lapses, instead of needing a manual edit.
	"glm-5.3-flash": {
		Ratio:                       0.8 * ratio.MilliTokensRmb,
		CompletionRatio:             2.8 / 0.8,
		CachedInputRatio:            0.23 * ratio.MilliTokensRmb,
		ContextLength:               1_000_000,
		MaxOutputTokens:             131_072,
		InputModalities:             textImageVideoFileInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode", "web_search", "reasoning"},
		SupportedSamplingParameters: []string{"temperature", "top_p", "max_tokens", "stop", "reasoning_effort"},
		SupportedReasoningEfforts:   []string{"low", "high", "max"},
		DefaultReasoningEffort:      "max",
		HuggingFaceID:               "zai-org/GLM-5.3-Flash",
		Description:                 "GLM-5.3-Flash: native multimodal Flash sibling of GLM-5.3 with 1M context and 128K max output; always-on thinking with reasoning_effort low/high/max (default max); list pricing ¥0.8/¥2.8 per 1M input/output, ¥0.23 cached-input, the historical 50% launch promotion expired after 2026-09-09 24:00 (UTC+8).",
		// The promotion ends at 24:00 on 2026-09-09 Asia/Shanghai. DateTo is
		// exclusive, so 2026-09-10 keeps the whole of 2026-09-09 discounted.
		// CompletionRatio is inherited (2.8/0.8 == 1.4/0.4 == 3.5) because the
		// promotion cuts every token class by the same 50%.
		TimeWindows: []adaptor.TimeWindow{{
			Name:     "glm-5.3-flash-launch-promo",
			TimeZone: "Asia/Shanghai",
			DateTo:   "2026-09-10",
			Ranges:   []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
			Overlay: adaptor.ModelConfig{
				Ratio:            0.4 * ratio.MilliTokensRmb,
				CachedInputRatio: 0.115 * ratio.MilliTokensRmb,
			},
		}},
	},
	// GLM-5V-Turbo: input [0,32K) ¥5/¥22, input [32K+) ¥7/¥26 (same as GLM-5-Turbo)
	"glm-5v-turbo": {
		Ratio:            5 * ratio.MilliTokensRmb,
		CompletionRatio:  22.0 / 5.0,
		CachedInputRatio: 1.2 * ratio.MilliTokensRmb,
		Tiers: []adaptor.ModelRatioTier{
			{Ratio: 7 * ratio.MilliTokensRmb, CompletionRatio: 26.0 / 7.0, CachedInputRatio: 1.8 * ratio.MilliTokensRmb, InputTokenThreshold: 32_000},
		},
		ContextLength:               200_000,
		MaxOutputTokens:             131_072,
		InputModalities:             textImageVideoFileInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           reasoningChatFeatures(),
		SupportedSamplingParameters: chatSamplingParameters(),
		HuggingFaceID:               "zai-org/GLM-5V-Turbo",
		Quantization:                "bf16",
		Description:                 "GLM-5V-Turbo: 744B MoE native multimodal agent (released 2026-04-01) for visual programming, GUI automation, and design-to-code; 200K context.",
	},
	// GLM-4.6V: input [0,32K) ¥1/¥3, input [32K,128K) ¥2/¥6
	"glm-4.6v": {
		Ratio:            1 * ratio.MilliTokensRmb,
		CompletionRatio:  3.0 / 1.0,
		CachedInputRatio: 0.2 * ratio.MilliTokensRmb,
		Tiers: []adaptor.ModelRatioTier{
			{Ratio: 2 * ratio.MilliTokensRmb, CompletionRatio: 6.0 / 2.0, CachedInputRatio: 0.4 * ratio.MilliTokensRmb, InputTokenThreshold: 32_000},
		},
		ContextLength:               131_072,
		MaxOutputTokens:             32_768,
		InputModalities:             textImageVideoFileInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           reasoningChatFeatures(),
		SupportedSamplingParameters: chatSamplingParameters(),
		Quantization:                "bf16",
		Description:                 "GLM-4.6V: 106B/12B-active vision-reasoning MoE with native multimodal tool calling.",
	},
	// GLM-4.6V-FlashX: input [0,32K) ¥0.15/¥1.5, input [32K,128K) ¥0.3/¥3
	"glm-4.6v-flashx": {
		Ratio:            0.15 * ratio.MilliTokensRmb,
		CompletionRatio:  1.5 / 0.15,
		CachedInputRatio: 0.03 * ratio.MilliTokensRmb,
		Tiers: []adaptor.ModelRatioTier{
			{Ratio: 0.3 * ratio.MilliTokensRmb, CompletionRatio: 3.0 / 0.3, CachedInputRatio: 0.03 * ratio.MilliTokensRmb, InputTokenThreshold: 32_000},
		},
		ContextLength:               131_072,
		MaxOutputTokens:             32_768,
		InputModalities:             textImageVideoFileInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           reasoningChatFeatures(),
		SupportedSamplingParameters: chatSamplingParameters(),
		Quantization:                "bf16",
		Description:                 "GLM-4.6V-FlashX: 9B lightweight vision-reasoning sibling of GLM-4.6V.",
	},
	// GLM-4.5V: input [0,32K) ¥2/¥6, input [32K,64K) ¥4/¥12
	"glm-4.5v": {
		Ratio:            2 * ratio.MilliTokensRmb,
		CompletionRatio:  6.0 / 2.0,
		CachedInputRatio: 0.4 * ratio.MilliTokensRmb,
		Tiers: []adaptor.ModelRatioTier{
			{Ratio: 4 * ratio.MilliTokensRmb, CompletionRatio: 12.0 / 4.0, CachedInputRatio: 0.8 * ratio.MilliTokensRmb, InputTokenThreshold: 32_000},
		},
		ContextLength:               65_536,
		MaxOutputTokens:             16_384,
		InputModalities:             textImageInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           reasoningChatFeatures(),
		SupportedSamplingParameters: chatSamplingParameters(),
		HuggingFaceID:               "zai-org/GLM-4.5V",
		Quantization:                "bf16",
		Description:                 "GLM-4.5V: open-weight visual reasoning model with 64K context.",
	},
	// GLM-4.6V-Flash (free)
	"glm-4.6v-flash": {
		Ratio:                       0,
		CompletionRatio:             1,
		CachedInputRatio:            0,
		ContextLength:               131_072,
		MaxOutputTokens:             32_768,
		InputModalities:             textImageVideoFileInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           reasoningChatFeatures(),
		SupportedSamplingParameters: chatSamplingParameters(),
		Quantization:                "bf16",
		Description:                 "GLM-4.6V-Flash: free vision-reasoning model with 128K context and toggleable thinking.",
	},
	// GLM-4V-Flash (free)
	"glm-4v-flash": {
		Ratio:                       0,
		CompletionRatio:             1,
		CachedInputRatio:            0,
		ContextLength:               16_384,
		MaxOutputTokens:             1_024,
		InputModalities:             textImageInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode"},
		SupportedSamplingParameters: chatSamplingParameters(),
		Description:                 "GLM-4V-Flash: free legacy image understanding model with multilingual support.",
	},
	// FlashX CNY pricing checked 2026-09-24; legal model checked 2026-11-16.
	// https://docs.bigmodel.cn/cn/guide/start/pricing
	// https://docs.bigmodel.cn/cn/guide/models/vlm/glm-5.3-flash
	// https://docs.bigmodel.cn/cn/guide/start/model-overview
	"glm-5.3-flashx": {
		Ratio: 2 * ratio.MilliTokensRmb, CompletionRatio: 3.5,
		CachedInputRatio: 0.57 * ratio.MilliTokensRmb,
		ContextLength:    1000000, MaxOutputTokens: 131072,
		InputModalities: textImageVideoFileInput(), OutputModalities: textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode", "reasoning", "web_search"},
		SupportedSamplingParameters: []string{"temperature", "top_p", "max_tokens", "stop", "reasoning_effort"},
		SupportedReasoningEfforts:   []string{"low", "high", "max"}, DefaultReasoningEffort: "max",
		Description: "GLM-5.3-FlashX on BigModel: 1M context, 128K output, always-on reasoning. CNY 2 input / 0.57 cached input / 7 output per million tokens; not Z.AI's USD tariff or Flash's expired launch promotion.",
	},
	"glm-5.3-flashx-legal": {
		Ratio: 2 * ratio.MilliTokensRmb, CompletionRatio: 3.5,
		CachedInputRatio: .57 * ratio.MilliTokensRmb,
		ContextLength:    1_000_000, MaxOutputTokens: 131_072,
		InputModalities: textImageVideoFileInput(), OutputModalities: textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode", "reasoning"},
		SupportedSamplingParameters: []string{"temperature", "top_p", "max_tokens", "stop", "reasoning_effort"},
		SupportedReasoningEfforts:   []string{"low", "high", "max"},
		DefaultReasoningEffort:      "max",
		Description:                 "GLM-5.3-FlashX-Legal on BigModel: legal-specialized FlashX with 1M context, 128K output and always-on reasoning. CNY 2 input, 0.57 cached input and 7 output per million tokens. Public API availability is separate from AutoClaw or Coding Plan entitlements; no proprietary legal-database tool integration is implied.",
	},
}

// multimodalModels enumerates older multimodal vision and voice models with flat per-token pricing.
var multimodalModels = map[string]adaptor.ModelConfig{
	"glm-4v-plus-0111": {
		Ratio:                       4 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8_192,
		MaxOutputTokens:             8_192,
		InputModalities:             textImageInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode"},
		SupportedSamplingParameters: chatSamplingParameters(),
		Description:                 "GLM-4V-Plus-0111: 2025-01-11 vision-understanding snapshot.",
	},
	"glm-4v-plus": {
		Ratio:                       4 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8_192,
		MaxOutputTokens:             1_024,
		InputModalities:             textImageInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           []string{"tools", "json_mode"},
		SupportedSamplingParameters: chatSamplingParameters(),
		Description:                 "GLM-4V-Plus: legacy vision-understanding model (predecessor of glm-4v-plus-0111).",
	},
	"glm-4v": {
		Ratio:                       50 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8_192,
		MaxOutputTokens:             1_024,
		InputModalities:             textImageInput(),
		OutputModalities:            textOutput(),
		SupportedFeatures:           []string{"tools"},
		SupportedSamplingParameters: chatSamplingParameters(),
		Description:                 "GLM-4V: original vision-understanding model with limited 2K context.",
	},
	"glm-4-voice": {
		Ratio:                       80 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8_192,
		InputModalities:             textInput(),
		OutputModalities:            textOutput(),
		SupportedSamplingParameters: chatSamplingParameters(),
		HuggingFaceID:               "THUDM/glm-4-voice-9b",
		Quantization:                "bf16",
		Description:                 "GLM-4-Voice: speech-capable model for real-time voice dialog (text relay billing).",
	},
}
