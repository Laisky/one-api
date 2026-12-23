package gemini

import (
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// claudeStructuredIntentKeywords are the words by which a prompt or a tool description asks
// for structured output.
var claudeStructuredIntentKeywords = []string{"json", "structured", "schema", "fields"}

// claudeStructuredResponseFormat detects Claude structured-output requests that should use Gemini's native responseSchema.
// Parameters: request is the incoming Claude Messages payload.
// Returns: a promoted OpenAI-style response_format or nil when the request should remain tool-based.
func claudeStructuredResponseFormat(request *model.ClaudeRequest) *model.ResponseFormat {
	if len(request.Tools) != 1 || claudeMessagesContainToolUsage(request.Messages) {
		return nil
	}
	tool := request.Tools[0]
	choice := claudeToolChoiceName(request.ToolChoice)
	if choice == "" || !strings.EqualFold(choice, strings.TrimSpace(tool.Name)) {
		return nil
	}
	// A closed object is the explicit signal of the structured-output harness.
	schema, _ := tool.InputSchema.(map[string]any)
	if open, ok := schema["additionalProperties"].(bool); !ok || open {
		return nil
	}
	if !claudeHasStructuredIntent(tool.Description) && !claudeHasStructuredIntent(request.System) &&
		!slices.ContainsFunc(request.Messages, func(message model.ClaudeMessage) bool { return claudeHasStructuredIntent(message.Content) }) {
		return nil
	}
	strict := true
	return &model.ResponseFormat{
		Type: "json_schema",
		JsonSchema: &model.JSONSchema{
			Name:        tool.Name,
			Description: strings.TrimSpace(tool.Description),
			Schema:      schema,
			Strict:      &strict,
		},
	}
}

// claudeMessagesContainToolUsage reports whether the Claude message history already contains tool use or tool result blocks.
// Parameters: messages is the Claude Messages history.
// Returns: true when the request is a real tool flow that should not be promoted to responseSchema.
func claudeMessagesContainToolUsage(messages []model.ClaudeMessage) bool {
	for _, message := range messages {
		blocks, _ := message.Content.([]any)
		for _, entry := range blocks {
			block, _ := entry.(map[string]any)
			kind, _ := block["type"].(string)
			switch strings.ToLower(strings.TrimSpace(kind)) {
			case "tool_use", "tool_result", "server_tool_use", "tool_search_tool_result":
				return true
			}
		}
	}
	return false
}

// claudeToolChoiceName extracts the selected tool name from a Claude tool_choice payload.
// Parameters: toolChoice is the Claude tool_choice field, which may be a string or a structured object.
// Returns: the trimmed name, or an empty string when the choice names no tool.
func claudeToolChoiceName(toolChoice any) string {
	choice, structured := toolChoice.(map[string]any)
	if !structured {
		name, _ := toolChoice.(string)
		return strings.TrimSpace(name)
	}
	function, _ := choice["function"].(map[string]any)
	for _, raw := range []any{choice["name"], function["name"]} {
		if name, _ := raw.(string); strings.TrimSpace(name) != "" {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

// claudeHasStructuredIntent looks for a cue for structured output in any string of a payload.
// Parameters: content is a Claude content field: a string, a block or an array of them.
// Returns: true when a structured-output keyword is present.
func claudeHasStructuredIntent(content any) bool {
	switch value := content.(type) {
	case string:
		text := strings.ToLower(value)
		return slices.ContainsFunc(claudeStructuredIntentKeywords, func(keyword string) bool { return strings.Contains(text, keyword) })
	case []any:
		return slices.ContainsFunc(value, claudeHasStructuredIntent)
	case map[string]any:
		for _, nested := range value {
			if claudeHasStructuredIntent(nested) {
				return true
			}
		}
	}
	return false
}
