package mistral

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// decemberHostedChat returns independent catalog metadata for December 2026
// Mistral-hosted multimodal chat releases. Rates are standard USD per million
// tokens and outputLimit is the documented token ceiling. Sources:
// https://docs.mistral.ai/inference/pricing
// https://docs.mistral.ai/models/mistral-5-nano
// https://docs.mistral.ai/models/mistral-5-flash
// https://docs.mistral.ai/models/zai-glm-5-4
// Model-specific reasoning-effort levels have not been published in the native
// reasoning reference; do not copy the previous-generation control ladder.
func decemberHostedChat(input, cached, output float64, outputLimit int32, hfID, description string) adaptor.ModelConfig {
	return adaptor.ModelConfig{
		Ratio:                       input * ratio.MilliTokensUsd,
		CachedInputRatio:            cached * ratio.MilliTokensUsd,
		CompletionRatio:             output / input,
		HuggingFaceID:               hfID,
		ContextLength:               1_000_000,
		MaxOutputTokens:             outputLimit,
		InputModalities:             []string{"text", "image"},
		OutputModalities:            []string{"text"},
		SupportedFeatures:           []string{"tools", "json_mode", "structured_outputs"},
		SupportedSamplingParameters: []string{"temperature", "top_p", "max_tokens", "stop", "response_format", "tools", "tool_choice"},
		Description:                 description + " Text/image chat with 1M context. Standard Mistral-hosted prices, not creator/provider tariffs. No undocumented reasoning control or hosted quantization is advertised.",
	}
}
