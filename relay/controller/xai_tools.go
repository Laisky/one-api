package controller

import (
	"slices"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// adaptorForServerTools selects the adaptor of one attempt and records the choice in
// meta. xAI runs its own tools only on its Responses API and refuses them on Chat
// Completions. Parameters: meta identifies the attempt, provider is the channel's
// adaptor, and declared reports that the request declares such a tool. Returns: the
// adaptor that sends the request.
func adaptorForServerTools(meta *metalib.Meta, provider adaptor.Adaptor, declared bool) adaptor.Adaptor {
	meta.ServerToolsOnResponses = declared && meta.ChannelType == channeltype.XAI
	if meta.ServerToolsOnResponses {
		return &openai.XAIToolsAdaptor{}
	}
	return provider
}

// chatDeclaresServerTool reports whether a Chat request asks xAI to run a tool.
// Parameters: request is the canonical request, whose gateway tools are functions.
func chatDeclaresServerTool(request *relaymodel.GeneralOpenAIRequest) bool {
	return request.WebSearchOptions != nil || slices.ContainsFunc(request.Tools, func(tool relaymodel.Tool) bool {
		_, own := openai.XAIServerTool(tool.Type)
		return own
	})
}

// claudeDeclaresServerTool reports whether a Messages request asks xAI for a web search,
// the only one of its tools that has a Claude name. Parameters: request is the caller's.
func claudeDeclaresServerTool(request *ClaudeMessagesRequest) bool {
	return slices.ContainsFunc(request.Tools, func(tool relaymodel.ClaudeTool) bool { return openai.IsHostedWebSearch(tool.Type) })
}
