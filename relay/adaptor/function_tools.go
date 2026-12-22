package adaptor

import (
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// UsesFunctionTools reports whether a Chat request needs function calling: it offers
// tools the model may call, or its history has tool calls or tool results.
// Provider-run tools do not count, because the check for tools lost in a conversion
// refuses them by name. Parameters: request is the canonical Chat request. Returns:
// false also when the caller forbids calls with tool_choice "none" and the history has
// none.
func UsesFunctionTools(request *model.GeneralOpenAIRequest) bool {
	if request == nil {
		return false
	}
	if UsesToolHistory(request) {
		return true
	}
	if choice, ok := request.ToolChoice.(string); ok && strings.EqualFold(strings.TrimSpace(choice), "none") {
		return false
	}
	return len(request.Functions) > 0 || slices.ContainsFunc(request.Tools, func(tool model.Tool) bool { return tool.Function != nil })
}

// UsesToolHistory reports whether a message of a Chat request is a tool call or a
// tool result. Parameters: request is the canonical, non-nil Chat request. Returns:
// true for such a message.
func UsesToolHistory(request *model.GeneralOpenAIRequest) bool {
	return slices.ContainsFunc(request.Messages, func(message model.Message) bool {
		return len(message.ToolCalls) > 0 || message.ToolCallId != "" || message.Role == "tool" || message.Role == "function"
	})
}

// RefuseFunctionTools refuses a Chat request that needs function calling, for an API
// without it. Dropping the tools would answer another question than the caller
// asked. Parameters: request is the canonical Chat request and api names the
// provider API. Returns: nil without tools, else a refusal that every conversion
// boundary answers as HTTP 400.
func RefuseFunctionTools(request *model.GeneralOpenAIRequest, api string) error {
	if !UsesFunctionTools(request) {
		return nil
	}
	return UnbillableRequestControl(errors.Errorf(
		"function tools are not supported by the %s API of this channel; remove the tools, tool calls and tool results or use a model whose provider supports them", api))
}
