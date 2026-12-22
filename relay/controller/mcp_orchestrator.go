package controller

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	awsutils "github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/mcp"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/tooling"
)

const (
	mcpToolSourceOneAPI = "oneapi_builtin"
)

type mcpToolRegistry struct {
	candidatesByName map[string][]mcp.ToolCandidate
	requestHeaders   map[string]map[string]string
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
	if r == nil {
		return false
	}
	_, ok := r.candidatesByName[strings.ToLower(r.catalogName(name))]
	return ok
}

type mcpExecutionSummary struct {
	summary *model.ToolUsageSummary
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
		requestHeaders:   make(map[string]map[string]string),
		originalTools:    append([]relaymodel.Tool(nil), request.Tools...),
		toolNameByIndex:  make(map[int]string),
		selectedIndex:    make(map[string]int),
	}
	mcpNames := make(map[string]struct{})
	updatedTools := make([]relaymodel.Tool, 0, len(request.Tools))

	for i, tool := range request.Tools {
		switch strings.ToLower(strings.TrimSpace(tool.Type)) {
		case "function", "":
			if tool.Function != nil {
				updatedTools = append(updatedTools, tool)
				continue
			}
		case "mcp":
			return nil, nil, errors.New("explicit mcp tool definitions are not supported; use standard built-in tool types instead")
		default:
			requested, functionTool, matched, err := expandAliasedMCPTool(catalog, channelBlacklist, user.MCPToolBlacklist, tool.CallerType())
			if err != nil {
				return nil, nil, errors.Wrapf(err, "expand aliased mcp tool %q", tool.CallerType())
			}
			if matched {
				name := strings.ToLower(requested.Name)
				mcpNames[name] = struct{}{}
				if builtin := tooling.NormalizeBuiltinType(tool.Type); builtin != "" {
					mcpNames[builtin] = struct{}{}
				}
				registry.candidatesByName[name] = requested.Candidates
				registry.toolNameByIndex[i] = name
				registry.selectedIndex[name] = 0
				registry.limits.limitTool(name, tool.MaxUses)
				functionTool.CacheControl = tool.CacheControl
				updatedTools = append(updatedTools, functionTool)
				paramKeys := []string{}
				if functionTool.Function != nil {
					if params, ok := functionTool.Function.Parameters.(map[string]any); ok {
						for key := range params {
							paramKeys = append(paramKeys, key)
						}
					}
				}
				lg.Debug("converted tool to mcp",
					zap.String("tool", tool.Type),
					zap.Bool("has_parameters", functionTool.Function != nil && functionTool.Function.Parameters != nil),
					zap.Strings("parameter_keys", paramKeys),
				)
				continue
			}
			if tooling.NormalizeBuiltinType(tool.Type) != "" {
				updatedTools = append(updatedTools, tool)
				continue
			}
		}

		updatedTools = append(updatedTools, tool)
	}

	if len(registry.candidatesByName) == 0 {
		return nil, mcpNames, nil
	}

	request.Tools = updatedTools
	return registry, mcpNames, nil
}

type mcpResolvedRequest struct {
	Name       string
	Candidates []mcp.ToolCandidate
	Headers    map[string]string
}

// expandExplicitMCPTool expands a type=mcp tool into per-tool function tools.
func expandExplicitMCPTool(catalog *mcpToolCatalog, channelBlacklist []string, userBlacklist []string, tool relaymodel.Tool) ([]mcpResolvedRequest, []relaymodel.Tool, error) {
	if tool.ServerLabel == "" {
		return nil, nil, errors.New("mcp tool requires server_label")
	}
	server := catalog.serverByLabel[strings.ToLower(tool.ServerLabel)]
	if server == nil {
		return nil, nil, errors.Errorf("mcp server %s not found", tool.ServerLabel)
	}
	allowed := tool.AllowedTools
	if len(allowed) == 0 {
		resolvedTools, err := mcp.ResolveTools(server, catalog.toolsByServer[server.Id], channelBlacklist, userBlacklist, nil)
		if err != nil {
			return nil, nil, errors.Wrapf(err, "resolve MCP tools for server %s", tool.ServerLabel)
		}
		resolved := make([]mcpResolvedRequest, 0, len(resolvedTools))
		functionTools := make([]relaymodel.Tool, 0, len(resolvedTools))
		for _, entry := range resolvedTools {
			if !entry.Policy.Allowed || entry.Tool == nil {
				continue
			}
			candidates, err := mcp.BuildToolCandidates([]*model.MCPServer{server}, catalog.toolsByServer, channelBlacklist, userBlacklist, []string{entry.Tool.Name}, entry.Tool.Name, "")
			if err != nil {
				return nil, nil, errors.Wrapf(err, "build MCP tool candidates for %s", entry.Tool.Name)
			}
			if len(candidates) == 0 {
				continue
			}
			functionTool, err := buildFunctionToolFromMCP(candidates[0])
			if err != nil {
				return nil, nil, errors.Wrapf(err, "build function tool from MCP candidate %s", entry.Tool.Name)
			}
			resolved = append(resolved, mcpResolvedRequest{Name: entry.Tool.Name, Candidates: candidates, Headers: tool.Headers})
			functionTools = append(functionTools, functionTool)
		}
		if len(functionTools) == 0 {
			return nil, nil, errors.New("no eligible MCP tools found")
		}
		return resolved, functionTools, nil
	}

	resolved := make([]mcpResolvedRequest, 0, len(allowed))
	functionTools := make([]relaymodel.Tool, 0, len(allowed))

	for _, name := range allowed {
		candidates, err := mcp.BuildToolCandidates([]*model.MCPServer{server}, catalog.toolsByServer, channelBlacklist, userBlacklist, []string{name}, name, "")
		if err != nil {
			return nil, nil, errors.Wrapf(err, "build MCP tool candidates for %s", name)
		}
		if len(candidates) == 0 {
			return nil, nil, errors.Errorf("no eligible MCP tool found for %s", name)
		}
		functionTool, err := buildFunctionToolFromMCP(candidates[0])
		if err != nil {
			return nil, nil, errors.Wrapf(err, "build function tool from MCP candidate %s", name)
		}
		resolved = append(resolved, mcpResolvedRequest{Name: name, Candidates: candidates, Headers: tool.Headers})
		functionTools = append(functionTools, functionTool)
	}

	return resolved, functionTools, nil
}

// expandAliasedMCPTool resolves tool type aliases to MCP tools when available.
func expandAliasedMCPTool(catalog *mcpToolCatalog, channelBlacklist []string, userBlacklist []string, toolType string) (mcpResolvedRequest, relaymodel.Tool, bool, error) {
	serverLabel, toolName := splitMCPToolName(toolType)
	name := toolName
	if name == "" {
		name = strings.TrimSpace(toolType)
	}
	if name == "" {
		return mcpResolvedRequest{}, relaymodel.Tool{}, false, nil
	}

	servers := catalog.servers
	if serverLabel != "" {
		server := catalog.serverByLabel[strings.ToLower(serverLabel)]
		if server == nil {
			return mcpResolvedRequest{}, relaymodel.Tool{}, false, nil
		}
		servers = []*model.MCPServer{server}
	}

	candidates, err := mcp.BuildToolCandidates(servers, catalog.toolsByServer, channelBlacklist, userBlacklist, []string{name}, name, "")
	if err != nil {
		return mcpResolvedRequest{}, relaymodel.Tool{}, false, errors.Wrapf(err, "build MCP tool candidates for alias %s", name)
	}
	if len(candidates) == 0 {
		return mcpResolvedRequest{}, relaymodel.Tool{}, false, nil
	}
	functionTool, err := buildFunctionToolFromMCP(candidates[0])
	if err != nil {
		return mcpResolvedRequest{}, relaymodel.Tool{}, false, errors.Wrapf(err, "build function tool from MCP alias %s", name)
	}
	return mcpResolvedRequest{Name: name, Candidates: candidates}, functionTool, true, nil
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

// executeChatMCPToolLoop runs a multi-round tool execution loop for MCP tools.
func executeChatMCPToolLoop(c *gin.Context, meta *metalib.Meta, request *relaymodel.GeneralOpenAIRequest, registry *mcpToolRegistry, basePreConsumedQuota int64) (*openai.TextResponse, *relaymodel.Usage, *mcpExecutionSummary, int64, *relaymodel.ErrorWithStatusCode) {
	if request == nil || registry == nil {
		return nil, nil, nil, 0, nil
	}
	lg := gmw.GetLogger(c)
	adaptorInstance := relay.GetAdaptor(meta.APIType)
	if adaptorInstance == nil {
		return nil, nil, nil, 0, openai.ErrorWrapper(errors.New("invalid api type"), "invalid_api_type", 400)
	}
	adaptorInstance = adaptorForServerTools(meta, adaptorInstance, chatDeclaresServerTool(request))
	adaptorInstance.Init(meta)
	registry.limits.limitTotal(request.MaxToolCalls)
	tooling.StartHostedToolRounds(c)

	maxRounds := config.MCPMaxToolRounds
	if maxRounds <= 0 {
		maxRounds = 10
	}

	channelModelRatio, channelCompletionRatio := getChannelRatios(c)
	channelModelConfigs := getChannelModelConfigs(c)
	pricingAdaptor := resolvePricingAdaptor(meta)
	modelRatio := pricing.ResolveModelRatioAt(request.Model, channelModelConfigs, channelModelRatio, pricingAdaptor, meta.StartTime)
	groupRatio := c.GetFloat64(ctxkey.ChannelRatio)
	var accumulated *relaymodel.Usage
	var reported loopReportedUsage
	var incrementalCharged int64
	executedToolCalls := make(map[string]struct{})
	summary := &mcpExecutionSummary{summary: &model.ToolUsageSummary{Counts: map[string]int{}, CostByTool: map[string]int64{}}}

	for round := 0; round < maxRounds; round++ {
		prepared, preparationErr := prepareMCPChatRound(c, meta, adaptorInstance, request)
		if preparationErr != nil {
			return nil, accumulated, summary, incrementalCharged, preparationErr
		}
		quoted := preparedChatQuotaRequest(c, request)
		count := 1
		if quoted.N != nil {
			count = *quoted.N
		}
		var promptTokens int
		converted, _ := c.Get(ctxkey.ConvertedRequest)
		if _, ok := converted.(*anthropic.Request); ok {
			// Anthropic rebuilds Chat history and tools for a single completion.
			var native ClaudeMessagesRequest
			if err := json.Unmarshal(prepared, &native); err != nil {
				return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(errors.Wrap(err, "parse prepared MCP Claude prompt"), "invalid_mcp_tier_quote", 400)
			}
			var err error
			promptTokens, err = getClaudeMessagesPromptTokens(gmw.Ctx(c), &native)
			if err != nil {
				return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(err, "invalid_mcp_tier_quote", 400)
			}
			count = 1
		} else if measured, handled, apiErr := countPreparedGoogleMedia(c, meta, converted, adaptorInstance); handled {
			if apiErr != nil {
				return nil, accumulated, summary, incrementalCharged, apiErr
			}
			promptTokens = measured.PromptTokens
			meta.PromptTokens = promptTokens
		} else {
			var countErr *relaymodel.ErrorWithStatusCode
			if promptTokens, countErr = chatAdmissionPromptTokens(c, meta, request); countErr != nil {
				return nil, accumulated, summary, incrementalCharged, countErr
			}
		}
		roundQuota, reservationErr := fundMCPRound(c, meta, request.Model, promptTokens, quoted.ExplicitMaxOutputTokens(), count, prepared, accumulated, basePreConsumedQuota, incrementalCharged, round)
		if reservationErr != nil {
			return nil, accumulated, summary, incrementalCharged, reservationErr
		}
		if roundQuota > 0 {
			incrementalCharged += roundQuota
			updateMCPRequestCostProvisional(c, meta, basePreConsumedQuota+incrementalCharged)
		}

		started := time.Now().UTC()
		response, usage, respErr := doChatRequestOnce(c, meta, adaptorInstance, request, prepared)
		if respErr != nil && deferUnansweredFirstRound(c, accumulated, usage, basePreConsumedQuota+incrementalCharged) {
			return nil, nil, summary, incrementalCharged, respErr
		}
		if isNativeGoogleChannel(meta) {
			// Check each receipt before merging. A later complete audio receipt
			// must not hide a missing modality breakdown in an earlier round.
			applyNativeGoogleUsageEvidence(c, usage)
		}
		settleRoundEstimate(c, meta, request.Model, usage, promptTokens, basePreConsumedQuota+incrementalCharged, started)
		priceUnreportedRound(mcpComputeInput(meta, usage, request.Model, modelRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, pricingAdaptor))
		keepRoundsApart(c, meta, accumulated, usage, request.Model)
		if respErr != nil {
			if usage != nil {
				// Accepted work owns this round's reservation even when its receipt fails.
				if merged, mergeErr := mergeUsage(accumulated, usage); mergeErr == nil {
					accumulated = merged
				}
				accumulated = retainMCPAcceptedUsage(accumulated, "mcp_accepted_response_failed")
				return nil, accumulated, summary, incrementalCharged, respErr
			}
			if roundQuota > 0 && !firstRoundFailedAtProvider(c, accumulated) {
				billing.ReturnPreConsumedQuota(gmw.Ctx(c), roundQuota, meta.TokenId)
				incrementalCharged -= roundQuota
				updateMCPRequestCostProvisional(c, meta, basePreConsumedQuota+incrementalCharged)
			}
			return nil, accumulated, summary, incrementalCharged, respErr
		}
		merged, mergeErr := mergeUsage(accumulated, usage)
		if mergeErr != nil {
			accumulated = retainMCPAcceptedUsage(accumulated, "invalid_mcp_aggregate_after_accepted_upstream")
			return nil, accumulated, summary, incrementalCharged,
				openai.ErrorWrapper(mergeErr, "invalid_mcp_usage", 502)
		}
		accumulated = merged
		stateRoundEstimate(response, usage)
		if err := reported.countChat(response); err != nil {
			lg.Warn("the answer states the usage of its last tool round only", zap.Error(err))
		}
		updateMCPRequestCostEstimate(c, meta, accumulated, request.Model, modelRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, pricingAdaptor)

		choice, ok := firstChoice(response)
		if !ok || len(choice.Message.ToolCalls) == 0 {
			return response, accumulated, summary, incrementalCharged, nil
		}
		// An incomplete turn may still carry a syntactically complete tool call.
		// Return the original choice and its usage without running that call.
		switch strings.ToLower(strings.TrimSpace(choice.FinishReason)) {
		case "length", "max_tokens", "max_output_tokens", "content_filter", "refusal":
			return response, accumulated, summary, incrementalCharged, nil
		}

		callNames := make([]string, 0, len(choice.Message.ToolCalls))
		unmatched := make([]string, 0)
		for _, call := range choice.Message.ToolCalls {
			if call.Function == nil {
				unmatched = append(unmatched, "<nil>")
				continue
			}
			callNames = append(callNames, call.Function.Name)
			if !registry.isMCPTool(call.Function.Name) {
				unmatched = append(unmatched, call.Function.Name)
			}
		}
		lg.Debug("mcp tool calls received", zap.Strings("tool_calls", callNames), zap.Strings("unmatched_tools", unmatched))

		if request.ToolChoice == "none" {
			return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(errors.New("provider returned a tool call with tool_choice none"), "invalid_upstream_response", 502)
		}
		if !allMCPToolCalls(choice.Message.ToolCalls, registry) {
			lg.Debug("skipping mcp execution due to non-mcp tool calls")
			return response, accumulated, summary, incrementalCharged, nil
		}

		messageStart := len(request.Messages)
		request.Messages = append(request.Messages, choice.Message)
		previousCost := resolveMCPToolCostSnapshot(summary)
		results, execErr := executeMCPToolCalls(c, registry, choice.Message.ToolCalls, executedToolCalls, summary)
		// Calls that ran are paid for even when a later one of the turn failed.
		accumulated = applyMCPToolCostDelta(accumulated, previousCost, summary)
		if execErr != nil {
			var schemaErr *mcpToolSchemaMismatchError
			if errors.As(execErr, &schemaErr) {
				if registry.setSelectedCandidate(schemaErr.ToolName, schemaErr.CandidateIndex) {
					if rebuildErr := registry.rebuildRequestTools(request); rebuildErr != nil {
						return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(rebuildErr, "mcp_tool_rebuild_failed", 500)
					}
					request.Messages = request.Messages[:messageStart]
					for _, callID := range schemaErr.CallIDs {
						delete(executedToolCalls, callID)
					}
					lg.Debug("mcp tool schema mismatch triggers upstream retry",
						zap.String("tool", schemaErr.ToolName),
						zap.Int("candidate_index", schemaErr.CandidateIndex),
					)
					continue
				}
			}
			return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(execErr, "mcp_tool_call_failed", 500)
		}
		updateMCPRequestCostEstimate(c, meta, accumulated, request.Model, modelRatio, channelModelRatio, groupRatio, channelModelConfigs, channelCompletionRatio, pricingAdaptor)
		if len(results) == 0 {
			return response, accumulated, summary, incrementalCharged, nil
		}
		request.Messages = append(request.Messages, results...)
		if registry.discoveryNames != nil {
			// The first successful round fulfilled the forced choice. Requiring
			// another call would prevent the model from answering.
			request.ToolChoice = nil
		} else {
			if len(choice.Message.WebSearchCalls) > 0 {
				callNames = append(callNames, tooling.BuiltinWebSearch) // Claude ran it
			}
			request.ToolChoice = releaseChatToolChoice(request.ToolChoice, callNames)
		}
		lg.Debug("mcp tool round completed", zap.Int("round", round+1))
	}

	return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(errors.New("mcp tool rounds exceeded"), "mcp_tool_rounds_exceeded", 400)
}

// doChatRequestOnce executes one upstream chat request and captures the response.
func doChatRequestOnce(c *gin.Context, meta *metalib.Meta, adaptorInstance adaptor.Adaptor, request *relaymodel.GeneralOpenAIRequest, preparedBody ...[]byte) (*openai.TextResponse, *relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	logMCPRequestToolSchemas(c, request)
	var jsonData []byte
	if len(preparedBody) > 0 && len(preparedBody[0]) > 0 {
		jsonData = preparedBody[0]
	} else {
		var prepErr *relaymodel.ErrorWithStatusCode
		jsonData, prepErr = prepareMCPChatRound(c, meta, adaptorInstance, request)
		if prepErr != nil {
			return nil, nil, prepErr
		}
	}
	resp, unanswered, err := dispatchMCPRound(c, adaptorInstance, meta, strings.NewReader(string(jsonData)))
	if err != nil {
		return nil, unanswered, wrapDoRequestError(err)
	}
	if isErrorHappened(meta, resp) {
		// A provider error carrying a usage receipt is accepted, paid work for
		// this round; the loop retains it instead of refunding the round.
		paid := paidUpstreamErrorUsage(c, meta, adaptorInstance, resp)
		if paid == nil {
			recordRoundError(c, resp.StatusCode)
		}
		return nil, paid, RelayErrorHandlerWithContext(c, resp)
	}

	origWriter := c.Writer
	capture := newResponseCaptureWriter(origWriter)
	c.Writer = capture
	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	tooling.ObserveHostedTools(c, meta, resp)
	answer := observeAnswer(meta, resp)
	usage, respErr := adaptorInstance.DoResponse(c, resp, meta)
	tooling.FinishHostedToolRound(c, meta)
	answer.attach(c, meta, usage)
	c.Writer = origWriter
	if respErr != nil {
		if anthropic.IsAdmissionRejection(respErr) || awsutils.IsAdmissionRejection(respErr) {
			return nil, nil, respErr
		}
		return nil, retainMCPAcceptedUsage(usage, "mcp_accepted_response_failed"), respErr
	}
	if usage == nil {
		usage = retainMCPAcceptedUsage(nil, "mcp_accepted_response_missing_usage")
		answer.attach(c, meta, usage)
	}

	var parsed openai.TextResponse
	if err := json.Unmarshal(capture.BodyBytes(), &parsed); err != nil {
		return nil, retainMCPAcceptedUsage(usage, "mcp_accepted_response_invalid_body"), openai.ErrorWrapper(err, "parse_chat_response_failed", 500)
	}
	if len(parsed.Choices) > 0 {
		choice := parsed.Choices[0]
		toolNames := make([]string, 0, len(choice.Message.ToolCalls))
		for _, call := range choice.Message.ToolCalls {
			if call.Function == nil {
				toolNames = append(toolNames, "<nil>")
				continue
			}
			toolNames = append(toolNames, call.Function.Name)
		}
		lg := gmw.GetLogger(c)
		lg.Debug("upstream tool calls parsed", zap.Strings("tool_calls", toolNames))
	}
	return &parsed, usage, nil
}

// logMCPRequestToolSchemas records MCP tool schema presence before upstream dispatch.
func logMCPRequestToolSchemas(c *gin.Context, request *relaymodel.GeneralOpenAIRequest) {
	if c == nil || request == nil || len(request.Tools) == 0 {
		return
	}
	lg := gmw.GetLogger(c)
	entries := make([]zap.Field, 0, len(request.Tools))
	for idx, tool := range request.Tools {
		if tool.Function == nil {
			entries = append(entries, zap.Bool("tool_"+strconv.Itoa(idx)+"_has_function", false))
			entries = append(entries, zap.String("tool_"+strconv.Itoa(idx)+"_type", tool.Type))
			continue
		}
		params, _ := tool.Function.Parameters.(map[string]any)
		paramKeys := make([]string, 0, len(params))
		for key := range params {
			paramKeys = append(paramKeys, key)
		}
		entries = append(entries,
			zap.String("tool_"+strconv.Itoa(idx)+"_type", tool.Type),
			zap.String("tool_"+strconv.Itoa(idx)+"_name", tool.Function.Name),
			zap.Bool("tool_"+strconv.Itoa(idx)+"_has_parameters", tool.Function.Parameters != nil),
			zap.Strings("tool_"+strconv.Itoa(idx)+"_parameter_keys", paramKeys),
		)
	}
	lg.Debug("mcp tool schema snapshot", entries...)
}

// firstChoice returns the first chat choice when available.
func firstChoice(response *openai.TextResponse) (openai.TextResponseChoice, bool) {
	if response == nil || len(response.Choices) == 0 {
		return openai.TextResponseChoice{}, false
	}
	return response.Choices[0], true
}

// allMCPToolCalls checks if all tool calls are registered MCP tools.
func allMCPToolCalls(calls []relaymodel.Tool, registry *mcpToolRegistry) bool {
	if registry == nil {
		return false
	}
	for _, call := range calls {
		if call.Function == nil || call.Function.Name == "" {
			return false
		}
		if !registry.isMCPTool(call.Function.Name) {
			return false
		}
	}
	return true
}

// executeMCPToolCalls invokes MCP tools and returns tool result messages.
func executeMCPToolCalls(c *gin.Context, registry *mcpToolRegistry, calls []relaymodel.Tool, executed map[string]struct{}, summary *mcpExecutionSummary) ([]relaymodel.Message, error) {
	results := make([]relaymodel.Message, 0, len(calls))
	lg := gmw.GetLogger(c)
	for _, call := range calls {
		if call.Function == nil {
			continue
		}
		callID := strings.TrimSpace(call.Id)
		if callID != "" {
			if _, exists := executed[callID]; exists {
				continue
			}
			executed[callID] = struct{}{}
		}
		name := registry.catalogName(call.Function.Name)
		nameKey := strings.ToLower(name)
		candidates := registry.candidatesByName[nameKey]
		if len(candidates) == 0 {
			continue
		}
		if !registry.limits.take(nameKey) {
			lg.Debug("mcp tool call skipped: the caller's limit is used up", zap.String("tool", name))
			results = append(results, relaymodel.Message{Role: "tool", ToolCallId: call.Id, Content: toolCallLimitReached})
			continue
		}
		args, err := parseToolArguments(call.Function.Arguments)
		if err != nil {
			return nil, errors.Wrap(err, "parse tool arguments")
		}

		startIndex := registry.selectedCandidateIndex(nameKey)
		selected, result, err := callMCPToolWithFallback(c, registry, nameKey, args, candidates, startIndex, []string{callID})
		if err != nil {
			registry.limits.release(nameKey) // a schema mismatch repeats the call
			return nil, errors.Wrapf(err, "call mcp tool %q with fallback", name)
		}
		msg, err := buildToolResultMessage(call.Id, result)
		if err != nil {
			return nil, errors.Wrap(err, "build tool result message")
		}
		results = append(results, msg)
		recordMCPToolUsage(summary, selected, name)
		lg.Debug("mcp tool call completed",
			zap.String("tool", name),
			zap.Int("server_id", selected.ServerID),
			zap.String("server_label", selected.ServerLabel),
		)
	}
	return results, nil
}

// prepareMCPChatRound converts and serializes one Chat round before its
// allowance is reserved. Parameters: c stores the actual converted output limit,
// meta selects the provider, adaptorInstance performs the conversion, and request
// is the canonical round. Returns: exact provider bytes or a preparation error;
// dispatch reuses the bytes without repeating conversion.
func prepareMCPChatRound(c *gin.Context, meta *metalib.Meta, adaptorInstance adaptor.Adaptor, request *relaymodel.GeneralOpenAIRequest) ([]byte, *relaymodel.ErrorWithStatusCode) {
	scopeChatRequestForDestination(c, meta, request)
	typedTools := tooling.CollectTypedTools(request.Tools, request.Messages...)
	converted, err := adaptorInstance.ConvertRequest(c, meta.Mode, request)
	if err != nil {
		return nil, wrapConvertRequestError(err)
	}
	converted = scopeReplayedReasoning(c, meta, sanitizeConvertedChatFields(converted))
	c.Set(ctxkey.ConvertedRequest, converted)
	body, err := json.Marshal(converted)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "marshal_converted_request_failed", 500)
	}
	if err := typedTools.Require(body); err != nil {
		return nil, wrapConvertRequestError(err)
	}
	if body, err = applyClientPromptCacheOptions(c, meta, body); err != nil {
		return nil, wrapConvertRequestError(err)
	}
	if body, err = applyAttemptFields(meta, body); err != nil {
		return nil, openai.ErrorWrapper(err, "marshal_converted_request_failed", 500)
	}
	recordStatedServiceTier(meta, body)
	return body, nil
}
