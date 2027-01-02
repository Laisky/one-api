package ali

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// embeddingModels returns independently owned embedding defaults for ali.
// It takes no arguments and returns the complete family catalog.
// Source: https://help.aliyun.com/zh/model-studio/model-pricing
func embeddingModels() map[string]adaptor.ModelConfig {
	return map[string]adaptor.ModelConfig{
		// https://help.aliyun.com/zh/model-studio/qwen3-7-text-embedding
		// https://help.aliyun.com/zh/model-studio/qwen3-7-text-embedding-flash
		// https://help.aliyun.com/zh/model-studio/text-embedding-synchronous-api
		"qwen3.7-text-embedding": {
			Ratio: nativeRate(.5), CompletionRatio: 1, ContextLength: 128_000,
			Embedding:       &adaptor.EmbeddingPricingConfig{TextTokenRatio: nativeRate(.5)},
			InputModalities: []string{"text"}, OutputModalities: []string{},
			Description: "Qwen3.7 text embedding, CNY 0.5 per million input tokens at Beijing list rate, up to 128000 tokens per input and 20 inputs. Dense embeddings only; asynchronous batch discounts are not applied by this entry.",
		},
		"qwen3.7-text-embedding-flash": {
			Ratio: nativeRate(.125), CompletionRatio: 1, ContextLength: 128_000,
			Embedding:       &adaptor.EmbeddingPricingConfig{TextTokenRatio: nativeRate(.125)},
			InputModalities: []string{"text"}, OutputModalities: []string{},
			Description: "Qwen3.7 text embedding Flash, CNY 0.125 per million input tokens at Beijing list rate, up to 128000 tokens per input and 20 inputs. Dense embeddings only; asynchronous batch discounts are not applied by this entry.",
		},
		"text-embedding-async-v1": {
			Ratio:           nativeRate(0.7),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.7),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text"},
			OutputModalities: []string{},
			Description:      "DashScope text-embedding-async-v1: batched asynchronous embedding endpoint.",
		},
		"text-embedding-async-v2": {
			Ratio:           nativeRate(0.7),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.7),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text"},
			OutputModalities: []string{},
			Description:      "DashScope text-embedding-async-v2: batched asynchronous multilingual embedding endpoint.",
		},
		"text-embedding-v1": {
			Ratio:           nativeRate(0.7),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.7),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text"},
			OutputModalities: []string{},
			Description:      "DashScope text-embedding-v1: legacy embedding endpoint, 8192-token input.",
		},
		"text-embedding-v2": {
			Ratio:           nativeRate(0.7),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.7),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text"},
			OutputModalities: []string{},
			Description:      "DashScope text-embedding-v2: improved multilingual embedding endpoint, 8192-token input.",
		},
		"text-embedding-v3": {
			Ratio:           nativeRate(0.5),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.5),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text"},
			OutputModalities: []string{},
			Description:      "DashScope text-embedding-v3: 1024-dim embedding endpoint, 8192-token input, 50+ languages.",
		},
		"text-embedding-v4": {
			Ratio:           nativeRate(0.5),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.5),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text"},
			OutputModalities: []string{},
			Description:      "DashScope text-embedding-v4 (Qwen3-Embedding): flexible 64-2048 dim output, 8192-token input, 100+ languages.",
		},
		"tongyi-embedding-vision-plus": {
			Ratio:           nativeRate(0.5),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.5),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text", "image", "video"},
			OutputModalities: []string{},
			Description:      "DashScope tongyi-embedding-vision-plus via the native multimodal-embedding endpoint: one embedding per text, image or video input. Text and image/video tokens share one published price (CNY 0.0005 per 1K tokens).",
		},
	}
}
