package controller

import (
	"strings"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// chosenDeclaredTool finds the tool that a tool_choice object names by its declared type,
// such as {"type":"kb.lookup"} for a tool of a gateway MCP server or {"type":
// "bash_20250124"} for one that Anthropic defines. A choice may also give a gateway tool's
// declared type as its name. The provider knows either tool by a function name only.
// Parameters: choice is the caller's Chat or Responses tool_choice, tools are the tools of
// the Chat request and registry has the gateway tools among them, or is nil. Returns: the
// Chat choice of that function and true, or false for every other choice.
func chosenDeclaredTool(choice any, tools []relaymodel.Tool, registry *mcpToolRegistry) (any, bool) {
	fields, ok := choice.(map[string]any)
	if !ok {
		return nil, false
	}
	kind, _ := fields["type"].(string)
	name, _ := fields["name"].(string)
	if function, nested := fields["function"].(map[string]any); nested && name == "" {
		name, _ = function["name"].(string)
	}
	kind, name = strings.TrimSpace(kind), strings.TrimSpace(name)
	function := func(name string) (any, bool) {
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}, true
	}
	if registry != nil {
		for i, declared := range registry.originalTools {
			served := registry.servedName(i)
			alias := strings.TrimSpace(declared.CallerType())
			if served != "" && alias != "" && (strings.EqualFold(alias, kind) || alias == name) {
				return function(served)
			}
		}
	}
	for _, tool := range tools {
		if called := tool.FunctionName(); called != "" && openai.LowersToTypedTool(tool.Type) && strings.EqualFold(tool.Type, kind) {
			return function(called)
		}
	}
	return nil, false
}

// servedName returns the name under which the provider knows a declared gateway tool.
// Parameters: index is the position of the declaration in the caller's list. Returns: the
// name, or "" when the gateway does not run that tool.
func (r *mcpToolRegistry) servedName(index int) string {
	key, ok := r.toolNameByIndex[index]
	if !ok {
		return ""
	}
	if candidates := r.candidatesByName[key]; r.selectedCandidateIndex(key) < len(candidates) {
		if tool := candidates[r.selectedCandidateIndex(key)].Tool; tool != nil {
			return tool.Name
		}
	}
	return key
}
