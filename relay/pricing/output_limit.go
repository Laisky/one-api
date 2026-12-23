package pricing

import (
	"time"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// ModelOutputLimits resolves a model's maximum output tokens and context
// window. The channel's model config (max_tokens, context_length) is read
// first, then the provider's published config and the global catalog, where
// max_output_tokens is preferred over max_tokens. Parameters: modelName is the
// upstream model, channelConfigs the channel model configs, provider the
// pricing adaptor (may be nil) and at the request time. Returns the limits, 0
// when unknown.
func ModelOutputLimits(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (maxOutput, contextLength int) {
	modelName = entryName(modelName, channelConfigs, provider)
	if local, ok := channelConfigs[modelName]; ok {
		maxOutput, contextLength = int(local.MaxTokens), int(local.ContextLength)
	}
	if maxOutput > 0 && contextLength > 0 {
		return maxOutput, contextLength
	}
	cfg, ok := ResolveModelConfigRatioOnly(modelName, nil, provider, at)
	if !ok {
		return maxOutput, contextLength
	}
	if maxOutput <= 0 {
		maxOutput = int(cfg.MaxOutputTokens)
		if maxOutput <= 0 {
			maxOutput = int(cfg.MaxTokens)
		}
	}
	if contextLength <= 0 {
		contextLength = int(cfg.ContextLength)
	}
	return maxOutput, contextLength
}

// DefaultMaxTokensFor applies the gateway's omitted-limit policy to a known
// model maximum: min(maxOutput, DEFAULT_MAX_TOKEN), or DEFAULT_MAX_TOKEN when
// the maximum is unknown. Parameters: maxOutput is the model's maximum output
// tokens, 0 when unknown. Returns the output limit to send upstream.
func DefaultMaxTokensFor(maxOutput int) int {
	if maxOutput > 0 {
		return min(maxOutput, config.DefaultMaxToken)
	}
	return config.DefaultMaxToken
}

// DefaultMaxOutputTokens returns the output-token limit converters send
// upstream when the client set none: min(model maximum output,
// DEFAULT_MAX_TOKEN). Parameters mirror ModelOutputLimits. Returns a positive
// token count when DEFAULT_MAX_TOKEN is valid.
func DefaultMaxOutputTokens(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) int {
	maxOutput, _ := ModelOutputLimits(modelName, channelConfigs, provider, at)
	return DefaultMaxTokensFor(maxOutput)
}
