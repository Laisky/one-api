package openai

import (
	"fmt"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

func isChargeableWebSearchAction(item OutputItem) bool {
	if item.Type != "web_search_call" {
		return false
	}
	if item.Action == nil {
		return true
	}
	actionType := strings.ToLower(strings.TrimSpace(item.Action.Type))
	return actionType == "" || actionType == "search"
}

func countWebSearchSearchActions(outputs []OutputItem) int {
	return countNewWebSearchSearchActions(outputs, make(map[string]struct{}))
}

func countNewWebSearchSearchActions(outputs []OutputItem, seen map[string]struct{}) int {
	added := 0
	for _, item := range outputs {
		if !isChargeableWebSearchAction(item) {
			continue
		}
		key := item.Id
		if key == "" && item.Action != nil {
			if item.Action.Query != "" {
				key = item.Action.Query
			} else if len(item.Action.Domains) > 0 {
				key = strings.Join(item.Action.Domains, ",")
			}
		}
		if key == "" {
			key = fmt.Sprintf("anon-%d", len(seen)+added)
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		added++
	}
	return added
}

// ConvertResponseAPIToChatCompletion converts a Response API response back to ChatCompletion format
// This function follows the same pattern as ResponseClaude2OpenAI in the anthropic adaptor
func ConvertResponseAPIToChatCompletion(responseAPIResp *ResponseAPIResponse) *TextResponse {
	text := responseOutputText(responseAPIResp.Output)
	tools := make([]model.Tool, 0)
	toolCallSeen := make(map[string]bool)
	cutOff := false

	for position := range responseAPIResp.Output {
		outputItem := &responseAPIResp.Output[position]
		if tool, ok := chatToolCall(outputItem); ok {
			tools = append(tools, tool)
			toolCallSeen[tool.Id] = true
			cutOff = cutOff || isCutOffCall(outputItem)
		}
	}

	// Include pending tool calls that require client action
	if responseAPIResp.RequiredAction != nil && responseAPIResp.RequiredAction.SubmitToolOutputs != nil {
		for _, call := range responseAPIResp.RequiredAction.SubmitToolOutputs.ToolCalls {
			if call.Function == nil {
				continue
			}

			toolID := call.Id
			if toolID == "" {
				toolID = call.Function.Name
			}
			if toolID != "" && toolCallSeen[toolID] {
				continue
			}

			tool := model.Tool{
				ExtraContent: call.ExtraContent,
				Id:           call.Id,
				Type:         strings.ToLower(strings.TrimSpace(call.Type)),
				Function: sanitizeDecodedFunction(&model.Function{
					Name:      call.Function.Name,
					Arguments: call.Function.Arguments,
				}),
			}
			if tool.Type == "" {
				tool.Type = "function"
			}
			tools = append(tools, tool)
			if toolID != "" {
				toolCallSeen[toolID] = true
			}
		}
	}

	choice := TextResponseChoice{
		Index: 0,
		Message: model.Message{
			Role:      "assistant",
			ToolCalls: tools,
		},
		FinishReason: chatFinishReason(responseAPIResp.Status, responseAPIResp.IncompleteDetails, len(tools) > 0, cutOff),
	}

	text.fill(&choice.Message)
	choice.Message.Annotations = chatAnnotations(responseAPIResp.Output)

	// Create the chat completion response
	fullTextResponse := TextResponse{
		Id:      responseAPIResp.Id,
		Model:   responseAPIResp.Model,
		Object:  "chat.completion",
		Created: responseAPIResp.CreatedAt,
		Choices: []TextResponseChoice{choice},
	}

	// Set usage if available and valid - convert Response API usage fields to Chat Completion format
	if responseAPIResp.Usage != nil {
		if convertedUsage := responseAPIResp.Usage.ToModelUsage(); convertedUsage != nil {
			// Only set usage if it contains meaningful data
			if convertedUsage.PromptTokens > 0 || convertedUsage.CompletionTokens > 0 || convertedUsage.TotalTokens > 0 {
				fullTextResponse.Usage = *convertedUsage
			}
		}
	}
	// Note: If usage is nil or contains no meaningful data, the caller should calculate tokens

	return &fullTextResponse
}
