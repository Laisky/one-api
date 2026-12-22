package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing"
	"github.com/Laisky/one-api/relay/mcp"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// claudeToolSearchMCPRegistry shares candidate ownership and fallback selection
// with Chat while native Messages keeps its own deferred wire format.
type claudeToolSearchMCPRegistry = mcpToolRegistry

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
func injectDeferredMCPToolsForToolSearch(c *gin.Context, request *ClaudeMessagesRequest) (*claudeToolSearchMCPRegistry, error) {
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

	registry := &claudeToolSearchMCPRegistry{
		candidatesByName: make(map[string][]mcp.ToolCandidate),
		requestHeaders:   make(map[string]map[string]string),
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

// executeClaudeToolSearchMCPLoop runs a Claude-native multi-round tool execution loop
// for requests whose tools the gateway runs, whether the request names them or its
// tool search can discover them.
func executeClaudeToolSearchMCPLoop(
	c *gin.Context,
	meta *metalib.Meta,
	request *ClaudeMessagesRequest,
	registry *claudeToolSearchMCPRegistry,
	adaptorInstance adaptor.Adaptor,
	preConsumedQuota int64,
) (*anthropic.Response, *relaymodel.Usage, *mcpExecutionSummary, int64, *relaymodel.ErrorWithStatusCode) {
	if request == nil || registry == nil {
		return nil, nil, nil, 0, nil
	}
	// A converted provider cannot honor native deferred-schema admission.
	// Keep the provider hint, but revoke internal trust before every round quote.
	if !c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		for i := range request.Tools {
			request.Tools[i].TrustedDeferredLoading = false
		}
	}
	lg := gmw.GetLogger(c)
	var nativeWire *claudeNativeLoopWire
	if c.GetBool(ctxkey.ClaudeDirectPassthrough) {
		var wireErr error
		nativeWire, wireErr = newClaudeNativeLoopWire(c)
		if wireErr != nil {
			return nil, nil, nil, 0, openai.ErrorWrapper(wireErr, "invalid_claude_mcp_wire", http.StatusBadRequest)
		}
		if wireErr = nativeWire.adopt(request, registry); wireErr != nil {
			return nil, nil, nil, 0, openai.ErrorWrapper(wireErr, "invalid_claude_mcp_wire", http.StatusBadRequest)
		}
	}

	maxRounds := config.MCPMaxToolRounds
	if maxRounds <= 0 {
		maxRounds = 10
	}

	var accumulated *relaymodel.Usage
	var reported loopReportedUsage
	var incrementalCharged int64
	executedToolCalls := make(map[string]struct{})
	summary := &mcpExecutionSummary{summary: &model.ToolUsageSummary{
		Counts:     map[string]int{},
		CostByTool: map[string]int64{},
	}}

	for round := 0; round < maxRounds; round++ {
		var prepared []byte
		if nativeWire != nil {
			var wireErr error
			if prepared, wireErr = nativeWire.prepare(request); wireErr == nil {
				prepared, wireErr = applyModelChoice(meta, prepared)
			}
			if wireErr != nil {
				return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(wireErr, "invalid_claude_mcp_wire", http.StatusBadRequest)
			}
		}
		// Pre-consume quota for this round
		promptTokens, quoteErr := getClaudeMessagesPromptTokens(gmw.Ctx(c), request)
		if quoteErr != nil {
			return nil, accumulated, summary, incrementalCharged,
				openai.ErrorWrapper(quoteErr, "invalid_claude_prompt_quote", 400)
		}
		if len(prepared) == 0 {
			var marshalErr error
			prepared, marshalErr = json.Marshal(request)
			if marshalErr != nil {
				return nil, accumulated, summary, incrementalCharged, openai.ErrorWrapper(marshalErr, "marshal_claude_request_failed", 500)
			}
		}
		roundQuota, reservationErr := fundMCPRound(c, meta, request.Model, promptTokens, request.MaxTokens, 1, prepared, accumulated, preConsumedQuota, incrementalCharged, round)
		if reservationErr != nil {
			return nil, accumulated, summary, incrementalCharged, reservationErr
		}
		if roundQuota > 0 {
			incrementalCharged += roundQuota
			updateMCPRequestCostProvisional(c, meta, preConsumedQuota+incrementalCharged)
		}

		// Send request to upstream
		claudeResp, usage, respErr := doClaudeRequestOnce(c, meta, adaptorInstance, request, prepared)
		if respErr != nil && deferUnansweredFirstRound(c, accumulated, usage, preConsumedQuota+incrementalCharged) {
			return nil, nil, summary, incrementalCharged, respErr
		}
		attachAnsweringModels(c, meta, usage, claudeAnswerModels(claudeResp))
		keepRoundsApart(c, meta, accumulated, usage, request.Model)
		if respErr != nil {
			if usage != nil {
				// Accepted work with an incomplete receipt keeps this round's hold.
				// A failed merge must not replace earlier valid billing evidence.
				merged, mergeErr := mergeUsage(accumulated, usage)
				if mergeErr == nil {
					accumulated = merged
				}
				accumulated = retainMCPAcceptedUsage(accumulated, "incomplete_claude_mcp_usage_after_accepted_upstream")
			} else if roundQuota > 0 && !firstRoundFailedAtProvider(c, accumulated) {
				billing.ReturnPreConsumedQuota(gmw.Ctx(c), roundQuota, meta.TokenId)
				incrementalCharged -= roundQuota
				updateMCPRequestCostProvisional(c, meta, preConsumedQuota+incrementalCharged)
			}
			return nil, accumulated, summary, incrementalCharged, respErr
		}
		mergedUsage, mergeErr := mergeUsage(accumulated, usage)
		if mergeErr != nil {
			accumulated = retainMCPAcceptedUsage(accumulated, "invalid_claude_mcp_aggregate_after_accepted_upstream")
			return nil, accumulated, summary, incrementalCharged,
				openai.ErrorWrapper(mergeErr, "invalid_mcp_usage", http.StatusBadGateway)
		}
		accumulated = mergedUsage
		if err := reported.countClaude(claudeResp); err != nil {
			lg.Warn("the answer states the usage of its last tool round only", zap.Error(err))
		}

		if nativeWire == nil && claudeTurnHasOpaqueState(claudeResp) {
			return nil, accumulated, summary, incrementalCharged,
				openai.ErrorWrapper(errors.New("opaque Claude MCP state requires native passthrough"), "claude_mcp_state_not_portable", http.StatusBadRequest)
		}
		// Inspect the whole parallel turn before running any gateway-owned call.
		// Mixed ownership yields intact to the client; no partial effects occur.
		if claudeTurnHasClientToolCalls(claudeResp, registry) {
			return claudeResp, accumulated, summary, incrementalCharged, nil
		}
		// Check if response has MCP tool calls
		mcpToolCalls, toolInputErr := extractMCPToolCallsChecked(claudeResp, registry)
		if toolInputErr != nil {
			return nil, accumulated, summary, incrementalCharged,
				openai.ErrorWrapper(toolInputErr, "invalid_claude_mcp_tool_input", http.StatusBadGateway)
		}
		if len(mcpToolCalls) == 0 {
			// No MCP tool calls - return response as-is
			return claudeResp, accumulated, summary, incrementalCharged, nil
		}

		lg.Debug("claude tool search MCP tool calls detected",
			zap.Int("round", round+1),
			zap.Int("mcp_tool_calls", len(mcpToolCalls)),
		)

		assistantMessage, reconstructionErr := buildClaudeAssistantMessageChecked(claudeResp)
		if reconstructionErr != nil {
			return nil, accumulated, summary, incrementalCharged,
				openai.ErrorWrapper(reconstructionErr, "claude_mcp_content_failed", http.StatusBadGateway)
		}
		// Execute MCP tool calls
		previousCost := resolveMCPToolCostSnapshot(summary)
		toolResults, execErr := executeClaudeMCPToolCalls(c, registry, mcpToolCalls, executedToolCalls, summary)
		// Calls that ran are paid for even when a later one of the turn failed.
		accumulated = applyMCPToolCostDelta(accumulated, previousCost, summary)
		if execErr != nil {
			again, offerErr := registry.offerNextClaudeSchema(request, execErr, executedToolCalls)
			if offerErr != nil {
				return nil, accumulated, summary, incrementalCharged,
					openai.ErrorWrapper(offerErr, "mcp_tool_rebuild_failed", 500)
			}
			if again {
				lg.Debug("claude MCP arguments need the schema of the next server", zap.Int("round", round+1))
				continue
			}
			return nil, accumulated, summary, incrementalCharged,
				openai.ErrorWrapper(execErr, "tool_search_mcp_call_failed", 500)
		}

		// Build continuation: add assistant response and tool results to messages
		request.Messages = append(request.Messages, assistantMessage)
		request.Messages = append(request.Messages, buildClaudeToolResultMessage(claudeResp, toolResults)...)
		request.ToolChoice = releaseClaudeToolChoice(request.ToolChoice, mcpToolCalls)

		lg.Debug("claude tool search MCP round completed", zap.Int("round", round+1))
	}

	code := "mcp_tool_rounds_exceeded"
	if hasToolSearchInClaudeRequest(request) {
		code = "tool_search_mcp_rounds_exceeded"
	}
	return nil, accumulated, summary, incrementalCharged,
		openai.ErrorWrapper(errors.New("MCP tool rounds exceeded"), code, 400)
}

// doClaudeRequestOnce sends a single Claude Messages request to upstream and parses the response.
func doClaudeRequestOnce(
	c *gin.Context,
	meta *metalib.Meta,
	adaptorInstance adaptor.Adaptor,
	request *ClaudeMessagesRequest,
	preparedBody ...[]byte,
) (*anthropic.Response, *relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	lg := gmw.GetLogger(c)

	// Tier admission already serialized the exact round sent to the provider.
	var requestBytes []byte
	if len(preparedBody) > 0 && len(preparedBody[0]) > 0 {
		requestBytes = preparedBody[0]
	} else {
		var err error
		requestBytes, err = json.Marshal(request)
		if err != nil {
			return nil, nil, openai.ErrorWrapper(err, "marshal_claude_request_failed", 500)
		}
	}

	// Do the upstream request
	resp, unanswered, err := dispatchMCPRound(c, adaptorInstance, meta, bytes.NewReader(requestBytes))
	if err != nil {
		if refusal, ok := unbillableRequestControlError(err); ok {
			return nil, nil, refusal
		}
		return nil, unanswered, openai.ErrorWrapper(err, "do_claude_request_failed", 500)
	}
	if resp == nil {
		// An SDK-backed provider is called while its response is read.
		body, usage, respErr := receiveClaudeSDKRound(c, meta, adaptorInstance)
		if respErr != nil {
			return nil, usage, respErr
		}
		var claudeResp anthropic.Response
		if err := json.Unmarshal(body, &claudeResp); err != nil {
			return nil, retainMCPAcceptedUsage(usage, "incomplete_claude_mcp_usage_after_accepted_upstream"), openai.ErrorWrapper(err, "parse_claude_response_failed", 500)
		}
		claudeResp.Received = body
		return &claudeResp, usage, nil
	}

	if resp.StatusCode != http.StatusOK {
		if replay := claudeReplayWithoutThinking(c, resp, request, requestBytes); replay != nil {
			return doClaudeRequestOnce(c, meta, adaptorInstance, request, replay)
		}
		paid := paidUpstreamErrorUsage(c, meta, adaptorInstance, resp)
		if paid == nil {
			recordRoundError(c, resp.StatusCode)
		}
		return nil, paid, RelayErrorHandlerWithContext(c, resp)
	}

	// Bound the accepted provider body before lossless DTOs retain snapshots.
	if resp.Body == nil {
		return nil, retainMCPAcceptedUsage(nil, "incomplete_claude_mcp_usage_after_accepted_upstream"), openai.ErrorWrapper(errors.New("missing Claude MCP response body"), "read_claude_response_failed", http.StatusBadGateway)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxClaudeMCPLoopBody+1))
	closeErr := resp.Body.Close()
	if err != nil {
		return nil, retainMCPAcceptedUsage(nil, "incomplete_claude_mcp_usage_after_accepted_upstream"), openai.ErrorWrapper(err, "read_claude_response_failed", http.StatusBadGateway)
	}
	if len(body) > maxClaudeMCPLoopBody {
		return nil, retainMCPAcceptedUsage(nil, "incomplete_claude_mcp_usage_after_accepted_upstream"), openai.ErrorWrapper(errors.New("Claude MCP response exceeds 32 MiB limit"), "claude_mcp_response_too_large", http.StatusBadGateway)
	}

	if rejection := anthropic.ParseClaudeMessageAdmissionRejection(body, resp.StatusCode, closeErr); rejection != nil {
		return nil, nil, rejection
	}
	if closeErr != nil {
		return nil, retainMCPAcceptedUsage(nil, "incomplete_claude_mcp_usage_after_accepted_upstream"),
			openai.ErrorWrapper(closeErr, "read_claude_response_failed", http.StatusBadGateway)
	}

	var claudeResp anthropic.Response
	if err := json.Unmarshal(body, &claudeResp); err != nil {
		return nil, retainMCPAcceptedUsage(nil, "incomplete_claude_mcp_usage_after_accepted_upstream"), openai.ErrorWrapper(err, "parse_claude_response_failed", 500)
	}
	claudeResp.Received = body
	if err := anthropic.RecordServerToolUseFromJSON(c, body); err != nil {
		lg.Warn("malformed Claude server tool receipt in tool search round; billing observed invocations", zap.Error(err))
	}

	usage, usageErr := anthropic.ParseClaudeMessageUsage(c, body)
	if usageErr != nil {
		return nil, retainMCPAcceptedUsage(nil, "incomplete_claude_mcp_usage_after_accepted_upstream"), openai.ErrorWrapper(usageErr, "invalid_claude_mcp_usage", http.StatusBadGateway)
	}

	lg.Debug("claude tool search upstream response",
		zap.String("stop_reason", stringPtrValue(claudeResp.StopReason)),
		zap.Int("content_blocks", len(claudeResp.Content)),
		zap.Int("input_tokens", claudeResp.Usage.InputTokens),
		zap.Int("output_tokens", claudeResp.Usage.OutputTokens),
	)

	return &claudeResp, usage, nil
}

// claudeMCPToolCall represents a tool_use block from a Claude response that targets an MCP tool.
type claudeMCPToolCall struct {
	ID    string
	Name  string
	Input map[string]any
}

// extractMCPToolCalls finds tool_use content blocks in the Claude response that reference MCP tools.
func extractMCPToolCalls(resp *anthropic.Response, registry *claudeToolSearchMCPRegistry) []claudeMCPToolCall {
	calls, _ := extractMCPToolCallsChecked(resp, registry)
	return calls
}

// extractMCPToolCallsChecked decodes exact argument tokens only at the execution boundary.
func extractMCPToolCallsChecked(resp *anthropic.Response, registry *claudeToolSearchMCPRegistry) ([]claudeMCPToolCall, error) {
	if resp == nil || registry == nil || resp.StopReason == nil || *resp.StopReason != "tool_use" {
		return nil, nil
	}
	var calls []claudeMCPToolCall
	for _, block := range resp.Content {
		if block.Type != "tool_use" || !registry.isMCPTool(block.Name) {
			continue
		}
		args, err := claudeMCPExecutionArguments(block)
		if err != nil {
			return nil, err
		}
		calls = append(calls, claudeMCPToolCall{ID: block.Id, Name: block.Name, Input: args})
	}
	return calls, nil
}

// executeClaudeMCPToolCalls invokes MCP tools and returns a map of callID -> result content string.
func executeClaudeMCPToolCalls(
	c *gin.Context,
	registry *claudeToolSearchMCPRegistry,
	calls []claudeMCPToolCall,
	executed map[string]struct{},
	summary *mcpExecutionSummary,
) (map[string]string, error) {
	lg := gmw.GetLogger(c)
	results := make(map[string]string, len(calls))

	for _, call := range calls {
		callID := strings.TrimSpace(call.ID)
		if callID != "" {
			if _, exists := executed[callID]; exists {
				continue
			}
			executed[callID] = struct{}{}
		}

		name := registry.catalogName(call.Name)
		nameKey := strings.ToLower(name)
		candidates := registry.candidatesByName[nameKey]
		if len(candidates) == 0 {
			results[callID] = `{"error": "no MCP tool candidates available"}`
			continue
		}

		if !registry.limits.take(nameKey) {
			lg.Debug("MCP tool call limit reached", zap.String("tool", name))
			results[callID] = toolCallLimitReached
			continue
		}
		startIndex := registry.selectedCandidateIndex(nameKey)
		selected, result, err := callMCPToolWithFallback(c, registry, nameKey, call.Input, candidates, startIndex, []string{callID})
		if err != nil {
			registry.limits.release(nameKey) // the call did not run and is not charged
			var mismatch *mcpToolSchemaMismatchError
			if errors.As(err, &mismatch) && len(registry.toolNameByIndex) > 0 {
				return nil, errors.WithStack(err)
			}
			results[callID] = `{"error": ` + marshalStringJSON(err.Error()) + `}`
			lg.Warn("MCP tool call failed in tool search loop",
				zap.String("tool", call.Name),
				zap.Error(err),
			)
			continue
		}

		// Share the model-history projection with Chat orchestration. Never
		// fall back to the lossless client envelope when projection fails.
		message, projectionErr := buildToolResultMessage(callID, result)
		if projectionErr != nil {
			results[callID] = `{"error": "failed to project tool result"}`
		} else {
			results[callID] = message.StringContent()
		}

		recordMCPToolUsage(summary, selected, name)
		lg.Debug("tool search MCP tool call completed",
			zap.String("tool", call.Name),
			zap.Int("server_id", selected.ServerID),
			zap.String("server_label", selected.ServerLabel),
		)
	}

	return results, nil
}

// buildClaudeAssistantMessage converts a Claude API response into a ClaudeMessage for the assistant turn.
func buildClaudeAssistantMessage(resp *anthropic.Response) relaymodel.ClaudeMessage {
	message, _ := buildClaudeAssistantMessageChecked(resp)
	return message
}

// buildClaudeAssistantMessageChecked reconstructs lossless native content before any tool side effect.
func buildClaudeAssistantMessageChecked(resp *anthropic.Response) (relaymodel.ClaudeMessage, error) {
	// Keep the historical []any map view while preserving all opaque content
	// fields and exact numeric tokens in newly reconstructed native turns.
	blocks := append([]anthropic.Content(nil), resp.Content...)
	for index := range blocks {
		if (blocks[index].Type == "tool_use" || blocks[index].Type == "server_tool_use") && blocks[index].Input == nil {
			blocks[index].Input = map[string]any{}
		}
	}
	encoded, err := json.Marshal(blocks)
	if err != nil {
		return relaymodel.ClaudeMessage{}, errors.Wrap(err, "encode native Claude assistant content")
	}
	var contentBlocks []any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&contentBlocks); err != nil {
		return relaymodel.ClaudeMessage{}, errors.Wrap(err, "decode native Claude assistant content")
	}
	return relaymodel.ClaudeMessage{Role: "assistant", Content: contentBlocks}, nil
}

// buildClaudeToolResultMessage creates user messages containing tool_result blocks
// for each MCP tool call that was executed.
func buildClaudeToolResultMessage(resp *anthropic.Response, results map[string]string) []relaymodel.ClaudeMessage {
	if len(results) == 0 {
		return nil
	}

	var toolResults []any
	for _, block := range resp.Content {
		if block.Type != "tool_use" {
			continue
		}
		resultContent, ok := results[block.Id]
		if !ok {
			continue
		}
		toolResults = append(toolResults, map[string]any{
			"type":        "tool_result",
			"tool_use_id": block.Id,
			"content":     resultContent,
		})
	}

	if len(toolResults) == 0 {
		return nil
	}

	return []relaymodel.ClaudeMessage{
		{
			Role:    "user",
			Content: toolResults,
		},
	}
}

// marshalStringJSON marshals a string to JSON format.
func marshalStringJSON(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `"unknown error"`
	}
	return string(b)
}

// stringPtrValue returns the string value of a pointer, or empty string if nil.
func stringPtrValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// writeClaudeResponse sends the final message of a native loop to the client as the
// provider wrote it, naming the model like the direct route. Parameters: c owns the
// client response, resp is the message, modelName the provider model and stream sends it
// as the events of a Messages stream. Returns: an encoding or delivery error.
func writeClaudeResponse(c *gin.Context, resp *anthropic.Response, modelName string, stream bool) error {
	body := resp.Received
	if len(body) == 0 || resp.Model != modelName {
		fields := make(map[string]json.RawMessage)
		name, err := json.Marshal(modelName)
		if err != nil {
			return errors.Wrap(err, "encode claude response model")
		}
		if len(body) == 0 {
			if body, err = json.Marshal(resp); err != nil {
				return errors.Wrap(err, "marshal claude response")
			}
		}
		if err := json.Unmarshal(body, &fields); err != nil {
			return errors.Wrap(err, "decode claude response")
		}
		fields["model"] = name
		if body, err = encodeClaudeRawJSONObject(fields); err != nil {
			return errors.Wrap(err, "marshal claude response")
		}
	}
	return writeClaudeMessage(c, body, stream)
}

// resolveServerByIDFromCatalog looks up a server from the catalog by its ID.
func resolveServerByIDFromCatalog(catalog *mcpToolCatalog, serverID int) *model.MCPServer {
	if catalog == nil {
		return nil
	}
	for _, server := range catalog.servers {
		if server != nil && server.Id == serverID {
			return server
		}
	}
	return nil
}

// toolUseInputOrEmpty substitutes an empty object for a missing tool_use input.
//
// Parameters:
//   - input: the block's decoded input, which may be nil.
//
// Return values:
//   - any: input when present, otherwise an empty object.
func toolUseInputOrEmpty(input any) any {
	if input == nil {
		return map[string]any{}
	}
	return input
}
