package controller

import (
	"strings"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/mcp"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// hasToolSearchInClaudeRequest checks if the Claude request contains tool search tools.
func hasToolSearchInClaudeRequest(request *ClaudeMessagesRequest) bool {
	if request == nil {
		return false
	}
	for _, tool := range request.Tools {
		typeName := strings.ToLower(strings.TrimSpace(tool.Type))
		if isToolSearchType(typeName) {
			return true
		}
	}
	return false
}

// isToolSearchType checks if a tool type string is a tool search type.
func isToolSearchType(typeName string) bool {
	return typeName == anthropic.ToolTypeToolSearchRegex ||
		typeName == anthropic.ToolTypeToolSearchBM25 ||
		strings.HasPrefix(typeName, anthropic.ToolTypeToolSearchRegexPrefix) ||
		strings.HasPrefix(typeName, anthropic.ToolTypeToolSearchBM25Prefix)
}

// injectDeferredMCPToolsForToolSearch adds the tools of the gateway's MCP servers to request
// as deferred tools, which the tool search of Claude can find. Returns: the registry that
// runs them, or nil when there is none.
func injectDeferredMCPToolsForToolSearch(c *gin.Context, request *ClaudeMessagesRequest) (*mcpToolRegistry, error) {
	if request == nil {
		return nil, nil
	}
	catalog, err := loadMCPToolCatalog(c, claudeChannelRecord(c))
	if err != nil || len(catalog.servers) == 0 {
		return nil, err
	}
	lg := gmw.GetLogger(c)
	registry := &mcpToolRegistry{
		candidatesByName: make(map[string][]mcp.ToolCandidate),
		selectedIndex:    make(map[string]int),
	}
	declared := make(map[string]struct{})
	for _, tool := range request.Tools {
		if name := strings.ToLower(strings.TrimSpace(tool.Name)); name != "" {
			declared[name] = struct{}{}
		}
	}

	deferLoading := true
	injected := 0
	for _, server := range catalog.servers {
		if server == nil || len(catalog.toolsByServer[server.Id]) == 0 {
			continue
		}
		resolved, err := mcp.ResolveTools(server, catalog.toolsByServer[server.Id], catalog.channelBlacklist, catalog.userBlacklist, nil)
		if err != nil {
			lg.Warn("failed to resolve MCP tools for tool search injection", append(server.Ref().Zap(), zap.Error(err))...)
			continue
		}
		for _, entry := range resolved {
			if !entry.Policy.Allowed || entry.Tool == nil {
				continue
			}
			key := strings.ToLower(strings.TrimSpace(entry.Tool.Name))
			if _, exists := declared[key]; exists {
				continue
			}
			declared[key] = struct{}{}
			var schema map[string]any
			if mcp.DecodeJSON([]byte(entry.Tool.InputSchema), &schema) != nil {
				schema = map[string]any{"type": "object"}
			}
			request.Tools = append(request.Tools, relaymodel.ClaudeTool{
				Name:                   entry.Tool.Name,
				Description:            entry.Tool.Description,
				InputSchema:            schema,
				DeferLoading:           &deferLoading,
				TrustedDeferredLoading: true,
			})

			candidates, err := catalog.candidates(catalog.servers, entry.Tool.Name)
			if err != nil {
				lg.Warn("failed to build MCP tool candidates", zap.String("tool", entry.Tool.Name), zap.Error(err))
				continue
			}
			if len(candidates) > 0 {
				registry.candidatesByName[key] = candidates
				registry.selectedIndex[key] = 0
			}
			injected++
		}
	}
	if injected == 0 {
		return nil, nil
	}
	lg.Debug("injected deferred MCP tools for tool search", zap.Int("count", injected), zap.Int("total_tools", len(request.Tools)))
	return registry, nil
}
