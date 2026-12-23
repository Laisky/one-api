package controller

import (
	"cmp"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/mcp"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/tooling"
)

const (
	mcpToolSourceOneAPI = "oneapi_builtin"
)

type mcpToolRegistry struct {
	candidatesByName map[string][]mcp.ToolCandidate
	originalTools    []relaymodel.Tool
	toolNameByIndex  map[int]string
	selectedIndex    map[string]int
	// discoveryNames binds provider and restored spellings to the same local
	// tool. A non-nil map restricts execution to the planned discovery slots.
	discoveryNames map[string]string
	// limits counts the executed calls against the caller's limits.
	limits toolCallLimits
}

// catalogName returns the original local name for a returned call. Only
// converted discovery can rename a slot or restrict it through tool_choice.
func (r *mcpToolRegistry) catalogName(name string) string {
	name = strings.TrimSpace(name)
	if r.discoveryNames != nil {
		return r.discoveryNames[name]
	}
	return name
}

// isMCPTool reports whether the registry has a candidate list for the tool name.
func (r *mcpToolRegistry) isMCPTool(name string) bool {
	_, ok := r.candidatesByName[strings.ToLower(r.catalogName(name))]
	return ok
}

// hasMCPBuiltinsInResponseRequest determines whether a Response API request references MCP tools.
func hasMCPBuiltinsInResponseRequest(c *gin.Context, meta *metalib.Meta, channelRecord *model.Channel, provider adaptor.Adaptor, request *openai.ResponseAPIRequest) (bool, error) {
	if request == nil {
		return false, nil
	}
	chatRequest := &relaymodel.GeneralOpenAIRequest{Model: request.Model, Tools: responseToolsForMCP(meta, request)}
	registry, _, err := expandMCPBuiltinsInChatRequest(c, meta, channelRecord, provider, chatRequest)
	if err != nil {
		return false, errors.Wrap(err, "expand mcp builtins in response request")
	}
	return registry != nil, nil
}

// responseToolsForMCP extracts non-function tools eligible for gateway MCP
// matching. Provider-native Responses tools retain provider ownership so a
// same-named gateway alias cannot silently demote the request to Chat.
func responseToolsForMCP(meta *metalib.Meta, request *openai.ResponseAPIRequest) []relaymodel.Tool {
	if request == nil {
		return nil
	}
	tools := make([]relaymodel.Tool, 0, len(request.Tools))
	for _, tool := range request.Tools {
		toolType := strings.TrimSpace(tool.Type)
		if toolType == "" || strings.EqualFold(toolType, "function") || strings.EqualFold(toolType, "namespace") || strings.EqualFold(toolType, "tool_search") {
			continue
		}
		if supportsDeepSeekNativeResponseAPI(meta) && tooling.NormalizeBuiltinType(toolType) == "web_search" {
			continue
		}
		tools = append(tools, relaymodel.Tool{Type: toolType, CacheControl: tool.CacheControl})
	}
	return tools
}

type mcpToolCatalog struct {
	servers       []*model.MCPServer
	toolsByServer map[int][]*model.MCPTool
	serverByLabel map[string]*model.MCPServer
}

// loadMCPToolCatalog loads enabled servers and their tool lists.
func loadMCPToolCatalog() (*mcpToolCatalog, error) {
	servers, err := model.ListEnabledMCPServers()
	if err != nil {
		return nil, errors.Wrap(err, "list enabled mcp servers")
	}
	catalog := &mcpToolCatalog{
		servers:       servers,
		toolsByServer: make(map[int][]*model.MCPTool, len(servers)),
		serverByLabel: make(map[string]*model.MCPServer, len(servers)),
	}
	for _, server := range servers {
		if server == nil {
			continue
		}
		catalog.serverByLabel[strings.ToLower(server.Name)] = server
		tools, err := model.GetMCPToolsByServerID(server.Id)
		if err != nil {
			return nil, errors.Wrapf(err, "get mcp tools for server %d", server.Id)
		}
		catalog.toolsByServer[server.Id] = tools
	}
	return catalog, nil
}

// loadChannelMCPBlacklist returns the channel MCP tool blacklist from config.
func loadChannelMCPBlacklist(channelRecord *model.Channel) ([]string, error) {
	if channelRecord == nil {
		return nil, nil
	}
	cfg, err := channelRecord.LoadConfig()
	if err != nil {
		return nil, errors.Wrap(err, "load channel config for mcp blacklist")
	}
	return cfg.MCPToolBlacklist, nil
}

// expandMCPBuiltinsInChatRequest replaces MCP built-ins with local function tools for upstream.
func expandMCPBuiltinsInChatRequest(c *gin.Context, meta *metalib.Meta, channelRecord *model.Channel, provider adaptor.Adaptor, request *relaymodel.GeneralOpenAIRequest) (*mcpToolRegistry, map[string]struct{}, error) {
	if request == nil {
		return nil, nil, nil
	}
	lg := gmw.GetLogger(c)
	user, err := getRelayUserFromContext(c)
	if err != nil {
		return nil, nil, errors.Wrap(err, "get relay user from context")
	}
	channelBlacklist, err := loadChannelMCPBlacklist(channelRecord)
	if err != nil {
		return nil, nil, errors.Wrap(err, "load channel mcp blacklist")
	}
	catalog, err := loadMCPToolCatalog()
	if err != nil {
		return nil, nil, errors.Wrap(err, "load mcp tool catalog")
	}

	registry := &mcpToolRegistry{
		candidatesByName: make(map[string][]mcp.ToolCandidate),
		originalTools:    append([]relaymodel.Tool(nil), request.Tools...),
		toolNameByIndex:  make(map[int]string),
		selectedIndex:    make(map[string]int),
	}
	mcpNames := make(map[string]struct{})
	updatedTools := make([]relaymodel.Tool, 0, len(request.Tools))

	for i, tool := range request.Tools {
		switch strings.ToLower(strings.TrimSpace(tool.Type)) {
		case "function", "":
		case "mcp":
			return nil, nil, errors.New("explicit mcp tool definitions are not supported; use standard built-in tool types instead")
		default:
			name, candidates, functionTool, err := expandAliasedMCPTool(catalog, channelBlacklist, user.MCPToolBlacklist, tool.CallerType())
			if err != nil {
				return nil, nil, errors.Wrapf(err, "expand aliased mcp tool %q", tool.CallerType())
			}
			if len(candidates) == 0 {
				break
			}
			name = strings.ToLower(name)
			mcpNames[name] = struct{}{}
			if builtin := tooling.NormalizeBuiltinType(tool.Type); builtin != "" {
				mcpNames[builtin] = struct{}{}
			}
			registry.candidatesByName[name] = candidates
			registry.toolNameByIndex[i] = name
			registry.selectedIndex[name] = 0
			registry.limits.limitTool(name, tool.MaxUses)
			functionTool.CacheControl = tool.CacheControl
			params, _ := functionTool.Function.Parameters.(map[string]any)
			lg.Debug("converted tool to mcp",
				zap.String("tool", tool.Type),
				zap.Strings("parameter_keys", argumentKeys(params)),
			)
			tool = functionTool
		}
		updatedTools = append(updatedTools, tool)
	}

	if len(registry.candidatesByName) == 0 {
		return nil, mcpNames, nil
	}

	request.Tools = updatedTools
	return registry, mcpNames, nil
}

// expandAliasedMCPTool resolves a tool type, optionally qualified as server.tool, to an MCP
// tool of the catalog. Parameters: channelBlacklist and userBlacklist exclude tools, and
// toolType is the declared type. Returns: the tool's name, its candidate servers, none when
// the catalog has no such tool, and the function that declares it to the provider.
func expandAliasedMCPTool(catalog *mcpToolCatalog, channelBlacklist, userBlacklist []string, toolType string) (string, []mcp.ToolCandidate, relaymodel.Tool, error) {
	serverLabel, name := splitMCPToolName(toolType)
	name = cmp.Or(name, strings.TrimSpace(toolType))
	if name == "" {
		return "", nil, relaymodel.Tool{}, nil
	}
	servers := catalog.servers
	if serverLabel != "" {
		server := catalog.serverByLabel[strings.ToLower(serverLabel)]
		if server == nil {
			return "", nil, relaymodel.Tool{}, nil
		}
		servers = []*model.MCPServer{server}
	}
	candidates, err := mcp.BuildToolCandidates(servers, catalog.toolsByServer, channelBlacklist, userBlacklist, []string{name}, name, "")
	if err != nil {
		return "", nil, relaymodel.Tool{}, errors.Wrapf(err, "build MCP tool candidates for alias %s", name)
	}
	if len(candidates) == 0 {
		return "", nil, relaymodel.Tool{}, nil
	}
	functionTool, err := buildFunctionToolFromMCP(candidates[0])
	return name, candidates, functionTool, errors.Wrapf(err, "build function tool from MCP alias %s", name)
}

// normalizeChatToolChoiceForMCP coerces tool_choice to function when it targets an MCP alias.
func normalizeChatToolChoiceForMCP(choice any, mcpNames map[string]struct{}) any {
	if choice == nil || len(mcpNames) == 0 {
		return choice
	}
	mapChoice, ok := choice.(map[string]any)
	if !ok {
		return choice
	}
	choiceType, _ := mapChoice["type"].(string)
	name, _ := mapChoice["name"].(string)
	if name == "" {
		name = strings.TrimSpace(choiceType)
	}
	if name == "" {
		return choice
	}
	if _, exists := mcpNames[strings.ToLower(name)]; !exists {
		return choice
	}
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": name,
		},
	}
}
