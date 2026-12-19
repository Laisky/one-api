package controller

import (
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

// stampDefaultMaxTokens resolves, before conversion, the output limit every
// converter sends when the client set none: min(model maximum output,
// DEFAULT_MAX_TOKEN). A model that publishes a smaller maximum then never
// receives a limit its upstream rejects. Parameters: meta carries the request
// time, request is the canonical request (mutated; client limits are left
// as they are, but Helium materializes an omitted cap for billing), configs
// are the channel model configs and provider the pricing
// adaptor.
func stampDefaultMaxTokens(meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) {
	if meta == nil || request == nil {
		return
	}
	request.DefaultMaxTokens = pricing.DefaultMaxOutputTokens(request.Model, configs, provider, meta.StartTime)
	if !geminiOpenaiCompatible.IsGeminiHeliumModel(meta.ActualModelName) {
		return
	}
	switch meta.ChannelType {
	case channeltype.Gemini, channeltype.GeminiOpenAICompatible, channeltype.VertextAI:
	default:
		return
	}
	if request.ExplicitMaxOutputTokens() != 0 {
		return
	}

	// On this foreground route the provider's implicit maximum is billable.
	// Materialize it before Responses fallback reserves or starts its tracker.
	limit := geminiOpenaiCompatible.GeminiHeliumForegroundOutputLimit
	if meta.ChannelType == channeltype.VertextAI {
		limit = geminiOpenaiCompatible.GeminiHeliumVertexForegroundOutputLimit
	}
	resolved := request.FallbackMaxTokens()
	if resolved <= 0 || resolved > limit {
		resolved = limit
	}
	request.MaxCompletionTokens = &resolved
}
