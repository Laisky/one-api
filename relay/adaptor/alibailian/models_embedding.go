package alibailian

import (
	"github.com/Laisky/one-api/relay/adaptor"
)

// embeddingModels returns independently owned embedding defaults for alibailian.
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
		"text-embedding-v3": {
			Ratio:           nativeRate(0.5),
			CompletionRatio: 1,
			Embedding: &adaptor.EmbeddingPricingConfig{
				TextTokenRatio: nativeRate(0.5),
			},
			ContextLength:    8192,
			InputModalities:  []string{"text"},
			OutputModalities: []string{},
			Description:      "Bailian text-embedding-v3: 1024-dim embedding endpoint, 8192-token input.",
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
			Description:      "Bailian text-embedding-v4 (Qwen3-Embedding): flexible 64-2048 dim output, 8192-token input.",
		},
	}
}
