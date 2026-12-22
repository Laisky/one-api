package controller

import (
	"slices"

	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

// addResponseGoogleTools adds the hosted tools of a Responses request that Google runs to
// its Chat form, whose conversion knows functions only. Codex declares a web search beside
// its functions on every request, and Google cannot combine the two, so that search is left
// out unless tool_choice demands it. Parameters: c is the request context, meta the mapped
// metadata, request the caller's request, chat its Chat form with the gateway's tools, which
// is changed, served the hosted tools that the gateway's MCP servers run, and requested the
// capabilities that need an admission, from which those of Google are removed. Returns: none;
// the admission of chat refuses and prices the added tools.
func addResponseGoogleTools(c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest, chat *relaymodel.GeneralOpenAIRequest, served, requested map[string]struct{}) {
	if !isNativeGoogleChannel(meta) || request == nil {
		return
	}
	functions := slices.ContainsFunc(chat.Tools, func(tool relaymodel.Tool) bool { return tool.Function != nil })
	for _, declared := range request.Tools {
		if gemini.GoogleToolName(declared.Type) == "" {
			continue
		}
		delete(requested, tooling.NormalizeBuiltinType(declared.Type))
		tool := relaymodel.Tool{Type: declared.Type, Filters: declared.Filters}
		if _, allowed, limited := openai.SelectAllowedTools(request.ToolChoice, []relaymodel.Tool{tool}); limited && len(allowed) == 0 {
			continue
		}
		if openai.IsHostedWebSearch(declared.Type) {
			_, gateway := served[tooling.BuiltinWebSearch]
			if gateway || functions && !forcesHostedWebSearch(request.ToolChoice) {
				lg := gmw.GetLogger(c)
				lg.Debug("the web search declaration is not sent to Google", zap.Bool("served_by_gateway", gateway), zap.Bool("beside_functions", functions))
				continue
			}
		}
		chat.Tools = append(chat.Tools, tool)
	}
	if !functions && forcesHostedWebSearch(chat.ToolChoice) {
		chat.ToolChoice = nil // Google has no field that forces a search
	}
}
