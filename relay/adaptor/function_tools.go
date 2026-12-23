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

// Tool choices of a Chat request in one form.
const (
	// ToolChoiceAuto lets the model decide. It is also what an absent choice means.
	ToolChoiceAuto = "auto"
	// ToolChoiceNone forbids calls.
	ToolChoiceNone = "none"
	// ToolChoiceRequired asks for a call of any declared function.
	ToolChoiceRequired = "required"
	// ToolChoiceFunction asks for a call of the function in FunctionTools.Forced.
	ToolChoiceFunction = "function"
)

// FunctionTools are the function tools of a Chat request, checked for a provider that
// has its own wire format.
type FunctionTools struct {
	// Functions are the declarations in the caller's order.
	Functions []*model.Function
	// Choice is one of the ToolChoice constants. It is ToolChoiceAuto without functions.
	Choice string
	// Forced is the function that ToolChoiceFunction names, else nil.
	Forced *model.Function
}

// ReadFunctionTools reads the tools and the tool choice of a Chat request. A choice of
// "required" with a single function names that function, because more providers have the
// named form. Parameters: request is the canonical Chat request and api names the
// provider API. Returns: the tools, or a refusal (HTTP 400) for a tool that is no
// function, for the replaced "functions" field and for a choice that is not auto, none,
// required or a declared function.
func ReadFunctionTools(request *model.GeneralOpenAIRequest, api string) (FunctionTools, error) {
	read := FunctionTools{Choice: ToolChoiceAuto}
	if len(request.Functions) > 0 {
		return read, UnbillableRequestControl(errors.Errorf(
			"the functions field is not supported by the %s API of this channel; declare the functions in tools", api))
	}
	for i := range request.Tools {
		tool := &request.Tools[i]
		if tool.Function == nil || tool.CustomDefinition() != nil {
			return read, errors.WithStack(UnsupportedTool(tool.CallerType()))
		}
		read.Functions = append(read.Functions, tool.Function)
	}
	if len(read.Functions) == 0 || request.ToolChoice == nil {
		return read, nil
	}
	mode, name := toolChoiceFields(request.ToolChoice)
	switch mode {
	case "", ToolChoiceAuto:
		return read, nil
	case ToolChoiceNone:
		read.Choice = ToolChoiceNone
		return read, nil
	case ToolChoiceRequired, "any":
		read.Choice = ToolChoiceRequired
		if len(read.Functions) == 1 {
			read.Choice, read.Forced = ToolChoiceFunction, read.Functions[0]
		}
		return read, nil
	case ToolChoiceFunction:
		for _, function := range read.Functions {
			if function.Name == name {
				read.Choice, read.Forced = ToolChoiceFunction, function
				return read, nil
			}
		}
	}
	return read, UnbillableRequestControl(errors.Errorf(
		"this tool_choice is not supported by the %s API of this channel; use auto, none, required or the name of a declared function", api))
}

// toolChoiceFields reads a tool_choice in Chat's form, in the flat form of the Responses
// API and as a plain word. Parameters: choice is the caller's value. Returns: the
// lowercase mode, which is "invalid" for another type, and the function name if any.
func toolChoiceFields(choice any) (mode, name string) {
	if word, ok := choice.(string); ok {
		return strings.ToLower(strings.TrimSpace(word)), ""
	}
	fields, ok := choice.(map[string]any)
	if !ok {
		return "invalid", ""
	}
	mode, _ = fields["type"].(string)
	if function, nested := fields["function"].(map[string]any); nested {
		fields, mode = function, ToolChoiceFunction
	}
	name, _ = fields["name"].(string)
	return strings.ToLower(strings.TrimSpace(mode)), name
}

// RefuseForcedToolChoice refuses a tool choice that forces a call, for an API in which
// the model always decides. Answering without the call would ignore the caller.
// Parameters: tools are the checked tools and api names the provider API. Returns: nil
// for auto and none, else a refusal (HTTP 400).
func RefuseForcedToolChoice(tools FunctionTools, api string) error {
	if tools.Choice == ToolChoiceAuto || tools.Choice == ToolChoiceNone {
		return nil
	}
	return UnbillableRequestControl(errors.Errorf(
		"a tool_choice that forces a call is not supported by the %s API of this channel; use auto or none", api))
}

// RefuseMedia refuses a Chat request with images, audio, video or files, for an API that
// takes text only. Dropping them would charge for an answer about content that the model
// never saw. Parameters: request is the canonical Chat request and api names the provider
// API. Returns: nil when all content is text, else a refusal (HTTP 400) that names the
// type.
func RefuseMedia(request *model.GeneralOpenAIRequest, api string) error {
	for i := range request.Messages {
		for _, part := range request.Messages[i].ParseContent() {
			if part.Type != model.ContentTypeText {
				return UnbillableRequestControl(errors.Errorf(
					"content of type %q is not supported by the %s API of this channel, which takes text only", part.Type, api))
			}
		}
	}
	return nil
}

// StopSequences reads Chat's stop, a string or a list of strings, for a provider that
// takes a list. Parameters: stop is the caller's value. Returns: the sequences, nil
// without any.
func StopSequences(stop any) []string {
	switch value := stop.(type) {
	case string:
		if value != "" {
			return []string{value}
		}
	case []string:
		return value
	case []any:
		sequences := make([]string, 0, len(value))
		for _, item := range value {
			if text, ok := item.(string); ok {
				sequences = append(sequences, text)
			}
		}
		return sequences
	}
	return nil
}
