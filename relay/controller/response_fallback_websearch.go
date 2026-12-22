package controller

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// planResponseFallbackClaudeWebSearch decides whether this fallback attempt
// forwards the admitted Responses web_search declaration to a Claude upstream
// as a server-side web search tool, as forwardClaudeWebSearch describes. Codex
// declares the search on every request, so platforms without a metered Claude
// web search keep the historical drop, unless tool_choice forces the search.
//
// Parameters: c is the request context; meta the mapped request metadata;
// channel/provider the admission policy sources; request the hydrated
// Responses request; chatRequest the converted Chat request; mcpActive whether
// MCP orchestration owns this attempt; mcpToolNames the MCP-served builtins.
// Returns: a 400 error for options that cannot be represented, otherwise nil.
func planResponseFallbackClaudeWebSearch(c *gin.Context, meta *metalib.Meta, channel *model.Channel, provider adaptor.Adaptor,
	request *openai.ResponseAPIRequest, chatRequest *relaymodel.GeneralOpenAIRequest, mcpActive bool, mcpToolNames map[string]struct{}) *relaymodel.ErrorWithStatusCode {
	// Every attempt starts without a forwarded search so a retry on another
	// channel never inherits the previous channel's declaration. The admission of
	// the Chat request has set the allowance of this attempt.
	anthropic.SetConvertedWebSearchTool(c, nil)

	declaration, ok := responseWebSearchDeclaration(request)
	if !ok {
		return nil
	}
	if _, allowed, limited := openai.SelectAllowedTools(request.ToolChoice, []relaymodel.Tool{{Type: declaration.Type}}); limited && len(allowed) == 0 {
		return nil // tool_choice does not let the model search
	}
	lg := gmw.GetLogger(c)
	if _, servedByMCP := mcpToolNames[tooling.BuiltinWebSearch]; mcpActive || servedByMCP {
		lg.Debug("response fallback web search stays on the MCP path", zap.Bool("mcp_active", mcpActive), zap.Bool("served_by_mcp", servedByMCP))
		return nil
	}
	search, err := openai.ResponsesWebSearchRequest(declaration)
	if err != nil {
		return openai.ErrorWrapper(err, "invalid_response_api_request", http.StatusBadRequest)
	}
	skipped, apiErr := forwardClaudeWebSearch(c, meta, channel, provider, chatRequest, claudeHostedSearch{
		HostedWebSearch: search,
		// The search is the only hosted tool Claude gets, so its max_uses is the
		// request's limit on all of them.
		limits: []*int64{request.MaxToolCalls}, optionsCode: "response_fallback_not_supported",
	})
	if skipped == claudeSearchNoPlatform && forcesHostedWebSearch(chatRequest.ToolChoice) {
		return wrapConvertRequestError(errors.WithStack(adaptor.UnsupportedTool(declaration.Type)))
	}
	if skipped != "" {
		lg.Debug("response fallback drops the web search declaration", zap.String("reason", skipped), zap.Int("channel_type", meta.ChannelType))
	}
	return apiErr
}

// responseWebSearchDeclaration returns the first root tool whose canonical
// builtin capability is web search; admission priced exactly these tools.
// Parameters: request is the Responses request. Returns: the declaration and
// whether one exists.
func responseWebSearchDeclaration(request *openai.ResponseAPIRequest) (openai.ResponseAPITool, bool) {
	if request == nil {
		return openai.ResponseAPITool{}, false
	}
	for _, tool := range request.Tools {
		if tooling.NormalizeBuiltinType(tool.Type) == tooling.BuiltinWebSearch {
			return tool, true
		}
	}
	return openai.ResponseAPITool{}, false
}

// copyToolChoice returns a deep copy of a decoded tool_choice, for a conversion that
// rewrites it in place. Parameters: choice is the decoded JSON value. Returns: the copy,
// or an encoding error.
func copyToolChoice(choice any) (any, error) {
	encoded, err := json.Marshal(choice)
	if err != nil {
		return nil, errors.Wrap(err, "encode tool_choice")
	}
	var copied any
	if err := json.Unmarshal(encoded, &copied); err != nil {
		return nil, errors.Wrap(err, "decode tool_choice")
	}
	return copied, nil
}

// responseWebSearchCallID maps a provider search invocation ID onto the ws_
// identifier family Responses clients expect, deterministically so JSON and
// SSE renderings agree. Parameters: upstreamID is the provider ID. Returns: the
// Responses item ID; an empty upstream ID gets a random one.
func responseWebSearchCallID(upstreamID string) string {
	trimmed := strings.TrimSpace(upstreamID)
	if trimmed == "" {
		return "ws_" + random.GetRandomString(24)
	}
	if strings.HasPrefix(trimmed, "ws_") {
		return trimmed
	}
	return "ws_" + strings.TrimPrefix(trimmed, "srvtoolu_")
}

// responseWebSearchCallItem renders one web_search_call output item.
// Parameters: id is the Responses item ID, status its status and query the
// searched text. Returns: the item with a search action.
func responseWebSearchCallItem(id, status, query string) openai.OutputItem {
	return openai.OutputItem{
		Type:   "web_search_call",
		Id:     id,
		Status: status,
		Action: &openai.WebSearchCallAction{Type: "search", Query: query},
	}
}

// finalWebSearchCallStatus maps a carried status onto a terminal Responses
// status: anything that did not complete is reported as failed.
func finalWebSearchCallStatus(status string) string {
	if status == relaymodel.WebSearchCallCompleted {
		return relaymodel.WebSearchCallCompleted
	}
	return relaymodel.WebSearchCallFailed
}

// webSearchCallOutputItems renders the completed web searches of one
// non-streaming converted message. Parameters: calls are the carried searches.
// Returns: the web_search_call items in upstream order.
func webSearchCallOutputItems(calls []relaymodel.WebSearchCall) []openai.OutputItem {
	if len(calls) == 0 {
		return nil
	}
	items := make([]openai.OutputItem, 0, len(calls))
	for _, call := range calls {
		items = append(items, responseWebSearchCallItem(responseWebSearchCallID(call.ID), finalWebSearchCallStatus(call.Status), call.Query))
	}
	return items
}
