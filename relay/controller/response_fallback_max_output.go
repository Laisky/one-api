package controller

import (
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// responseFallbackClaudeMaxOutput returns the max_tokens of a fallback request that is
// lowered to Claude Messages, which requires the field, when the client set no output
// limit, or 0 to leave the request unchanged. The value is min(model maximum output,
// DEFAULT_MAX_TOKEN), further capped at the context window left after the prompt, which
// pre-4.5 Claude models require. Quota reservation must see it, because the converter
// would otherwise add a limit that the hold does not cover. Parameters: meta is the
// resolved upstream, request the Responses request, chatRequest the lowered one, configs
// and provider the prices and promptTokens the estimated prompt.
func responseFallbackClaudeMaxOutput(meta *metalib.Meta, request *openai.ResponseAPIRequest, chatRequest *relaymodel.GeneralOpenAIRequest, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, promptTokens int) int {
	if !responseFallbackLowersToClaude(meta) {
		return 0
	}
	if request.MaxOutputTokens != nil || chatRequest.MaxTokens > 0 ||
		(chatRequest.MaxCompletionTokens != nil && *chatRequest.MaxCompletionTokens > 0) {
		return 0
	}
	maxOutput, contextLength := pricing.ModelOutputLimits(meta.ActualModelName, configs, provider, meta.StartTime)
	output := pricing.DefaultMaxTokensFor(maxOutput)
	if contextLength > 0 && promptTokens > 0 {
		room := contextLength - promptTokens
		if room <= 0 {
			return 0
		}
		output = min(output, room)
	}
	return output
}
