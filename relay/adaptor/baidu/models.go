package baidu

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// Shared metadata helpers for Baidu Qianfan / Wenxin (ERNIE) v1 chat and embedding
// models. The legacy v1 ERNIE family is closed-weight; values are reused across
// ModelRatios entries to keep the table compact and consistent.
var (
	// ernieTextInputs lists the input modalities for text-only ERNIE chat models.
	ernieTextInputs = []string{"text"}
	// ernieTextOutputs lists the output modalities for ERNIE chat completions.
	ernieTextOutputs = []string{"text"}

	// ernieChatFeatures advertises the capability set for ERNIE chat models that support
	// JSON responses on the Qianfan v1 endpoint. The gateway refuses tools there; the
	// Baidu V2 channel has them.
	ernieChatFeatures = []string{"json_mode"}
	// ernieSpeedFeatures lists the capability set for the Speed/Lite/Tiny/Character
	// tiers, which have no structured JSON mode in the public docs.
	ernieSpeedFeatures = []string{}

	// ernieSamplingParameters lists the OpenAI-compatible sampling parameters Baidu
	// Qianfan accepts for ERNIE chat models. Baidu also exposes top_k and
	// repetition penalties via penalty_score on Qianfan, captured here as
	// repetition_penalty for portability with other Chinese-cloud adaptors.
	ernieSamplingParameters = []string{
		"temperature",
		"top_p",
		"top_k",
		"frequency_penalty",
		"presence_penalty",
		"repetition_penalty",
		"stop",
		"seed",
		"max_tokens",
	}
)

// ModelRatios contains all supported models and their pricing/configuration metadata.
// Model list is derived from the keys of this map, eliminating redundancy.
//
// Endpoint lifecycle verified 2026-10-12:
// https://cloud.baidu.com/doc/qianfan/s/rmse4vxp8
// Historical pricing sources (verified 2026-05-18):
//   - https://cloud.baidu.com/doc/WENXINWORKSHOP/s/hlrk4akp7 (legacy ERNIE v1 inference pricing)
//   - https://cloud.baidu.com/doc/qianfan/s/wmh4sv6ya (Qianfan inference pricing, cross-checked)
//
// Capability metadata sources:
//   - https://cloud.baidu.com/doc/WENXINWORKSHOP/s/Nlks5zkzu (ERNIE legacy v1 model catalog)
//   - https://ai.baidu.com/ai-doc/AISTUDIO/Mmhslv9lf (per-model context/output limits)
//
// Notes:
//   - This adaptor only covers the legacy Wenxin Workshop v1 endpoints whose URL routes are
//     hard-coded in adaptor.go (ERNIE 4.0/3.5/Speed/Lite/Tiny/Bot, BLOOMZ, Embedding-V1, BGE,
//     tao-8k). Newer ERNIE 4.5 / 4.5 Turbo / X1 models use the OpenAI-compatible Qianfan v2
//     endpoint and are registered in the baiduv2 adaptor.
//   - All ERNIE legacy v1 chat models are closed-weight; HuggingFaceID and Quantization are intentionally empty.
//   - Embedding-V1 / bge-large-* / tao-8k are embedding/representation models; chat-only fields are omitted.
var ModelRatios = map[string]adaptor.ModelConfig{
	// ERNIE 4.0 Models
	"ERNIE-4.0-8K": {
		Ratio:                       12 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieChatFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE 4.0 8K: closed-weight flagship chat model on the Qianfan v1 API. Deprecated: retired 2026-06-30 (registered 2026-05-28), replacement ERNIE-4.5-Turbo-128K. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},

	// ERNIE 3.5 Models
	"ERNIE-3.5-8K": {
		Ratio:                       1.2 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieChatFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE 3.5 8K: closed-weight general-purpose chat model on the Qianfan v1 API. Deprecated: retired 2026-06-30 (registered 2026-05-28), replacement ERNIE-4.5-Turbo-128K. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"ERNIE-3.5-8K-0205": {
		Ratio:                       1.2 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieChatFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE 3.5 8K (2024-02-05 snapshot): pinned closed-weight chat model. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"ERNIE-3.5-8K-1222": {
		Ratio:                       1.2 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieChatFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE 3.5 8K (2023-12-22 snapshot): pinned closed-weight chat model. Deprecated: retired 2024-05-30 (registered 2024-05-08), replacement ERNIE-3.5-8K (itself now also retiring 2026-06-30). Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"ERNIE-Bot-8K": {
		Ratio:                       1.2 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieChatFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE-Bot 8K: legacy alias for the ERNIE 3.5 8K chat model. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"ERNIE-3.5-4K-0205": {
		Ratio:                       1.2 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               4096,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieChatFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE 3.5 4K (2024-02-05 snapshot): short-context closed-weight chat model. Deprecated: retired 2024-05-30 (registered 2024-05-08), replacement ERNIE-3.5-8K. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},

	// ERNIE Speed Models
	"ERNIE-Speed-8K": {
		Ratio:                       0.4 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieSpeedFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE Speed 8K: throughput-optimized closed-weight chat tier. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"ERNIE-Speed-128K": {
		Ratio:                       0.4 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               131072,
		MaxOutputTokens:             4096,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieSpeedFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE Speed 128K: long-context throughput-optimized closed-weight chat tier. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},

	// ERNIE Lite Models
	"ERNIE-Lite-8K-0922": {
		Ratio:                       0.8 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieSpeedFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE Lite 8K (2023-09-22 snapshot): cost-efficient closed-weight chat tier. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"ERNIE-Lite-8K-0308": {
		Ratio:                       0.8 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieSpeedFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE Lite 8K (2024-03-08 snapshot): cost-efficient closed-weight chat tier. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},

	// ERNIE Tiny Models
	"ERNIE-Tiny-8K": {
		Ratio:                       0.4 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               8192,
		MaxOutputTokens:             2048,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedFeatures:           ernieSpeedFeatures,
		SupportedSamplingParameters: ernieSamplingParameters,
		Description:                 "Baidu ERNIE Tiny 8K: ultra low-cost closed-weight chat tier. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},

	// Other Models
	"BLOOMZ-7B": {
		Ratio:                       0.4 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               2048,
		MaxOutputTokens:             1024,
		InputModalities:             ernieTextInputs,
		OutputModalities:            ernieTextOutputs,
		SupportedSamplingParameters: ernieSamplingParameters,
		HuggingFaceID:               "bigscience/bloomz-7b1",
		Quantization:                "fp16",
		Description:                 "BLOOMZ-7B: open-weight multilingual instruction-tuned model hosted on Qianfan. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},

	// Embedding Models
	"Embedding-V1": {
		Ratio:            0.2 * ratio.MilliTokensRmb,
		CompletionRatio:  1,
		ContextLength:    384,
		InputModalities:  ernieTextInputs,
		OutputModalities: ernieTextOutputs,
		Description:      "Baidu Embedding-V1: closed-weight text embedding model on the Qianfan v1 API. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"bge-large-zh": {
		Ratio:            0.2 * ratio.MilliTokensRmb,
		CompletionRatio:  1,
		ContextLength:    512,
		InputModalities:  ernieTextInputs,
		OutputModalities: ernieTextOutputs,
		HuggingFaceID:    "BAAI/bge-large-zh-v1.5",
		Quantization:     "fp16",
		Description:      "BAAI BGE Large ZH v1.5: open-weight Chinese text embedding model hosted on Qianfan. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
	"bge-large-en": {
		Ratio:            0.2 * ratio.MilliTokensRmb,
		CompletionRatio:  1,
		ContextLength:    512,
		InputModalities:  ernieTextInputs,
		OutputModalities: ernieTextOutputs,
		HuggingFaceID:    "BAAI/bge-large-en-v1.5",
		Quantization:     "fp16",
		Description:      "BAAI BGE Large EN v1.5: open-weight English text embedding model hosted on Qianfan. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},

	// TAO Models
	"tao-8k": {
		Ratio:            0.8 * ratio.MilliTokensRmb,
		CompletionRatio:  1,
		ContextLength:    8192,
		InputModalities:  ernieTextInputs,
		OutputModalities: ernieTextOutputs,
		Description:      "Baidu TAO 8K: closed-weight long-text embedding model on the Qianfan v1 API. Qianfan v1 endpoint retired on 2026-08-31. Historical configuration only; migrate to the separate Qianfan v2 adaptor and verify its model ID and tariff. Endpoint retirement does not imply that all corresponding models are retired on v2.",
	},
}

// BaiduToolingDefaults notes that Wenxin ModelBuilder documentation does not disclose per-tool billing publicly (retrieved 2026-05-18).
// Source: https://cloud.baidu.com/doc/WENXINWORKSHOP/s/hlrk4akp7
var BaiduToolingDefaults = adaptor.ChannelToolConfig{}
