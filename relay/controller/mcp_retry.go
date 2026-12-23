package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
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

// mcpToolSchemaMismatchError reports a call whose arguments do not satisfy the schema of
// the next server, so the provider has to call the tool again with that schema.
type mcpToolSchemaMismatchError struct {
	ToolName       string // registry key of the tool
	CandidateIndex int    // the next server
	CallID         string
}

// Error returns the error message.
func (e *mcpToolSchemaMismatchError) Error() string {
	return fmt.Sprintf("mcp tool schema mismatch for %s: arguments do not satisfy schema", e.ToolName)
}

// rebuildRequestTools declares the gateway tools of request with the schemas of their
// selected servers. It returns an error when a schema cannot be read.
func (r *mcpToolRegistry) rebuildRequestTools(request *relaymodel.GeneralOpenAIRequest) error {
	tools := slices.Clone(r.originalTools)
	for index, name := range r.toolNameByIndex {
		function, err := buildFunctionToolFromMCP(r.candidatesByName[name][r.selectedIndex[name]])
		if err != nil {
			return errors.Wrap(err, "build function tool from MCP")
		}
		if declared := tools[index].Function; r.discoveryNames != nil && declared != nil {
			// A schema retry changes the server, not the declared wire identity.
			function.Function.Name = declared.Name
		}
		function.CacheControl = tools[index].CacheControl
		tools[index] = function
	}
	request.Tools = tools
	return nil
}

// callMCPToolWithFallback runs a tool on its selected server, and on the next ones while
// the servers refuse the call and its arguments satisfy their schemas. Parameters: key is
// the registry key of the tool, args are the arguments of the call and callID its trimmed
// ID. Returns: the server that answered with its result, or an error, which is a
// *mcpToolSchemaMismatchError when the next server needs other arguments and a
// *mcp.ToolExecutionUncertainError when the returned server may have run the tool.
func callMCPToolWithFallback(c *gin.Context, registry *mcpToolRegistry, key string, args map[string]any, callID string) (mcp.ToolCandidate, *mcp.CallToolResult, error) {
	lg := gmw.GetLogger(c)
	candidates, selected := registry.candidatesByName[key], registry.selectedIndex[key]
	lastErr := errors.New("no candidates executed")
	for index := selected; index < len(candidates); index++ {
		candidate := candidates[index]
		match, err := validateMCPToolArguments(args, candidate)
		if err != nil {
			if index > selected {
				return mcp.ToolCandidate{}, nil, errors.Wrap(err, "validate fallback mcp tool arguments")
			}
			return mcp.ToolCandidate{}, nil, errors.Wrap(err, "validate mcp tool arguments")
		}
		if !match {
			lg.Debug("mcp tool arguments do not satisfy the schema of a server",
				zap.String("tool", key),
				zap.Int("candidate_index", index),
				zap.Int("server_id", candidate.ServerID),
				zap.String("server_label", candidate.ServerLabel),
				zap.Strings("argument_keys", argumentKeys(args)),
				zap.String("schema_signature", candidate.Signature),
			)
			// The selected server judges the arguments itself.
			if index > selected {
				return mcp.ToolCandidate{}, nil, errors.WithStack(&mcpToolSchemaMismatchError{ToolName: key, CandidateIndex: index, CallID: callID})
			}
		}
		result, err := invokeMCPTool(c, candidate, args)
		if err == nil {
			return candidate, result, nil
		}
		lastErr = err
		var uncertain *mcp.ToolExecutionUncertainError
		if errors.As(err, &uncertain) {
			return candidate, nil, errors.Wrap(err, "mcp tool call has no reliable answer")
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
	}
	return mcp.ToolCandidate{}, nil, errors.Wrap(lastErr, "mcp tool call failed after retries")
}

// invokeMCPTool calls a tool with args on the server of candidate and records the call in
// the trace of the request. It returns the result or a transport error.
func invokeMCPTool(c *gin.Context, candidate mcp.ToolCandidate, args map[string]any) (*mcp.CallToolResult, error) {
	lg := gmw.GetLogger(c)
	server, err := model.GetMCPServerByID(candidate.ServerID)
	if err != nil {
		// The reason stays in the log: the returned text reaches the client.
		lg.Warn("load mcp server failed", zap.Int("server_id", candidate.ServerID), zap.Error(err))
		return nil, errors.New("mcp server not loaded")
	}
	client := mcp.NewStreamableHTTPClientWithLogger(server, nil, time.Duration(config.MCPToolCallTimeoutSec)*time.Second, lg)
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
	return result, errors.Wrapf(err, "call mcp tool %q on server %d", candidate.Tool.Name, candidate.ServerID)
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
	return slices.Sorted(maps.Keys(args))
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
