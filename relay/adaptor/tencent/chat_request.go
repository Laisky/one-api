package tencent

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/model"
)

// chatAPI names the native action in refusals.
const chatAPI = "Tencent Hunyuan ChatCompletions"

// ConvertRequest converts a Chat request to Hunyuan's ChatCompletions action. The action
// has no limit for the output length. Schema:
// https://cloud.tencent.com/document/api/1729/105701 (read on 2026-12-22). Parameters:
// request is the mapped request. Returns: the body, or a refusal (HTTP 400) for tools,
// a tool choice or media that the action does not have.
func ConvertRequest(request model.GeneralOpenAIRequest) (*ChatRequest, error) {
	converted := &ChatRequest{
		Model:          &request.Model,
		Stream:         &request.Stream,
		Messages:       make([]*Message, 0, len(request.Messages)),
		TopP:           request.TopP,
		Temperature:    request.Temperature,
		Stop:           adaptor.StopSequences(request.Stop),
		Seed:           int64(request.Seed),
		EnableThinking: adaptor.ReadThinkingControls(&request, ModelRatios).On,
	}
	for i := range request.Messages {
		message, err := convertMessage(&request.Messages[i])
		if err != nil {
			return nil, errors.Wrapf(err, "convert messages[%d]", i)
		}
		converted.Messages = append(converted.Messages, message)
	}
	tools, err := adaptor.ReadFunctionTools(&request, chatAPI)
	if err != nil {
		return nil, errors.Wrap(err, "convert tools")
	}
	for _, function := range tools.Functions {
		tool, err := convertTool(function)
		if err != nil {
			return nil, err
		}
		converted.Tools = append(converted.Tools, tool)
		if function == tools.Forced {
			converted.CustomTool = &tool
		}
	}
	switch {
	case len(converted.Tools) == 0:
	case tools.Choice == adaptor.ToolChoiceFunction:
		converted.ToolChoice = "custom"
	case tools.Choice == adaptor.ToolChoiceRequired:
		return nil, adaptor.RefuseForcedToolChoice(tools, chatAPI) // it can only force one function
	default:
		converted.ToolChoice = tools.Choice
	}
	return converted, nil
}

// convertTool declares a function. Parameters: function is the caller's declaration.
// Returns: the native tool, whose schema is JSON text, or an encoding error.
func convertTool(function *model.Function) (Tool, error) {
	schema := function.Parameters
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	parameters, err := json.Marshal(schema)
	if err != nil {
		return Tool{}, errors.Wrapf(err, "encode the parameters of function %q", function.Name)
	}
	return Tool{Type: "function", Function: ToolFunction{Name: function.Name, Description: function.Description, Parameters: string(parameters)}}, nil
}

// convertMessage converts one history message. Replayed reasoning is left out, because
// Hunyuan refuses it. Parameters: message is the Chat message. Returns: the native
// message or a refusal for media other than images.
func convertMessage(message *model.Message) (*Message, error) {
	text := message.StringContent()
	converted := &Message{Role: message.Role, Content: &text, ToolCallId: message.ToolCallId}
	if converted.Role == "developer" {
		converted.Role = "system"
	}
	for i := range message.ToolCalls {
		call := &message.ToolCalls[i]
		if call.Function == nil {
			return nil, errors.WithStack(adaptor.UnsupportedTool(call.CallerType()))
		}
		arguments, err := call.Function.ArgumentsJSON()
		if err != nil {
			return nil, errors.Wrap(err, "encode tool call")
		}
		native := ToolCall{Id: call.Id, Type: "function"}
		native.Function.Name, native.Function.Arguments = call.Function.Name, arguments
		converted.ToolCalls = append(converted.ToolCalls, native)
	}
	parts, hasImage := message.ParseContent(), false
	contents := make([]Content, 0, len(parts))
	for i := range parts {
		switch part := &parts[i]; {
		case part.Type == model.ContentTypeText && part.Text != nil:
			contents = append(contents, Content{Type: model.ContentTypeText, Text: *part.Text})
		case part.Type == model.ContentTypeImageURL && part.ImageURL != nil:
			contents, hasImage = append(contents, Content{Type: model.ContentTypeImageURL, ImageUrl: &ImageUrl{Url: part.ImageURL.Url}}), true
		default:
			return nil, adaptor.UnbillableRequestControl(errors.Errorf(
				"content of type %q is not supported by the %s API of this channel; send text or images", part.Type, chatAPI))
		}
	}
	if hasImage {
		converted.Content, converted.Contents = nil, contents
	}
	return converted, nil
}

// toChat converts the message or the delta of an answer to Chat's form. Returns: the
// message with its text, reasoning and calls.
func (a Answer) toChat() model.Message {
	message := model.Message{Content: a.Content}
	if a.ReasoningContent != "" {
		message.ReasoningContent = &a.ReasoningContent
	}
	for _, call := range a.ToolCalls {
		message.ToolCalls = append(message.ToolCalls, model.Tool{
			Id: call.Id, Type: call.Type, Index: call.Index,
			Function: &model.Function{Name: call.Function.Name, Arguments: call.Function.Arguments},
		})
	}
	return message
}
