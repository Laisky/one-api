package controller

import (
	"slices"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// chatProviderMetadataScope selects which gateway provider-metadata carriers the Chat destination accepts.
// Native Google routes (the Gemini API and every model Vertex dispatches to native GenerateContent,
// including non-"gemini-" IDs such as Gemma) consume every carrier. Google's OpenAI-compatible wire
// (the dedicated channel, Vertex OpenAI-compatible routes, or any channel whose base URL is a Google
// generative API host) accepts only extra_content.google. Every other provider receives none. The
// decision follows the channel type, the registered dispatch route and the base URL, never model-name
// heuristics. Parameters: meta describes the selected channel. Returns the destination scope.
func chatProviderMetadataScope(meta *metalib.Meta) relaymodel.ProviderMetadataScope {
	switch {
	case meta == nil:
		return relaymodel.ProviderMetadataNone
	case meta.APIType == apitype.Gemini,
		meta.APIType == apitype.VertexAI && vertexai.UsesNativeGemini(meta.ActualModelName):
		return relaymodel.ProviderMetadataNative
	case meta.ChannelType == channeltype.GeminiOpenAICompatible,
		meta.APIType == apitype.VertexAI,
		gemini.IsGoogleGenerativeAPIBaseURL(meta.BaseURL):
		return relaymodel.ProviderMetadataGoogleWire
	default:
		return relaymodel.ProviderMetadataNone
	}
}

// scopeChatRequestForDestination scopes the Chat request's provider metadata to the selected channel.
// The request object is kept (adaptors normalize it in place and billing reads those fields); only
// its message and tool slices are replaced by clones when a carrier changes. What a provider added
// to a replayed answer goes to no provider, except OpenRouter's reasoning details to OpenRouter.
// Parameters: c carries the request logger, meta the selected channel and request the
// destination-bound request.
func scopeChatRequestForDestination(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest) {
	request.Messages = withoutAnswerDetails(request.Messages, meta != nil && meta.ChannelType == channeltype.OpenRouter)
	if !responseFallbackLowersToClaude(meta) {
		request.Messages = withoutToolsets(request.Messages)
	}
	scope := chatProviderMetadataScope(meta)
	if count := relaymodel.ScopeChatRequestProviderMetadata(request, scope); count > 0 {
		lg := gmw.GetLogger(c)
		lg.Debug("scoped gateway provider metadata for chat destination",
			zap.String("scope", scope.String()),
			zap.Int("scoped_carriers", count),
		)
	}
}

// withoutAnswerDetails removes the web sources, executed tools, code runs and reasoning details of
// replayed answers. They describe an answer, and providers refuse message members they do not know.
// Parameters: messages is the history, and keepReasoning keeps the reasoning details for the
// provider that asks for them. Returns: messages itself when there is nothing to remove, else a copy.
func withoutAnswerDetails(messages []relaymodel.Message, keepReasoning bool) []relaymodel.Message {
	detailed := func(message relaymodel.Message) bool {
		return len(message.Annotations) > 0 || len(message.ExecutedTools) > 0 || len(message.CodeExecutionCalls) > 0 ||
			(!keepReasoning && len(message.ReasoningDetails) > 0)
	}
	if !slices.ContainsFunc(messages, detailed) {
		return messages
	}
	messages = slices.Clone(messages)
	for i := range messages {
		messages[i].Annotations, messages[i].ExecutedTools, messages[i].CodeExecutionCalls = nil, nil, nil
		if !keepReasoning {
			messages[i].ReasoningDetails = nil
		}
	}
	return messages
}

// withoutToolsets removes the toolsets of replayed tool calls, which only Claude knows.
// Parameters: messages is the history. Returns: messages itself when no call has a toolset,
// else a copy.
func withoutToolsets(messages []relaymodel.Message) []relaymodel.Message {
	member := func(call relaymodel.Tool) bool { return call.ToolsetName != "" }
	copied := false
	for i := range messages {
		if !slices.ContainsFunc(messages[i].ToolCalls, member) {
			continue
		}
		if !copied {
			messages, copied = slices.Clone(messages), true
		}
		messages[i].ToolCalls = slices.Clone(messages[i].ToolCalls)
		for j := range messages[i].ToolCalls {
			messages[i].ToolCalls[j].ToolsetName = ""
		}
	}
	return messages
}
