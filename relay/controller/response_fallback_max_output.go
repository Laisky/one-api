package controller

import (
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// applyResponseFallbackClaudeMaxOutput sets max_tokens on a Responses request
// that the fallback lowers to Claude Messages when the client sent no
// max_output_tokens. Claude requires the field, so the request carries the
// gateway-wide default, min(model maximum output, DEFAULT_MAX_TOKEN). It must
// run before quota reservation: the fallback reserves before it converts, and
// the hold has to cover the limit the converter would otherwise add later.
// Parameters: c is the request context, meta the resolved upstream, request
// the Responses request, chatRequest the lowered request (mutated), configs
// the channel model configs, provider the pricing adaptor and promptTokens the
// estimated prompt size.
func applyResponseFallbackClaudeMaxOutput(c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest, chatRequest *relaymodel.GeneralOpenAIRequest, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, promptTokens int) {
	limit := responseFallbackClaudeMaxOutput(meta, request, chatRequest, configs, provider, promptTokens)
	if limit <= 0 {
		return
	}
	chatRequest.MaxTokens = limit
	lg := gmw.GetLogger(c)
	lg.Debug("response fallback sets the default Claude output limit",
		zap.String("model", meta.ActualModelName),
		zap.Int("max_tokens", limit),
		zap.Int("prompt_tokens", promptTokens))
}

// responseFallbackClaudeMaxOutput returns the max_tokens a Claude-lowered
// fallback request should send when the client set no output limit, or 0 to
// leave the request unchanged. The value is min(model maximum output,
// DEFAULT_MAX_TOKEN) as resolved by pricing.ModelOutputLimits, further capped at
// the context window left after the prompt, which pre-4.5 Claude models
// require. Parameters mirror applyResponseFallbackClaudeMaxOutput.
func responseFallbackClaudeMaxOutput(meta *metalib.Meta, request *openai.ResponseAPIRequest, chatRequest *relaymodel.GeneralOpenAIRequest, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, promptTokens int) int {
	if chatRequest == nil || request == nil || !responseFallbackLowersToClaude(meta) {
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
