package controller

import (
	"maps"
	"net/http"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	awsutils "github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// planNativeClaudeMCPRoute prepares the tools the gateway runs for a Messages
// request to a Claude upstream. The rounds stay in the Messages format, so every
// block and cache breakpoint reaches Claude as on the direct route. Parameters: c is
// the request context, meta the mapped metadata, request the typed request, whose
// gateway tools become the functions they name, and provider the selected adaptor.
// Returns: a plan without a registry when the gateway runs none of the tools, or an
// error when the tool catalog cannot be read.
func planNativeClaudeMCPRoute(c *gin.Context, meta *metalib.Meta, request *ClaudeMessagesRequest, provider adaptor.Adaptor) (*claudeMCPRoutePlan, *relaymodel.ErrorWithStatusCode) {
	probe := &relaymodel.GeneralOpenAIRequest{Model: request.Model, Tools: buildClaudeToolsForMCP(request)}
	registry, names, err := expandMCPBuiltinsInChatRequest(c, meta, claudeChannelRecord(c), provider, probe)
	if err != nil {
		return nil, openai.ErrorWrapper(errors.Wrap(err, "expand MCP tools of a Claude request"), "mcp_tool_registry_failed", http.StatusBadRequest)
	}
	// declared maps the names a tool_choice can use to the index of their tool.
	declared := map[string]int{}
	if registry != nil {
		for index := range registry.toolNameByIndex {
			alias := request.Tools[index]
			request.Tools[index] = claudeFunctionTool(probe.Tools[index].Function)
			request.Tools[index].DeferLoading = alias.DeferLoading
			declared[request.Tools[index].Name] = index
			if alias.Name != "" {
				declared[alias.Name] = index
			}
		}
	}
	if hasToolSearchInClaudeRequest(request) && !meta.IsStream {
		discovered, err := injectDeferredMCPToolsForToolSearch(c, request)
		if err != nil {
			return nil, openai.ErrorWrapper(err, "tool_search_mcp_inject_failed", http.StatusInternalServerError)
		}
		if discovered != nil && registry != nil {
			maps.Copy(registry.candidatesByName, discovered.candidatesByName)
			maps.Copy(registry.selectedIndex, discovered.selectedIndex)
		} else if discovered != nil && len(discovered.candidatesByName) != 0 {
			registry = discovered
		}
	}
	plan := &claudeMCPRoutePlan{native: registry, names: names}
	if registry == nil {
		return plan, nil
	}
	registry.bindClaudeNames(c, request)
	if choice, ok := request.ToolChoice.(map[string]any); ok && choice["type"] == "tool" {
		name, _ := choice["name"].(string)
		if index, ok := declared[name]; ok {
			choice = maps.Clone(choice)
			choice["name"] = request.Tools[index].Name
			request.ToolChoice = choice
		}
	}
	return plan, nil
}

// claudeFunctionTool returns the Claude declaration of an MCP function.
func claudeFunctionTool(fn *relaymodel.Function) relaymodel.ClaudeTool {
	return relaymodel.ClaudeTool{Name: fn.Name, Description: fn.Description, InputSchema: fn.Parameters}
}

// bindClaudeNames gives every gateway tool of request a name Claude accepts and
// remembers which local tool a call with that name runs. Parameters: c keeps the
// names of the caller's own tools reserved, and request holds the expanded tools.
func (r *mcpToolRegistry) bindClaudeNames(c *gin.Context, request *ClaudeMessagesRequest) {
	toolnamesafe.ReserveClaudeToolNames(c, request.Tools)
	r.discoveryNames = make(map[string]string, len(r.candidatesByName))
	for index := range request.Tools {
		tool := &request.Tools[index]
		if _, alias := r.toolNameByIndex[index]; !alias && !tool.TrustedDeferredLoading {
			continue
		}
		wire := &relaymodel.GeneralOpenAIRequest{Tools: []relaymodel.Tool{{Type: "function", Function: &relaymodel.Function{Name: tool.Name}}}}
		toolnamesafe.SanitizeRequestToolNames(c, wire)
		r.discoveryNames[wire.Tools[0].Function.Name] = tool.Name
		tool.Name = wire.Tools[0].Function.Name
	}
}

// offerNextClaudeSchema replaces a declared gateway tool by the version of the next
// server, whose schema the arguments of the last call did not satisfy. Parameters:
// request is the current turn, failure the execution error, and executed the calls
// that must not run twice, from which the refused ones are removed. Returns: whether
// Claude must be asked again, or an error when the schema cannot be read.
func (r *mcpToolRegistry) offerNextClaudeSchema(request *ClaudeMessagesRequest, failure error, executed map[string]struct{}) (bool, error) {
	var mismatch *mcpToolSchemaMismatchError
	if !errors.As(failure, &mismatch) || !r.setSelectedCandidate(mismatch.ToolName, mismatch.CandidateIndex) {
		return false, nil
	}
	for index, name := range r.toolNameByIndex {
		if name != mismatch.ToolName {
			continue
		}
		next, err := buildFunctionToolFromMCP(r.candidatesByName[name][mismatch.CandidateIndex])
		if err != nil {
			return false, errors.Wrap(err, "build function tool from MCP")
		}
		tool := claudeFunctionTool(next.Function)
		tool.Name, tool.DeferLoading = request.Tools[index].Name, request.Tools[index].DeferLoading
		request.Tools[index] = tool
	}
	for _, id := range mismatch.CallIDs {
		delete(executed, id)
	}
	return true, nil
}

// releaseClaudeToolChoice lets the model answer once it made a forced call: forcing
// it again would end every request at the round limit. Parameters: choice is the
// tool_choice of the finished round and calls are the tools it called. Returns: the
// choice of the next round, which keeps the parallel-call setting, and which is choice
// itself while the tool it names was not called.
func releaseClaudeToolChoice(choice any, calls []claudeMCPToolCall) any {
	forced, ok := choice.(map[string]any)
	if !ok || (forced["type"] != "tool" && forced["type"] != "any") {
		return choice
	}
	called := make([]string, 0, len(calls))
	for _, call := range calls {
		called = append(called, call.Name)
	}
	if !forcedToolCalled(forced, called) {
		return choice
	}
	released := map[string]any{"type": "auto"}
	if parallel, ok := forced["disable_parallel_tool_use"]; ok {
		released["disable_parallel_tool_use"] = parallel
	}
	return released
}

// claudeReplayWithoutThinking returns the refused round without the thinking of earlier
// turns when Claude did not accept its signature, as the direct Messages route does.
// Parameters: resp is the refusal, whose body stays readable, request carries the
// caller's thinking policy and sent is the refused body. Returns: nil when the refusal
// stands, which includes a body without any thinking left.
func claudeReplayWithoutThinking(c *gin.Context, resp *http.Response, request *ClaudeMessagesRequest, sent []byte) []byte {
	lg := gmw.GetLogger(c)
	refusal, err := readAndRestoreResponseBody(resp)
	if err != nil {
		lg.Debug("failed to inspect Claude MCP round refusal", zap.Error(err), zap.Int("status_code", resp.StatusCode))
		return nil
	}
	if !shouldRetryClaudeThinkingReplay(resp.StatusCode, refusal, request) {
		return nil
	}
	replay, stats, err := stripClaudeThinkingFromAssistantHistory(sent)
	if err != nil {
		lg.Debug("failed to build Claude MCP round without earlier thinking", zap.Error(err))
		return nil
	}
	if stats.RemovedThinkingBlocks == 0 {
		return nil
	}
	lg.Debug("repeating Claude MCP round without earlier thinking", zap.Int("removed_thinking_blocks", stats.RemovedThinkingBlocks))
	return replay
}

// receiveClaudeSDKRound reads the reply of a provider whose adaptor calls it through
// an SDK, which is Amazon Bedrock. Parameters: c is the request context with the
// prepared round, meta the mapped metadata and provider the dispatching adaptor.
// Returns: the Claude message in raw form and its usage. An error keeps the usage
// when the provider may have done paid work.
func receiveClaudeSDKRound(c *gin.Context, meta *metalib.Meta, provider adaptor.Adaptor) ([]byte, *relaymodel.Usage, *relaymodel.ErrorWithStatusCode) {
	client := c.Writer
	capture := newResponseCaptureWriter(client)
	c.Writer = capture
	c.Set(ctxkey.SkipAdaptorResponseBodyLog, true)
	usage, failure := provider.DoResponse(c, nil, meta)
	c.Writer = client
	if failure != nil {
		if anthropic.IsAdmissionRejection(failure) || awsutils.IsAdmissionRejection(failure) ||
			(usage == nil && !c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded)) {
			return nil, nil, failure
		}
		return nil, retainMCPAcceptedUsage(usage, "incomplete_claude_mcp_usage_after_accepted_upstream"), failure
	}
	if usage == nil {
		usage = retainMCPAcceptedUsage(nil, "incomplete_claude_mcp_usage_after_accepted_upstream")
	}
	return capture.BodyBytes(), usage, nil
}
