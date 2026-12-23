package controller

import (
	"strings"

	"github.com/Laisky/errors/v2"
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

// injectDeferredMCPToolsForToolSearch loads MCP tools from the catalog and injects them
// as deferred Claude tools into the request. Returns a registry for later MCP execution.
func injectDeferredMCPToolsForToolSearch(c *gin.Context, request *ClaudeMessagesRequest) (*mcpToolRegistry, error) {
	if request == nil {
		return nil, nil
	}
	lg := gmw.GetLogger(c)

	user, err := getRelayUserFromContext(c)
	if err != nil {
		return nil, errors.Wrap(err, "get relay user from context")
	}

	channelRecord := claudeChannelRecord(c)
	channelBlacklist, err := loadChannelMCPBlacklist(channelRecord)
	if err != nil {
		return nil, errors.Wrap(err, "load channel mcp blacklist")
	}

	catalog, err := loadMCPToolCatalog()
	if err != nil {
		return nil, errors.Wrap(err, "load mcp tool catalog")
	}
	if len(catalog.servers) == 0 {
		return nil, nil
	}

	registry := &mcpToolRegistry{
		candidatesByName: make(map[string][]mcp.ToolCandidate),
		selectedIndex:    make(map[string]int),
	}

	// Collect existing tool names to avoid duplicates
	existingTools := make(map[string]struct{})
	for _, tool := range request.Tools {
		name := strings.ToLower(strings.TrimSpace(tool.Name))
		if name != "" {
			existingTools[name] = struct{}{}
		}
	}

	deferLoading := true
	injectedCount := 0

	for _, server := range catalog.servers {
		if server == nil {
			continue
		}
		tools := catalog.toolsByServer[server.Id]
		if len(tools) == 0 {
			continue
		}
		resolved, err := mcp.ResolveTools(server, tools, channelBlacklist, user.MCPToolBlacklist, nil)
		if err != nil {
			lg.Warn("failed to resolve MCP tools for tool search injection",
				append(server.Ref().Zap(), zap.Error(err))...,
			)
			continue
		}
		for _, entry := range resolved {
			if !entry.Policy.Allowed || entry.Tool == nil {
				continue
			}
			toolName := entry.Tool.Name
			nameKey := strings.ToLower(strings.TrimSpace(toolName))
			if _, exists := existingTools[nameKey]; exists {
				continue
			}

			// Parse input schema
			var inputSchema any
			if entry.Tool.InputSchema != "" {
				var schema map[string]any
				if err := mcp.DecodeJSON([]byte(entry.Tool.InputSchema), &schema); err == nil {
					inputSchema = schema
				}
			}
			if inputSchema == nil {
				inputSchema = map[string]any{"type": "object"}
			}

			// Inject as deferred Claude tool
			request.Tools = append(request.Tools, relaymodel.ClaudeTool{
				Name:                   toolName,
				Description:            entry.Tool.Description,
				InputSchema:            inputSchema,
				DeferLoading:           &deferLoading,
				TrustedDeferredLoading: true,
			})
			existingTools[nameKey] = struct{}{}

			// Build candidates for later execution
			candidates, err := mcp.BuildToolCandidates(
				catalog.servers, catalog.toolsByServer,
				channelBlacklist, user.MCPToolBlacklist,
				[]string{toolName}, toolName, "",
			)
			if err != nil {
				lg.Warn("failed to build MCP tool candidates",
					zap.String("tool", toolName),
					zap.Error(err),
				)
				continue
			}
			if len(candidates) > 0 {
				registry.candidatesByName[nameKey] = candidates
				registry.selectedIndex[nameKey] = 0
			}
			injectedCount++
		}
	}

	if injectedCount == 0 {
		return nil, nil
	}

	lg.Debug("injected deferred MCP tools for tool search",
		zap.Int("count", injectedCount),
		zap.Int("total_tools", len(request.Tools)),
	)
	return registry, nil
}
