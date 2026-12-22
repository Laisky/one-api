package openai

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// Types of a custom tool in the Responses API: its definition and choice, its call,
// and the result of the call.
const (
	customToolType       = "custom"
	customToolCallType   = "custom_tool_call"
	customToolOutputType = "custom_tool_call_output"
)

// convertChatCustomTool converts a Chat custom tool definition into the Responses
// one. Parameters: tool is the Chat tool, in the official nested form or with its
// fields beside the type. Returns: the definition and true, or false when tool is
// not a custom tool or has function parameters, which a custom tool cannot have.
func convertChatCustomTool(tool model.Tool) (ResponseAPITool, bool) {
	custom := tool.CustomDefinition()
	if custom == nil {
		return ResponseAPITool{}, false
	}
	return ResponseAPITool{Type: customToolType, Name: custom.Name, Description: custom.Description,
		Format: flattenCustomFormat(custom.Format)}, true
}

// flattenCustomFormat converts the input format of a custom tool. Chat nests a
// grammar in {"type":"grammar","grammar":{...}}; the Responses API has its fields
// beside the type. Parameters: format is the Chat format. Returns: the Responses
// format; one that has no nested grammar is returned as it is.
func flattenCustomFormat(format json.RawMessage) json.RawMessage {
	var chat struct {
		Type    string                     `json:"type"`
		Grammar map[string]json.RawMessage `json:"grammar"`
	}
	if json.Unmarshal(format, &chat) != nil || len(chat.Grammar) == 0 {
		return format
	}
	flat := make(map[string]any)
	for field, value := range chat.Grammar {
		flat[field] = value
	}
	flat["type"] = chat.Type
	encoded, err := json.Marshal(flat)
	if err != nil {
		return format
	}
	return encoded
}

// convertChatCustomCall converts an assistant message's custom tool call into the
// Responses input item. Parameters: call is the Chat tool call. Returns: the item
// and true, or false when call is not a custom call.
func convertChatCustomCall(call model.Tool) (map[string]any, bool) {
	if call.Custom == nil {
		return nil, false
	}
	input := ""
	if call.Custom.Input != nil {
		input = *call.Custom.Input
	}
	// The provider gives items their own IDs; the call ID pairs call and result.
	_, callID := convertToolCallIDToResponseAPI(call.Id)
	return map[string]any{"type": customToolCallType, "call_id": callID, "name": call.Custom.Name, "input": input}, true
}

// chatToolCall converts a function or custom tool call of a Responses answer into
// the Chat tool call. Parameters: item is an output item of any type. Returns: the
// call and true, or false for other items and for a call a client cannot answer.
func chatToolCall(item *OutputItem) (model.Tool, bool) {
	if item.Type != "function_call" && item.Type != customToolCallType {
		return model.Tool{}, false
	}
	id := item.CallId
	if id == "" {
		id = item.Id
	}
	if id == "" || item.Name == "" {
		return model.Tool{}, false
	}
	call := model.Tool{ExtraContent: item.ExtraContent, Id: id}
	if item.Type == customToolCallType {
		input := item.Input
		call.Type, call.Custom = customToolType, &model.CustomTool{Name: item.Name, Input: &input}
	} else {
		call.Type, call.Function = "function", &model.Function{Name: item.Name, Arguments: item.Arguments}
	}
	return call, true
}

// isCutOffCall reports whether a limit ended the response inside a tool call, so
// that its text must not be used. Parameters: item is a call item of the answer.
// Returns: true for a call the provider marks incomplete or whose arguments break
// off.
func isCutOffCall(item *OutputItem) bool {
	if item.Status != "" && item.Status != "in_progress" {
		return item.Status == "incomplete"
	}
	return item.Type == "function_call" && item.Arguments != "" && !json.Valid([]byte(item.Arguments))
}

// chatFinishReason returns the Chat finish_reason of a finished Responses answer.
// Parameters: status and details are the response's, called reports a tool call the
// client has to answer, and cutOff that a limit interrupted a call. Returns:
// tool_calls, or the reason the model stopped.
func chatFinishReason(status string, details *IncompleteDetails, called, cutOff bool) string {
	incomplete := status == "incomplete"
	switch {
	case called && !(incomplete && cutOff):
		return "tool_calls"
	case incomplete && details != nil && strings.EqualFold(details.Reason, "content_filter"):
		return "content_filter"
	case incomplete:
		return "length"
	default:
		return "stop"
	}
}

// responseToolChoice converts a tool_choice that is neither a mode nor a function:
// a custom tool, a set of allowed tools, or a tool chosen by its type, such as a hosted
// one or one that the gateway runs. Chat nests the first two
// in a field named like the type; the Responses API does not. Parameters: choice is
// a decoded tool_choice of either API. Returns: the Responses choice and true, or
// false for modes and functions.
func responseToolChoice(choice any) (any, bool) {
	fields, ok := choice.(map[string]any)
	if !ok {
		return nil, false
	}
	kind := strings.ToLower(strings.TrimSpace(stringFromAny(fields["type"])))
	switch kind {
	case customToolType:
		if custom, ok := fields[customToolType].(map[string]any); ok {
			return map[string]any{"type": customToolType, "name": custom["name"]}, true
		}
		return choice, true
	case "allowed_tools":
		allowed, ok := fields[kind].(map[string]any)
		if !ok {
			return choice, true
		}
		tools, ok := allowed["tools"].([]any)
		if !ok {
			return choice, true // the provider names what is wrong with it
		}
		flat := make([]any, 0, len(tools))
		for _, tool := range tools {
			flat = append(flat, flattenAllowedTool(tool))
		}
		return map[string]any{"type": kind, "mode": allowed["mode"], "tools": flat}, true
	case "mcp", "file_search", "code_interpreter", "image_generation", "computer", "computer_use", "computer_use_preview",
		"shell", "local_shell", "apply_patch", "programmatic_tool_calling":
		return choice, true
	default:
		if fields["name"] != nil || fields["function"] != nil {
			return nil, false
		}
		switch kind {
		case "", "function", "tool", "auto", "none", "required", "any":
			return nil, false
		}
		return choice, true // the type alone names a declared tool
	}
}

// chatToolChoice converts a choice of a custom tool or of a set of allowed tools
// that has its fields beside the type, as the Responses API does, into Chat's nested
// form. Parameters: choice is a decoded tool_choice. Returns: the Chat choice and
// true, or false for every other choice, including one that is already nested.
func chatToolChoice(choice any) (any, bool) {
	fields, ok := choice.(map[string]any)
	if !ok {
		return nil, false
	}
	kind := strings.ToLower(strings.TrimSpace(stringFromAny(fields["type"])))
	if _, nested := fields[kind].(map[string]any); nested {
		return nil, false
	}
	switch kind {
	case customToolType:
		return map[string]any{"type": kind, kind: map[string]any{"name": fields["name"]}}, true
	case "allowed_tools":
		tools, _ := fields["tools"].([]any)
		nested := make([]any, 0, len(tools))
		for _, tool := range tools {
			entry, _ := tool.(map[string]any)
			entryKind := stringFromAny(entry["type"])
			if name, ok := entry["name"].(string); ok && (entryKind == "function" || entryKind == customToolType) {
				tool = map[string]any{"type": entryKind, entryKind: map[string]any{"name": name}}
			}
			nested = append(nested, tool)
		}
		return map[string]any{"type": kind, kind: map[string]any{"mode": fields["mode"], "tools": nested}}, true
	default:
		return nil, false
	}
}

// SelectAllowedTools applies an allowed_tools choice to the tool list itself, for
// upstreams that may not know this choice: the model can use the same tools either
// way. Parameters: choice is a Responses tool_choice and tools are Chat tools, among
// which a custom tool is a function. Returns: the mode as the new choice (nil without
// tools), the allowed tools, and whether choice was such a choice.
func SelectAllowedTools(choice any, tools []model.Tool) (any, []model.Tool, bool) {
	fields, _ := choice.(map[string]any)
	entries, ok := fields["tools"].([]any)
	if !ok || !strings.EqualFold(strings.TrimSpace(stringFromAny(fields["type"])), "allowed_tools") {
		return nil, nil, false
	}
	names, types := map[string]bool{}, map[string]bool{}
	for _, raw := range entries {
		entry, _ := raw.(map[string]any)
		switch kind := stringFromAny(entry["type"]); kind {
		case "function", customToolType:
			names[stringFromAny(entry["name"])] = true
		default:
			types[strings.ToLower(strings.TrimSpace(kind))] = true
			// OpenAI has several names for its search, and an entry may use another one.
			types[webSearchToolType] = types[webSearchToolType] || IsHostedWebSearch(kind)
		}
	}
	var allowed []model.Tool
	for _, tool := range tools {
		kind := strings.ToLower(strings.TrimSpace(tool.CallerType()))
		named := (tool.Function != nil && names[tool.Function.Name]) || (tool.Custom != nil && names[tool.Custom.Name])
		if named || types[kind] || (types[webSearchToolType] && IsHostedWebSearch(kind)) {
			allowed = append(allowed, tool)
		}
	}
	if len(allowed) == 0 {
		return nil, nil, true
	}
	return fields["mode"], allowed, true
}

// ApplyAllowedTools applies an allowed_tools choice of a Chat request to its tool list,
// for an upstream that does not know the choice. Parameters: request is changed in
// place: it keeps the allowed tools with the mode as its choice, and without any allowed
// tool it has no choice either. It returns nothing.
func ApplyAllowedTools(request *model.GeneralOpenAIRequest) {
	choice := request.ToolChoice
	if flat, ok := responseToolChoice(choice); ok {
		choice = flat
	}
	if mode, allowed, ok := SelectAllowedTools(choice, request.Tools); ok {
		request.ToolChoice, request.Tools = mode, allowed
	}
}

// flattenAllowedTool converts one entry of Chat's allowed_tools. Parameters: tool is
// the entry. Returns: a function or custom tool with its name beside the type, or
// the entry unchanged.
func flattenAllowedTool(tool any) any {
	fields, ok := tool.(map[string]any)
	if !ok {
		return tool
	}
	kind := stringFromAny(fields["type"])
	if nested, ok := fields[kind].(map[string]any); ok && (kind == "function" || kind == customToolType) {
		return map[string]any{"type": kind, "name": nested["name"]}
	}
	return tool
}
