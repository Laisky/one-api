package replicate

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// Shared metadata helpers for Replicate-hosted models. Replicate hosts a mix of
// open-weight LLMs, image generators, video generators and audio models. The
// metadata below is intentionally additive — pricing fields remain immutable,
// and missing context-length / sampling info is left zero so callers fall back
// to OpenRouter's defaults.

// imageInputs lists input modalities for text-to-image generators.
var imageInputs = []string{"text"}

// imageEditInputs lists input modalities for img2img / inpainting / variation
// generators that accept a reference image alongside the prompt.
var imageEditInputs = []string{"text", "image"}

// imageOutputs declares image-only output modality.
var imageOutputs = []string{"image"}

// textModality is the input and output modality of every chat model.
var textModality = []string{"text"}

// textModels marks chat models as text-only. A prediction carries the conversation as one
// text, so the gateway refuses images even for models that see them. Parameters: models
// is the catalog, which is changed. Returns: models.
func textModels(models map[string]adaptor.ModelConfig) map[string]adaptor.ModelConfig {
	for name, config := range models {
		config.InputModalities, config.OutputModalities = textModality, textModality
		models[name] = config
	}
	return models
}

// chatFeatures is the baseline feature set for OpenAI-compatible chat models
// hosted on Replicate (JSON / structured outputs). A prediction has no field for the
// caller's tools, so the gateway refuses them.
var chatFeatures = []string{"json_mode", "structured_outputs"}

// reasoningFeatures advertises JSON mode, structured outputs and reasoning
// for thinking-style models (DeepSeek-R1, GPT-5, Grok-4, Kimi-K2, …).
var reasoningFeatures = []string{"json_mode", "structured_outputs", "reasoning"}

// basicChatFeatures covers older open-weight chat models that do not natively
// support tool calling or JSON mode (Llama 2, Mistral 7B, …).
var basicChatFeatures = []string{}

// commonSamplingParams enumerates sampling parameters most chat models accept.
var commonSamplingParams = []string{
	"temperature",
	"top_p",
	"top_k",
	"stop",
	"max_tokens",
	"frequency_penalty",
	"presence_penalty",
	"seed",
}

// reasoningSamplingParams trims sampling controls that GPT-5 / o-style
// reasoning endpoints typically reject (frequency / presence / top_k).
var reasoningSamplingParams = []string{
	"temperature",
	"top_p",
	"stop",
	"max_tokens",
	"seed",
}

// replicateImageConfig builds an ImagePricingConfig with the canonical single-image
// minimum used by every Replicate text-to-image model. Signature preserved for
// backward compatibility.
func replicateImageConfig(pricePerImage float64) *adaptor.ImagePricingConfig {
	return &adaptor.ImagePricingConfig{
		PricePerImageUsd: pricePerImage,
		MinImages:        1,
	}
}

// ModelRatios contains all supported models and their pricing ratios.
// Model list is derived from the keys of this map, eliminating redundancy.
// Based on Replicate pricing and explicit official model pages retrieved 2026-09-04.
// Replicate collection pages are treated additively for discovery; absence from a collection is not used for removals.
//
// The explicit assembly below combines the image and language catalogs in
// models_image.go and models_language.go. Promotions live with their model.
//
// Sources consulted:
//   - https://replicate.com/explore
//   - https://replicate.com/collections/text-to-image
//   - https://replicate.com/collections/language-models
//   - Per-model pages under https://replicate.com/<owner>/<model>
//   - HuggingFace cards for open-weight models (referenced via HuggingFaceID)
//
// Image / video / audio generators leave ContextLength and MaxOutputTokens as 0
// (token concept does not apply to their prompt limits). LLMs hosted on
// Replicate fill in full chat metadata (context, sampling, features, HF id).
var ModelRatios = adaptor.JoinModelCatalogs(replicateImageModelRatios, replicateLanguageModelRatios)

// ModelList derived from ModelRatios for backward compatibility.
var ModelList = adaptor.GetModelListFromPricing(ModelRatios)

// ReplicateToolingDefaults notes that Replicate bills per model runtime without separate tool pricing (retrieved 2026-09-04).
// Source: https://replicate.com/pricing
var ReplicateToolingDefaults = adaptor.ChannelToolConfig{}
