package ali

import (
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/reasoningreplay"
	"github.com/Laisky/one-api/relay/model"
)

// chatAPI names DashScope's native text generation in refusals.
const chatAPI = "Alibaba native text generation"

// EnableSearchModelSuffix marks a gateway model name that asks for a web search.
const EnableSearchModelSuffix = "-internet"

// Message is one history message of the native API. Content is always a string there; an
// assistant message that only calls tools has an empty one.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// ReasoningContent is the replayed reasoning of an assistant message.
	ReasoningContent string       `json:"reasoning_content,omitempty"`
	ToolCalls        []model.Tool `json:"tool_calls,omitempty"`
	// ToolCallID is the call that a message of the role tool answers.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// ConvertRequest converts a Chat request to DashScope's native text generation body.
// Schema: https://help.aliyun.com/zh/model-studio/qwen-api-via-dashscope (read on
// 2026-12-22). Parameters: request is the mapped request. Returns: the body, or a
// refusal (HTTP 400) for images and other media, which only the multimodal endpoint
// takes, and for tools or a tool choice that the API does not have.
func ConvertRequest(request model.GeneralOpenAIRequest) (*ChatRequest, error) {
	if err := adaptor.RefuseMedia(&request, chatAPI); err != nil {
		return nil, errors.Wrap(err, "convert messages")
	}
	tools, err := adaptor.ReadFunctionTools(&request, chatAPI)
	if err != nil {
		return nil, errors.Wrap(err, "convert tools")
	}
	messages := make([]Message, 0, len(request.Messages))
	for i := range request.Messages {
		message, err := convertMessage(&request.Messages[i])
		if err != nil {
			return nil, errors.Wrapf(err, "convert messages[%d]", i)
		}
		messages = append(messages, message)
	}
	converted := &ChatRequest{
		Model: strings.TrimSuffix(request.Model, EnableSearchModelSuffix),
		Input: Input{Messages: messages},
		Parameters: Parameters{
			EnableSearch:      strings.HasSuffix(request.Model, EnableSearchModelSuffix),
			IncrementalOutput: request.Stream,
			Seed:              uint64(request.Seed),
			MaxTokens:         request.ExplicitMaxOutputTokens(),
			Temperature:       request.Temperature,
			TopP:              helper.Float64PtrMax(request.TopP, 0.9999),
			TopK:              request.TopK,
			PresencePenalty:   request.PresencePenalty,
			Stop:              adaptor.StopSequences(request.Stop),
			ResponseFormat:    request.ResponseFormat,
			ResultFormat:      "message",
			ToolChoice:        convertToolChoice(tools),
		},
	}
	parameters := &converted.Parameters
	if parameters.MaxTokens == 0 {
		parameters.MaxTokens = request.FallbackMaxTokens()
	}
	for _, function := range tools.Functions {
		parameters.Tools = append(parameters.Tools, model.Tool{Type: "function", Function: function})
	}
	if len(parameters.Tools) > 1 {
		parameters.ParallelToolCalls = request.ParallelTooCalls
	}
	request.Model = converted.Model
	// The effort levels differ by model and a wrong one fails, so an effort only switches.
	controls := adaptor.ReadThinkingControls(&request, ModelRatios)
	parameters.EnableThinking, parameters.ThinkingBudget = controls.On, controls.Budget
	return converted, nil
}

// convertToolChoice maps the tool choice. A choice of any function goes out as
// "required", which Qwen does not document but other models of the service do.
// Parameters: tools are the checked tools. Returns: nil for auto, the default.
func convertToolChoice(tools adaptor.FunctionTools) any {
	switch tools.Choice {
	case adaptor.ToolChoiceAuto:
		return nil
	case adaptor.ToolChoiceFunction:
		return map[string]any{"type": "function", "function": map[string]any{"name": tools.Forced.Name}}
	default:
		return tools.Choice
	}
}

// convertMessage converts one history message whose content is text. Parameters: message
// is the Chat message. Returns: the native message, or an error for a call that is no
// function call.
func convertMessage(message *model.Message) (Message, error) {
	converted := Message{Role: strings.ToLower(message.Role), Content: message.StringContent(), ToolCallID: message.ToolCallId}
	switch converted.Role {
	case "developer":
		converted.Role = "system"
	case "assistant":
		converted.ReasoningContent = reasoningreplay.Text(message)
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
		converted.ToolCalls = append(converted.ToolCalls, model.Tool{
			Id: call.Id, Type: "function", Function: &model.Function{Name: call.Function.Name, Arguments: arguments},
		})
	}
	return converted, nil
}
