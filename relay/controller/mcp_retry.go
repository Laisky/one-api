package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/mcp"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// mcpToolSchemaMismatchError signals that tool arguments do not satisfy a fallback tool schema.
type mcpToolSchemaMismatchError struct {
	ToolName       string
	CandidateIndex int
	CallIDs        []string
	Reason         string
}

// Error returns the error message.
func (e *mcpToolSchemaMismatchError) Error() string {
	if e == nil {
		return "mcp tool schema mismatch"
	}
	return fmt.Sprintf("mcp tool schema mismatch for %s: %s", e.ToolName, e.Reason)
}

// selectedCandidateIndex returns the selected candidate index for a tool.
func (r *mcpToolRegistry) selectedCandidateIndex(name string) int {
	if r == nil || name == "" {
		return 0
	}
	if idx, ok := r.selectedIndex[name]; ok {
		return idx
	}
	return 0
}

// setSelectedCandidate updates the selected candidate index and reports if it changed.
func (r *mcpToolRegistry) setSelectedCandidate(name string, index int) bool {
	if r == nil || name == "" {
		return false
	}
	if index < 0 {
		index = 0
	}
	current, ok := r.selectedIndex[name]
	if ok && current == index {
		return false
	}
	r.selectedIndex[name] = index
	return true
}

// rebuildRequestTools rebuilds request tool definitions using the selected MCP candidates.
func (r *mcpToolRegistry) rebuildRequestTools(request *relaymodel.GeneralOpenAIRequest) error {
	if r == nil || request == nil {
		return errors.New("mcp registry or request is nil")
	}
	if len(r.originalTools) == 0 {
		return nil
	}
	updated := make([]relaymodel.Tool, 0, len(r.originalTools))
	// Several discovered tools have type "function". Only replace slots the
	// planner owns, even if a caller function has a similar name or type.
	for i, tool := range r.originalTools {
		name := r.toolNameByIndex[i]
		if name == "" {
			updated = append(updated, tool)
			continue
		}
		candidates := r.candidatesByName[name]
		if len(candidates) == 0 {
			updated = append(updated, tool)
			continue
		}
		idx := r.selectedCandidateIndex(name)
		if idx < 0 || idx >= len(candidates) {
			idx = 0
		}
		functionTool, err := buildFunctionToolFromMCP(candidates[idx])
		if err != nil {
			return errors.Wrap(err, "build function tool from MCP")
		}
		if r.discoveryNames != nil && tool.Function != nil {
			// A schema retry changes the server, not the declared wire identity.
			functionTool.Function.Name = tool.Function.Name
		}
		functionTool.CacheControl = tool.CacheControl
		updated = append(updated, functionTool)
	}
	request.Tools = updated
	return nil
}

// callMCPToolWithFallback executes MCP tool calls with schema-aware fallback handling.
func callMCPToolWithFallback(c *gin.Context, registry *mcpToolRegistry, nameKey string, args map[string]any, candidates []mcp.ToolCandidate, startIndex int, callIDs []string) (mcp.ToolCandidate, *mcp.CallToolResult, error) {
	if len(candidates) == 0 {
		return mcp.ToolCandidate{}, nil, errors.New("no mcp tool candidates available")
	}
	if startIndex < 0 || startIndex >= len(candidates) {
		startIndex = 0
	}
	lg := gmw.GetLogger(c)
	var lastErr error
	for idx := startIndex; idx < len(candidates); idx++ {
		candidate := candidates[idx]
		if candidate.Tool == nil {
			continue
		}
		if idx == startIndex {
			match, matchErr := validateMCPToolArguments(args, candidate)
			if matchErr != nil {
				return mcp.ToolCandidate{}, nil, errors.Wrap(matchErr, "validate mcp tool arguments")
			}
			if !match {
				lg.Debug("mcp tool arguments do not satisfy selected schema",
					zap.String("tool", nameKey),
					zap.Int("server_id", candidate.ServerID),
					zap.String("server_label", candidate.ServerLabel),
					zap.Strings("argument_keys", argumentKeys(args)),
					zap.String("schema_signature", candidate.Signature),
				)
			}
		} else {
			match, matchErr := validateMCPToolArguments(args, candidate)
			if matchErr != nil {
				return mcp.ToolCandidate{}, nil, errors.Wrap(matchErr, "validate fallback mcp tool arguments")
			}
			if !match {
				lg.Debug("mcp fallback candidate schema mismatch",
					zap.String("tool", nameKey),
					zap.Int("candidate_index", idx),
					zap.Int("server_id", candidate.ServerID),
					zap.String("server_label", candidate.ServerLabel),
					zap.Strings("argument_keys", argumentKeys(args)),
					zap.String("schema_signature", candidate.Signature),
				)
				return mcp.ToolCandidate{}, nil, errors.WithStack(&mcpToolSchemaMismatchError{
					ToolName:       nameKey,
					CandidateIndex: idx,
					CallIDs:        filterCallIDs(callIDs),
					Reason:         "arguments do not satisfy schema",
				})
			}
		}

		selected, result, err := invokeMCPTool(c, registry, nameKey, candidate, args)
		if err == nil {
			return selected, result, nil
		}
		lastErr = err
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
	}
	if lastErr == nil {
		return mcp.ToolCandidate{}, nil, errors.New("mcp tool call failed: no candidates executed")
	}
	return mcp.ToolCandidate{}, nil, errors.Wrap(lastErr, "mcp tool call failed after retries")
}

// invokeMCPTool sends an MCP tool call to the selected server.
func invokeMCPTool(c *gin.Context, registry *mcpToolRegistry, nameKey string, candidate mcp.ToolCandidate, args map[string]any) (mcp.ToolCandidate, *mcp.CallToolResult, error) {
	server := resolveServerByID(candidate.ServerID)
	if server == nil {
		return mcp.ToolCandidate{}, nil, errors.New("mcp server not loaded")
	}
	headers := registry.requestHeaders[nameKey]
	lg := gmw.GetLogger(c)
	client := mcp.NewStreamableHTTPClientWithLogger(server, headers, time.Duration(config.MCPToolCallTimeoutSec)*time.Second, lg)
	lg.Debug("invoking mcp tool",
		zap.String("tool", candidate.Tool.Name),
		zap.Int("server_id", candidate.ServerID),
		zap.String("server_label", candidate.ServerLabel),
	)
	start := time.Now().UTC().UnixMilli()
	result, err := client.CallTool(gmw.Ctx(c), candidate.Tool.Name, args)
	end := time.Now().UTC().UnixMilli()
	tracing.RecordTraceExternalCall(c, model.TraceExternalCall{
		Source:      "mcp",
		Tool:        candidate.Tool.Name,
		ServerID:    candidate.ServerID,
		ServerLabel: candidate.ServerLabel,
		StartedAt:   start,
		EndedAt:     end,
		DurationMs:  end - start,
		IsError:     err != nil,
	})
	if err != nil {
		return mcp.ToolCandidate{}, nil, errors.Wrapf(err, "call mcp tool %q on server %d", candidate.Tool.Name, candidate.ServerID)
	}
	return candidate, result, nil
}

// validateMCPToolArguments validates tool arguments against the candidate schema.
func validateMCPToolArguments(args map[string]any, candidate mcp.ToolCandidate) (bool, error) {
	if candidate.Tool == nil {
		return false, errors.New("mcp tool is nil")
	}
	schema, err := mcp.ParseInputSchema(candidate.Tool.InputSchema)
	if err != nil {
		return false, errors.Wrap(err, "parse mcp tool input schema")
	}
	match, err := mcp.ArgumentsMatchSchema(args, schema)
	if err != nil {
		return false, errors.Wrap(err, "validate arguments against schema")
	}
	return match, nil
}

// argumentKeys returns sorted argument keys for logging.
func argumentKeys(args map[string]any) []string {
	if len(args) == 0 {
		return nil
	}
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// filterCallIDs removes empty call IDs.
func filterCallIDs(ids []string) []string {
	filtered := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			continue
		}
		filtered = append(filtered, id)
	}
	return filtered
}

// releaseChatToolChoice lets the model answer once it made a forced call: forcing it
// again would buy rounds until the limit without an answer. Parameters: choice is the
// Chat tool_choice of the finished round, which is not modified, and called lists the
// tools the round called. Returns: the choice of the next round, which is choice itself
// while the tool it names was not called, and which keeps a list of allowed tools.
func releaseChatToolChoice(choice any, called []string) any {
	if choice == "required" {
		return "auto"
	}
	forced, ok := choice.(map[string]any)
	if !ok || !forcedToolCalled(forced, called) {
		return choice
	}
	switch forced["type"] {
	case "auto", "none":
		return choice
	case "allowed_tools":
	default:
		return "auto"
	}
	list, ok := forced["allowed_tools"].(map[string]any)
	if !ok || list["mode"] != "required" {
		return choice
	}
	released, optional := maps.Clone(forced), maps.Clone(list)
	optional["mode"] = "auto"
	released["allowed_tools"] = optional
	return released
}

// forcedToolCalled reports whether called has the tool that a tool_choice object names.
// Any call satisfies an object without a name. Parameters: choice is a Chat, Responses
// or Claude tool_choice and called lists the tools a round called.
func forcedToolCalled(choice map[string]any, called []string) bool {
	name, _ := choice["name"].(string)
	for _, kind := range []string{"function", "custom"} {
		if tool, ok := choice[kind].(map[string]any); ok {
			name, _ = tool["name"].(string)
		}
	}
	name = strings.TrimSpace(name)
	return name == "" || slices.ContainsFunc(called, func(call string) bool { return strings.EqualFold(strings.TrimSpace(call), name) })
}
