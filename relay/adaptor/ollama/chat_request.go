package ollama

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/image"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/reasoningreplay"
	"github.com/Laisky/one-api/relay/model"
)

// chatAPI names the native endpoint in refusals.
const chatAPI = "Ollama chat"

// ConvertRequest converts a Chat request to Ollama's POST /api/chat. Schema:
// https://github.com/ollama/ollama/blob/main/docs/api.md (read on 2026-12-22).
// Parameters: request is the mapped request. Returns: the body, or a refusal (HTTP 400)
// for a forced tool choice, tools that are no functions, media other than images and an
// image that cannot be loaded.
func ConvertRequest(request model.GeneralOpenAIRequest) (*ChatRequest, error) {
	converted := &ChatRequest{
		Model: request.Model,
		Options: &Options{
			Seed:             int(request.Seed),
			Temperature:      request.Temperature,
			TopP:             request.TopP,
			FrequencyPenalty: request.FrequencyPenalty,
			PresencePenalty:  request.PresencePenalty,
			NumPredict:       request.ExplicitMaxOutputTokens(),
			NumCtx:           request.NumCtx,
			Stop:             adaptor.StopSequences(request.Stop),
		},
		Stream: request.Stream,
		Format: convertFormat(request.ResponseFormat),
	}
	if converted.Options.NumPredict == 0 {
		converted.Options.NumPredict = request.FallbackMaxTokens()
	}
	if request.TopK != nil {
		converted.Options.TopK = *request.TopK
	}
	// Only "off" is sent: Ollama answers 400 to a model without reasoning when it is
	// asked for, and a reasoning model reasons by default.
	if controls := adaptor.ReadThinkingControls(&request, ModelRatios); controls.On != nil && !*controls.On {
		converted.Think = controls.On
	}
	tools, err := adaptor.ReadFunctionTools(&request, chatAPI)
	if err != nil {
		return nil, errors.Wrap(err, "convert tools")
	}
	if err := adaptor.RefuseForcedToolChoice(tools, chatAPI); err != nil {
		return nil, errors.Wrap(err, "convert tool choice")
	}
	if tools.Choice != adaptor.ToolChoiceNone { // Ollama has no choice; without tools there is no call
		for _, function := range tools.Functions {
			converted.Tools = append(converted.Tools, model.Tool{Type: "function", Function: function})
		}
	}
	names := map[string]string{}
	for i := range request.Messages {
		message, err := convertMessage(&request.Messages[i], names)
		if err != nil {
			return nil, errors.Wrapf(err, "convert messages[%d]", i)
		}
		converted.Messages = append(converted.Messages, message)
	}
	return converted, nil
}

// convertFormat maps Chat's response format to Ollama's format, which is "json" or a
// schema. Parameters: format is the caller's format or nil. Returns: nil for text.
func convertFormat(format *model.ResponseFormat) any {
	switch {
	case format == nil:
		return nil
	case format.Type == "json_schema" && format.JsonSchema != nil && format.JsonSchema.Schema != nil:
		return format.JsonSchema.Schema
	case format.Type == "json_object" || format.Type == "json_schema":
		return "json"
	default:
		return nil
	}
}

// convertMessage converts one history message. Parameters: message is the Chat message
// and names maps the ids of the calls so far to their function names, which a tool result
// needs; the calls of message are added. Returns: the native message or a refusal.
func convertMessage(message *model.Message, names map[string]string) (Message, error) {
	converted := Message{Role: message.Role}
	switch message.Role {
	case "developer":
		converted.Role = "system"
	case "assistant":
		converted.Thinking = reasoningreplay.Text(message)
	case "tool":
		converted.ToolCallID, converted.ToolName = message.ToolCallId, names[message.ToolCallId]
	}
	for _, part := range message.ParseContent() {
		switch {
		case part.Type == model.ContentTypeText && part.Text != nil:
			converted.Content += *part.Text
		case part.Type == model.ContentTypeImageURL && part.ImageURL != nil:
			_, data, err := image.GetImageFromUrl(part.ImageURL.Url)
			if err != nil {
				return converted, adaptor.UnbillableRequestControl(errors.Wrap(err, "load image"))
			}
			converted.Images = append(converted.Images, data)
		default:
			return converted, adaptor.UnbillableRequestControl(errors.Errorf(
				"content of type %q is not supported by the %s API of this channel; send text or images", part.Type, chatAPI))
		}
	}
	for i := range message.ToolCalls {
		call := &message.ToolCalls[i]
		if call.Function == nil {
			return converted, errors.WithStack(adaptor.UnsupportedTool(call.CallerType()))
		}
		arguments, err := call.Function.ArgumentsJSON()
		if err != nil {
			return converted, errors.Wrap(err, "encode tool call")
		}
		names[call.Id] = call.Function.Name
		native := ToolCall{ID: call.Id}
		native.Function.Index, native.Function.Name = i, call.Function.Name
		// The arguments are a JSON object here. Text that is none is wrapped in one, as
		// for Claude, so that the model sees what it wrote.
		native.Function.Arguments, _ = model.NormalizeClaudeToolInput([]byte(arguments))
		converted.ToolCalls = append(converted.ToolCalls, native)
	}
	return converted, nil
}

// toChat converts the message of an answer or a stream event to Chat's form. Every call
// is complete, also in a stream. Parameters: first is the number of calls before this
// event. Returns: the message with its text, reasoning and calls.
func (m *Message) toChat(first int) model.Message {
	message := model.Message{Role: m.Role, Content: m.Content}
	if m.Thinking != "" {
		message.ReasoningContent = &m.Thinking
	}
	for i := range m.ToolCalls {
		call := &m.ToolCalls[i]
		arguments := json.RawMessage(`{}`)
		if len(call.Function.Arguments) > 0 {
			arguments = call.Function.Arguments
		}
		message.ToolCalls = append(message.ToolCalls, model.Tool{
			Id: call.ID, Type: "function", Index: new(first + i),
			Function: &model.Function{Name: call.Function.Name, Arguments: string(arguments)},
		})
	}
	return message
}
