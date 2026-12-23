package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
	"github.com/Laisky/one-api/relay/tooling"
)

// buildClaudeToolsForMCP converts Claude tool definitions into OpenAI-style tools for MCP matching.
func buildClaudeToolsForMCP(request *ClaudeMessagesRequest) []relaymodel.Tool {
	if request == nil || len(request.Tools) == 0 {
		return nil
	}
	tools := make([]relaymodel.Tool, 0, len(request.Tools))
	for _, claudeTool := range request.Tools {
		toolType := strings.TrimSpace(claudeTool.Type)
		if toolType != "" && claudeTool.InputSchema == nil {
			tools = append(tools, relaymodel.Tool{Type: toolType, MaxUses: claudeTool.MaxUses})
			continue
		}
		parameters, ok := claudeTool.InputSchema.(map[string]any)
		if !ok {
			parameters = map[string]any{}
		}
		tools = append(tools, relaymodel.Tool{
			Type: "function",
			Function: &relaymodel.Function{
				Name:        claudeTool.Name,
				Description: claudeTool.Description,
				Parameters:  parameters,
			},
		})
	}
	return tools
}

// detectClaudeMCPTools returns a converted request and MCP registry when Claude tools match MCP tools.
func detectClaudeMCPTools(c *gin.Context, meta *metalib.Meta, request *ClaudeMessagesRequest, adaptorInstance adaptor.Adaptor) (*mcpToolRegistry, map[string]struct{}, *relaymodel.GeneralOpenAIRequest, error) {
	if request == nil {
		return nil, nil, nil, nil
	}
	channelRecord := claudeChannelRecord(c)

	probe := &relaymodel.GeneralOpenAIRequest{Model: request.Model, Tools: buildClaudeToolsForMCP(request)}
	registry, mcpToolNames, regErr := expandMCPBuiltinsInChatRequest(c, meta, channelRecord, adaptorInstance, probe)
	if regErr != nil || registry == nil {
		return nil, nil, nil, errors.Wrap(regErr, "expand MCP builtins in probe request")
	}

	converted, err := convertClaudeMCPChatRequest(c, meta, request)
	if err != nil {
		return nil, nil, nil, errors.Wrap(err, "convert Claude request for MCP chat")
	}
	registry, mcpToolNames, regErr = expandMCPBuiltinsInChatRequest(c, meta, channelRecord, adaptorInstance, converted)
	if regErr != nil || registry == nil {
		return nil, nil, nil, errors.Wrap(regErr, "expand MCP builtins in converted request")
	}
	return registry, mcpToolNames, converted, nil
}

// convertClaudeMCPChatRequest retains the controls understood by the actual
// provider that will execute the internal Chat rounds.
func convertClaudeMCPChatRequest(c *gin.Context, meta *metalib.Meta, request *ClaudeMessagesRequest) (*relaymodel.GeneralOpenAIRequest, error) {
	if meta.ChannelType == channeltype.Gemini ||
		(meta.ChannelType == channeltype.VertextAI && vertexai.UsesNativeGemini(meta.ActualModelName)) {
		return gemini.ConvertClaudeToNativeChatForMCP(c, request)
	}
	converted, err := openai_compatible.ConvertClaudeRequest(c, request)
	if err != nil {
		return nil, errors.Wrap(err, "convert Claude request to OpenAI format")
	}
	chat, ok := converted.(*relaymodel.GeneralOpenAIRequest)
	if !ok || chat == nil {
		return nil, errors.New("converted Claude request is not OpenAI request")
	}
	return chat, nil
}

// renderClaudeMessagesFromChatResponse sends the Chat answer of a gateway tool loop to a
// Messages client. Parameters: c owns the client response, response is the answer and
// stream sends it as the events of a Messages stream. Returns: a conversion or delivery error.
func renderClaudeMessagesFromChatResponse(c *gin.Context, response *openai.TextResponse, stream bool) *relaymodel.ErrorWithStatusCode {
	if response == nil {
		return openai.ErrorWrapper(errors.New("chat response is nil"), "convert_response_failed", http.StatusInternalServerError)
	}
	payload, err := json.Marshal(response)
	if err != nil {
		return openai.ErrorWrapper(err, "marshal_chat_response_failed", http.StatusInternalServerError)
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(payload)),
	}
	converted, errResp := openai_compatible.ConvertOpenAIResponseToClaudeResponse(c, resp)
	if errResp != nil {
		return errResp
	}
	defer converted.Body.Close()
	body, err := io.ReadAll(converted.Body)
	if err != nil {
		return openai.ErrorWrapper(err, "read_converted_response_failed", http.StatusInternalServerError)
	}
	if err = writeClaudeMessage(c, body, stream); err != nil {
		return openai.ErrorWrapper(err, "write_converted_response_failed", http.StatusInternalServerError)
	}
	return nil
}

// claudeMCPRoutePlan records which execution branch and request will be used.
// Planning never dispatches or reserves quota; it can safely run before
// provider capability admission even when endpoint overrides differ by mode.
type claudeMCPRoutePlan struct {
	// native runs the rounds in the Messages format of a Claude upstream; registry
	// and request run them as Chat for every other provider.
	native   *mcpToolRegistry
	registry *mcpToolRegistry
	names    map[string]struct{}
	request  *relaymodel.GeneralOpenAIRequest
}

// runNative answers request in rounds of the Messages format. Every round is buffered, and
// the caller sends the final message as the client asked. Its results are those of
// executeClaudeToolSearchMCPLoop.
func (plan *claudeMCPRoutePlan) runNative(c *gin.Context, meta *metalib.Meta, request *ClaudeMessagesRequest, provider adaptor.Adaptor, hold int64) (*anthropic.Response, *relaymodel.Usage, *model.ToolUsageSummary, int64, *relaymodel.ErrorWithStatusCode) {
	buffered, stream := false, meta.IsStream
	defer func() { meta.IsStream = stream }()
	request.Stream, meta.IsStream = &buffered, false
	return executeClaudeToolSearchMCPLoop(c, meta, request, plan.native, provider, hold)
}

// runChat answers the request in Chat rounds, buffered like those of runNative. The mode of
// the Messages route is back in place when it returns. Its results are those of
// executeChatMCPToolLoop.
func (plan *claudeMCPRoutePlan) runChat(c *gin.Context, meta *metalib.Meta, hold int64) (*openai.TextResponse, *relaymodel.Usage, *model.ToolUsageSummary, int64, *relaymodel.ErrorWithStatusCode) {
	plan.request.ToolChoice = normalizeChatToolChoiceForMCP(plan.request.ToolChoice, plan.names)
	plan.request.Stream, plan.request.StreamOptions = false, nil
	mode, stream := meta.Mode, meta.IsStream
	native, conversion := c.GetBool(ctxkey.ClaudeMessagesNative), c.GetBool(ctxkey.ClaudeMessagesConversion)
	defer func() {
		meta.Mode, meta.IsStream = mode, stream
		c.Set(ctxkey.ClaudeMessagesNative, native)
		c.Set(ctxkey.ClaudeMessagesConversion, conversion)
	}()
	meta.Mode, meta.IsStream = relaymode.ChatCompletions, false
	c.Set(ctxkey.ClaudeMessagesNative, false)
	c.Set(ctxkey.ClaudeMessagesConversion, false)
	return executeChatMCPToolLoop(c, meta, plan.request, plan.registry, hold)
}

// planClaudeMCPRoute performs the same MCP discovery formerly done only after
// quota reservation. A locally populated Tool Search catalog takes precedence
// over ordinary MCP aliases; non-native routes receive the catalog eagerly.
func planClaudeMCPRoute(c *gin.Context, meta *metalib.Meta, request *ClaudeMessagesRequest, provider adaptor.Adaptor) (*claudeMCPRoutePlan, *relaymodel.ErrorWithStatusCode) {
	plan := &claudeMCPRoutePlan{}
	if request == nil || len(request.Tools) == 0 {
		return plan, nil
	}
	if c.GetBool(ctxkey.ClaudeDirectPassthrough) && responseFallbackLowersToClaude(meta) {
		return planNativeClaudeMCPRoute(c, meta, request, provider)
	}
	if hasToolSearchInClaudeRequest(request) && !meta.IsStream {
		registry, err := injectDeferredMCPToolsForToolSearch(c, request)
		if err != nil {
			return nil, openai.ErrorWrapper(err, "tool_search_mcp_inject_failed", http.StatusInternalServerError)
		}
		if registry != nil && len(registry.candidatesByName) != 0 {
			if c.GetBool(ctxkey.ClaudeDirectPassthrough) {
				plan.native = registry
				return plan, nil
			}
			return planConvertedClaudeDiscovery(c, meta, request, registry)
		}
	}
	registry, names, converted, err := detectClaudeMCPTools(c, meta, request, provider)
	if err != nil {
		return nil, openai.ErrorWrapper(err, "mcp_tool_registry_failed", http.StatusBadRequest)
	}
	plan.registry, plan.names, plan.request = registry, names, converted
	return plan, nil
}

// planConvertedClaudeDiscovery replaces discovery with eager functions for the
// selected Chat adaptor. It keeps only authorized catalog slots under gateway
// ownership and returns a plan for the ordinary Chat MCP executor.
func planConvertedClaudeDiscovery(c *gin.Context, meta *metalib.Meta, request *ClaudeMessagesRequest, registry *mcpToolRegistry) (*claudeMCPRoutePlan, *relaymodel.ErrorWithStatusCode) {
	request.Tools = slices.DeleteFunc(request.Tools, func(tool relaymodel.ClaudeTool) bool {
		return isToolSearchType(strings.ToLower(strings.TrimSpace(tool.Type))) ||
			(tool.TrustedDeferredLoading && !registry.isMCPTool(tool.Name))
	})
	registry.toolNameByIndex = make(map[int]string, len(registry.candidatesByName))
	for i := range request.Tools {
		tool := &request.Tools[i]
		if !tool.TrustedDeferredLoading {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(tool.Name))
		registry.toolNameByIndex[i] = name
		// Use the selected server's schema even when several servers offer
		// the same name. Converted providers charge for the eager schema.
		fn, err := buildFunctionToolFromMCP(registry.candidatesByName[name][0])
		if err != nil {
			return nil, openai.ErrorWrapper(errors.Wrap(err, "build discovered MCP function"), "mcp_tool_registry_failed", http.StatusBadRequest)
		}
		*tool = relaymodel.ClaudeTool{Name: fn.Function.Name, Description: fn.Function.Description, InputSchema: fn.Function.Parameters}
	}
	toolnamesafe.ReserveClaudeToolNames(c, request.Tools)
	chat, err := convertClaudeMCPChatRequest(c, meta, request)
	if err != nil {
		return nil, wrapConvertRequestError(err)
	}
	if err := registry.bindDiscoveryNames(c, request, chat); err != nil {
		return nil, wrapConvertRequestError(err)
	}
	registry.originalTools = slices.Clone(chat.Tools)
	return &claudeMCPRoutePlan{
		registry: registry, request: chat,
		names: map[string]struct{}{tooling.BuiltinToolSearch: {}},
	}, nil
}

// bindDiscoveryNames binds only eligible local slots from source to the actual
// Chat declarations. It rejects ambiguous or missing targets before funding.
// Some adaptors restore the name before the loop, others return the wire name.
func (r *mcpToolRegistry) bindDiscoveryNames(c *gin.Context, source *ClaudeMessagesRequest, chat *relaymodel.GeneralOpenAIRequest) error {
	if len(chat.Tools) != len(source.Tools) {
		return errors.New("validation failed: conversion did not retain the MCP catalog")
	}
	r.discoveryNames = make(map[string]string)
	if chat.ToolChoice == "none" {
		return nil
	}
	var target string
	if choice, named := source.ToolChoice.(map[string]any); named && chat.ToolChoice != "auto" && chat.ToolChoice != "required" {
		target, _ = choice["name"].(string)
		if fn, ok := choice["function"].(map[string]any); ok {
			target, _ = fn["name"].(string)
		}
		if target == "" {
			return errors.New("validation failed: invalid tool_choice for converted discovery")
		}
	}
	found := target == ""
	for i, tool := range chat.Tools {
		if tool.Function == nil {
			continue
		}
		wire := tool.Function.Name
		original := source.Tools[i].Name
		if wire == "" || toolnamesafe.RestoreToolName(c, wire) != original {
			return errors.New("validation failed: ambiguous converted discovery function name")
		}
		if target != "" && original != target {
			continue
		}
		found = true
		if _, owned := r.toolNameByIndex[i]; owned {
			r.discoveryNames[wire] = original
			r.discoveryNames[original] = original
		}
	}
	if !found {
		return errors.New("validation failed: tool_choice targets a function unavailable after discovery conversion")
	}
	return nil
}
