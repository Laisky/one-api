package stepfun

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// StepFun (阶跃星辰) hosts the Step-1 / Step-2 / Step-3 chat model families.
// Reference docs:
//   - https://platform.stepfun.com/docs (model overview)
//   - https://platform.stepfun.com/docs/zh/guides/pricing/details.md (rates, verified 2026-06-13)
//
// Most Step-* SKUs are closed-weight; HuggingFaceID and Quantization stay empty.
// Exception: step-3.5-flash is open-weight (Apache 2.0, stepfun-ai/Step-3.5-Flash).
// step-1v-* and step-1o-* are vision-capable; step-1x-medium is an image
// generation SKU billed per image (kept out of this token-pricing map).
// step-3 / step-r1-v-mini are reasoning-capable models.

// stepfunTextInputs is the input modality set for text-only Step-* models.
var stepfunTextInputs = []string{"text"}

// stepfunVisionInputs is the modality set for vision-capable Step-1V / 1O / 3 models.
var stepfunVisionInputs = []string{"text", "image"}

// stepfunVideoVisionInputs is the modality set for Step models that natively
// support image and video understanding (e.g. step-3.7-flash).
var stepfunVideoVisionInputs = []string{"text", "image", "video"}

// stepfunTextOutputs is the text-only output modality used by Step models.
var stepfunTextOutputs = []string{"text"}

// stepfunChatFeatures captures tool / JSON capabilities offered by the
// OpenAI-compatible StepFun chat API.
var stepfunChatFeatures = []string{"tools", "json_mode"}

// stepfunReasoningFeatures adds reasoning to the chat feature set for Step-3
// and Step-R1 series.
var stepfunReasoningFeatures = []string{"tools", "json_mode", "reasoning"}

// stepfunSamplingParams lists sampling parameters accepted by StepFun chat
// completion endpoints.
var stepfunSamplingParams = []string{
	"temperature",
	"top_p",
	"max_tokens",
	"stop",
	"frequency_penalty",
	"presence_penalty",
	"seed",
}

// ModelRatios contains all supported models and their pricing ratios.
// Model list is derived from the keys of this map, eliminating redundancy.
// Based on StepFun pricing: https://platform.stepfun.com/docs/zh/guides/pricing/details.md
//
// Prompt cache: StepFun reports cache-hit tokens via a TOP-LEVEL usage.cached_tokens
// field (promoted into prompt_tokens_details.cached_tokens by the shared
// openai_compatible handler). Cache-hit input is billed at 20% of the input price
// and is only supported on a subset of models (step-3.x-flash and
// step-1o-turbo-vision); other models are left without a CachedInputRatio per
// https://platform.stepfun.com/docs/zh/guides/developer/prompt-cache.
var ModelRatios = map[string]adaptor.ModelConfig{
	// https://platform.stepfun.com/docs/zh/guides/models/deepseek-v4-1-flash
	// https://platform.stepfun.com/docs/zh/guides/pricing/details
	"deepseek-v4.1-flash": {
		Ratio: ratio.MilliTokensRmb, CompletionRatio: 4, CachedInputRatio: .02 * ratio.MilliTokensRmb,
		ContextLength: 1_048_576, MaxOutputTokens: 393_216,
		InputModalities: []string{"text", "image"}, OutputModalities: stepfunTextOutputs,
		SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
		SupportedSamplingParameters: []string{"max_tokens"},
		TimeWindows: adaptor.ChinaWeekdayPeakWindows(
			adaptor.ModelConfig{Ratio: ratio.MilliTokensRmb, CompletionRatio: 4, CachedInputRatio: .02 * ratio.MilliTokensRmb},
			adaptor.ModelConfig{Ratio: 2 * ratio.MilliTokensRmb, CompletionRatio: 4, CachedInputRatio: .04 * ratio.MilliTokensRmb},
		),
		Description: "StepFun-hosted DeepSeek V4.1 Flash. CNY/M 1/0.02/4 off-peak; 2/0.04/8 weekday peaks excluding China public holidays. Compatible text/image chat; upstream video is Responses-only and effort controls require separate wire qualification.",
	},
	// Step-2 family (current generation).
	"step-2-mini": {
		Ratio:                       1.0 * ratio.MilliTokensRmb,
		CompletionRatio:             2.0 / 1.0,
		ContextLength:               32768,
		MaxOutputTokens:             8192,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-2 Mini cost-optimized chat model. Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},
	"step-2-16k": {
		Ratio:                       38.0 * ratio.MilliTokensRmb,
		CompletionRatio:             120.0 / 38.0,
		ContextLength:               16384,
		MaxOutputTokens:             8192,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-2 second-generation closed-weight chat model with 16k context. Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},

	// Step-3 reasoning family. StepFun retired step-3 on 2026-07-08
	// (https://platform.stepfun.com/docs/zh/guides/models/deprecations, fetched
	// 2026-11-18; recommended replacement step-3.7-flash). The ID stays for
	// channels that still name it, priced at the last tariff StepFun published
	// for it (pricing page Wayback snapshot 2026-03-16), so a stale route can
	// never bill below it: input <=4k and output <=4k ¥1.5 in / ¥0.3 cache hit /
	// ¥4 out; input <=4k and output >4k ¥1.5 / ¥0.3 / ¥8; 4k < input <=64k
	// ¥4 / ¥0.8 / ¥10 per 1M tokens. "4k" is read as 4,000 (thresholds 4,001),
	// so the ambiguous 4,001-4,096 band bills the higher tier, never the lower.
	"step-3": {
		Ratio:                       1.5 * ratio.MilliTokensRmb,
		CompletionRatio:             4.0 / 1.5,
		CachedInputRatio:            0.3 * ratio.MilliTokensRmb,
		ContextLength:               65536,
		MaxOutputTokens:             8192,
		InputModalities:             stepfunVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunReasoningFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Tiers: []adaptor.ModelRatioTier{
			{
				Ratio:                1.5 * ratio.MilliTokensRmb,
				CompletionRatio:      8.0 / 1.5,
				CachedInputRatio:     0.3 * ratio.MilliTokensRmb,
				OutputTokenThreshold: 4001,
			},
			{
				Ratio:               4.0 * ratio.MilliTokensRmb,
				CompletionRatio:     10.0 / 4.0,
				CachedInputRatio:    0.8 * ratio.MilliTokensRmb,
				InputTokenThreshold: 4001,
			},
		},
		Description: "Deprecated: StepFun Step-3 multimodal reasoning model, officially retired 2026-07-08; migrate to step-3.7-flash. Kept for configured channels at its last published tiered tariff (input <=4k: ¥1.5 in / ¥0.3 cache hit / ¥4 out, ¥8 out above 4k output; 4k-64k input: ¥4 / ¥0.8 / ¥10 per 1M tokens).",
	},
	"step-3.5-flash": {
		Ratio:            0.7 * ratio.MilliTokensRmb,
		CachedInputRatio: 0.2 * 0.7 * ratio.MilliTokensRmb, // Prompt Cache: cached input billed at 20% of input price.
		CompletionRatio:  2.1 / 0.7,
		// Note: corrected context length 65536→262144 per official docs 2026-06-13
		ContextLength:               262144,
		MaxOutputTokens:             8192,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunReasoningFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		// StepFun docs (platform.stepfun.ai/docs/llm/reasoning) document
		// reasoning_effort low/medium/high on the Step-3.5-Flash family with
		// model-default "medium". No tunable thinking_budget is published.
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		DefaultReasoningEffort:    "medium",
		HuggingFaceID:             "stepfun-ai/Step-3.5-Flash",
		Description:               "StepFun Step-3.5 Flash low-latency reasoning model (open-weight, Apache 2.0).",
	},
	"step-3.5-flash-2603": {
		Ratio:                       0.7 * ratio.MilliTokensRmb,
		CachedInputRatio:            0.2 * 0.7 * ratio.MilliTokensRmb, // Prompt Cache: cached input billed at 20% of input price.
		CompletionRatio:             2.1 / 0.7,
		ContextLength:               262144,
		MaxOutputTokens:             8192,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunReasoningFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		// Agent-optimized variant of step-3.5-flash: only low/high
		// reasoning_effort is documented (no medium, no stated default).
		SupportedReasoningEfforts: []string{"low", "high"},
		Description:               "StepFun Step-3.5 Flash (2603) Agent-optimized variant: same pricing as step-3.5-flash, tuned for higher token efficiency and faster inference in Agent/Coding workflows; supports reasoning_effort low/high only.",
	},
	"step-3.7-flash": {
		Ratio:                       1.35 * ratio.MilliTokensRmb,
		CompletionRatio:             8.1 / 1.35,                  // ¥8.1/1M output
		CachedInputRatio:            0.27 * ratio.MilliTokensRmb, // ¥0.27/1M cached input
		ContextLength:               262144,
		MaxOutputTokens:             262144,
		InputModalities:             stepfunVideoVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunReasoningFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-3.7 Flash multimodal reasoning model (released 2026-05-29); 198B sparse MoE with 1.8B vision encoder; text+image+video input; selectable reasoning levels low/medium/high; 256K context and output.",
	},
	"step-r1-v-mini": {
		Ratio:                       2.5 * ratio.MilliTokensRmb,
		CompletionRatio:             8.0 / 2.5,
		ContextLength:               32768,
		MaxOutputTokens:             8192,
		InputModalities:             stepfunVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunReasoningFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-R1-V Mini vision-capable reasoning model. (absent from current official listings; likely deprecated)",
	},

	// Step-1 family (legacy general-purpose chat). step-1-128k / -256k are no
	// longer on the official pricing page but retained for channel compatibility
	// using historical rates (¥4/¥20 and ¥8/¥40 per 1M tokens).
	"step-1-8k": {
		Ratio:                       5.0 * ratio.MilliTokensRmb,
		CompletionRatio:             20.0 / 5.0,
		ContextLength:               8192,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1 closed-weight chat model with 8k context. Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},
	"step-1-32k": {
		Ratio:                       15.0 * ratio.MilliTokensRmb,
		CompletionRatio:             70.0 / 15.0,
		ContextLength:               32768,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1 closed-weight chat model with 32k context. Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},
	"step-1-128k": {
		Ratio:                       40.0 * ratio.MilliTokensRmb,
		CompletionRatio:             200.0 / 40.0,
		ContextLength:               131072,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1 long-context closed-weight chat model with 128k context (legacy estimated pricing).",
	},
	"step-1-256k": {
		Ratio:                       95.0 * ratio.MilliTokensRmb,
		CompletionRatio:             300.0 / 95.0,
		ContextLength:               262144,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1 long-context closed-weight chat model with 256k context (legacy estimated pricing).",
	},
	"step-1-flash": {
		Ratio:                       0.5 * ratio.MilliTokensRmb,
		CompletionRatio:             1.5 / 0.5,
		ContextLength:               8192,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunTextInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1 Flash low-latency closed-weight chat model (legacy estimated pricing).",
	},

	// Step-1V / Step-1O vision-capable chat.
	"step-1v-8k": {
		Ratio:                       5.0 * ratio.MilliTokensRmb,
		CompletionRatio:             20.0 / 5.0,
		ContextLength:               8192,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1V vision-capable chat model with 8k context. Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},
	"step-1v-32k": {
		Ratio:                       15.0 * ratio.MilliTokensRmb,
		CompletionRatio:             70.0 / 15.0,
		ContextLength:               32768,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1V vision-capable chat model with 32k context. Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},
	"step-1o-turbo-vision": {
		Ratio:                       2.5 * ratio.MilliTokensRmb,
		CachedInputRatio:            0.2 * 2.5 * ratio.MilliTokensRmb, // Prompt Cache: cached input billed at 20% of input price.
		CompletionRatio:             8.0 / 2.5,
		ContextLength:               32768,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1O Turbo vision-capable low-latency multimodal chat model.",
	},
	"step-1o-vision-32k": {
		Ratio:                       15.0 * ratio.MilliTokensRmb,
		CompletionRatio:             70.0 / 15.0,
		ContextLength:               32768,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1O vision-capable chat model with 32k context. Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},

	// step-1x-medium retained as a multimodal chat SKU (image generation
	// per-image pricing is handled outside the token rate sheet).
	"step-1x-medium": {
		Ratio:                       2.0 * ratio.MilliTokensRmb,
		CompletionRatio:             1,
		ContextLength:               16384,
		MaxOutputTokens:             4096,
		InputModalities:             stepfunVisionInputs,
		OutputModalities:            stepfunTextOutputs,
		SupportedFeatures:           stepfunChatFeatures,
		SupportedSamplingParameters: stepfunSamplingParams,
		Description:                 "StepFun Step-1X mid-tier multimodal chat model (legacy estimated pricing; image generation billed per image). Officially retired 2026-07-08; migrate to step-3.7-flash (or step-1o-turbo-vision for vision / step-2x-large for image-gen).",
	},
	// Step 5 GA uses its own public rate; the preview keeps its account-dependent cache tariff.
	// https://platform.stepfun.com/docs/zh/guides/models/step-5
	// https://platform.stepfun.com/docs/zh/guides/pricing/details
	"step-5": {
		Ratio: 7 * ratio.MilliTokensRmb, CompletionRatio: 20.0 / 7,
		CachedInputRatio: 0.70 * ratio.MilliTokensRmb,
		ContextLength:    1_000_000, MaxOutputTokens: 64_000,
		InputModalities: []string{"text", "image", "video"}, OutputModalities: []string{"text"},
		SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
		SupportedSamplingParameters: []string{"max_tokens"},
		Description:                 "Step 5 GA: text, image and video input; 1M context, 64K output. Standard CNY 7 input, 0.70 cache hit and 20 output per million tokens. The existing relay does not forward explicit StepFun reasoning-effort controls.",
	},
	// Sources checked 2026-10-12:
	// https://platform.stepfun.com/docs/zh/guides/models/step-5-preview
	// https://platform.stepfun.com/docs/zh/guides/pricing/details
	"step-5-preview": {
		Ratio:            7 * ratio.MilliTokensRmb,
		CompletionRatio:  20.0 / 7,
		CachedInputRatio: 0.35 * ratio.MilliTokensRmb,
		ContextLength:    1_000_000, MaxOutputTokens: 64_000,
		InputModalities:             []string{"text", "image", "video"},
		OutputModalities:            []string{"text"},
		SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs", "reasoning"},
		SupportedSamplingParameters: []string{"max_tokens", "reasoning_effort"},
		SupportedReasoningEfforts:   []string{"low", "medium", "high"},
		Description:                 "Step 5 Preview on StepFun: 1M context, 64K output, text/image/video input, tools and JSON Schema. Domestic CNY/M input/output remains 7/20. Cache input is 0.35 before 2026-10-14 00:30 Asia/Shanghai (2026-10-13 16:30 UTC). Accounts with prior pay-as-you-go Step 5 usage keep 0.35 afterward; other accounts must configure 0.70 cached-input pricing from that cutoff. These defaults preserve the current/grandfathered tariff and do not infer account eligibility. API preview; no published-weight assumption.",
	},
}

// ModelList derived from ModelRatios for backward compatibility
var ModelList = adaptor.GetModelListFromPricing(ModelRatios)
