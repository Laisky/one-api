package cohere

import (
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/reasoningreplay"
	"github.com/Laisky/one-api/relay/model"
)

// ChatRequest is the body of Cohere's POST /v2/chat.
// Schema: https://docs.cohere.com/reference/chat (read on 2026-12-22).
type ChatRequest struct {
	Model            string              `json:"model"`
	Messages         []ChatMessage       `json:"messages"`
	Stream           bool                `json:"stream,omitempty"`
	MaxTokens        int                 `json:"max_tokens,omitempty"`
	StopSequences    []string            `json:"stop_sequences,omitempty"`
	Temperature      *float64            `json:"temperature,omitempty"`
	P                *float64            `json:"p,omitempty"`
	K                *int                `json:"k,omitempty"`
	Seed             int                 `json:"seed,omitempty"`
	FrequencyPenalty *float64            `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64            `json:"presence_penalty,omitempty"`
	Tools            []ChatTool          `json:"tools,omitempty"`
	StrictTools      bool                `json:"strict_tools,omitempty"`
	ToolChoice       string              `json:"tool_choice,omitempty"`
	ResponseFormat   *ChatResponseFormat `json:"response_format,omitempty"`
	Thinking         *ChatThinking       `json:"thinking,omitempty"`
}

// ChatMessage is one history message. Content is a string or a list of parts; an
// assistant message that calls tools may leave it out.
type ChatMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	ToolPlan   string         `json:"tool_plan,omitempty"`
	ToolCalls  []ChatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

// ChatPart is a text or image part of a user message.
type ChatPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	ImageURL *model.ImageURL `json:"image_url,omitempty"`
}

// ChatTool declares a function. Parameters is required by the schema.
type ChatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Parameters  any    `json:"parameters"`
	} `json:"function"`
}

// ChatToolCall is a function call. Its arguments are JSON text.
type ChatToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ChatResponseFormat asks for JSON, optionally by a schema.
type ChatResponseFormat struct {
	Type       string         `json:"type"`
	JSONSchema map[string]any `json:"json_schema,omitempty"`
}

// ChatThinking controls the reasoning of models that support it. They reason by default.
type ChatThinking struct {
	Type        string `json:"type"`
	TokenBudget int    `json:"token_budget,omitempty"`
}

// internetSuffix marks gateway model names that asked the v1 API for its web search.
const internetSuffix = "-internet"

// legacyNorthModelIDs maps historical gateway spellings of Cohere North models,
// which administrators may still reference in channel model mappings, to the
// model IDs Cohere publishes. Both spellings share one catalog configuration,
// so billing (keyed by the mapped name) is unchanged by the rewrite.
var legacyNorthModelIDs = map[string]string{
	"north-mini-code-1-0":       "north-mini-code-1.0",
	"north-small-translate-1-0": "north-small-translate-1.0",
}

// upstreamModelID returns the model ID Cohere expects on the wire for modelID.
// Parameter modelID is the mapped gateway model name. It returns the published
// dotted ID for a retained legacy North spelling and modelID unchanged otherwise.
func upstreamModelID(modelID string) string {
	if canonical, ok := legacyNorthModelIDs[modelID]; ok {
		return canonical
	}
	return modelID
}

// ConvertRequest converts a Chat request into Cohere's v2 chat payload. Parameter
// textRequest is the mapped request (its Model is the gateway name). It returns the
// payload whose model is the provider's published model ID, or a refusal (HTTP 400)
// for what the v2 API does not have: the web search of the retired v1 connectors,
// tools that are no functions, and media other than images.
func ConvertRequest(textRequest model.GeneralOpenAIRequest) (*ChatRequest, error) {
	if strings.HasSuffix(textRequest.Model, internetSuffix) {
		return nil, adaptor.UnbillableRequestControl(errors.Errorf(
			"model %q used the web search connector of Cohere's v1 API, which Cohere retired on 2025-09-15; use %q",
			textRequest.Model, strings.TrimSuffix(textRequest.Model, internetSuffix)))
	}
	request := &ChatRequest{
		Model:            upstreamModelID(textRequest.Model),
		Messages:         make([]ChatMessage, 0, len(textRequest.Messages)),
		Stream:           textRequest.Stream,
		MaxTokens:        textRequest.ExplicitMaxOutputTokens(),
		StopSequences:    stopSequences(textRequest.Stop),
		Temperature:      clamp(textRequest.Temperature, 0, 1),
		P:                clamp(textRequest.TopP, 0.01, 0.99),
		K:                textRequest.TopK,
		Seed:             int(textRequest.Seed),
		FrequencyPenalty: clamp(textRequest.FrequencyPenalty, 0, 1),
		PresencePenalty:  clamp(textRequest.PresencePenalty, 0, 1),
		ResponseFormat:   convertResponseFormat(textRequest.ResponseFormat),
		Thinking:         convertThinking(&textRequest),
	}
	if request.Model == "" {
		request.Model = "command-r"
	}
	if request.MaxTokens == 0 {
		request.MaxTokens = textRequest.FallbackMaxTokens()
	}
	for i := range textRequest.Messages {
		message, err := convertMessage(&textRequest.Messages[i])
		if err != nil {
			return nil, errors.Wrapf(err, "convert messages[%d]", i)
		}
		request.Messages = append(request.Messages, message)
	}
	if err := request.setTools(&textRequest); err != nil {
		return nil, err
	}
	return request, nil
}

// clamp limits an optional sampling control to the range that Cohere accepts, which is
// narrower than that of other providers. Parameters: value is the control or nil, and
// low and high its bounds. Returns: nil when the caller stated none.
func clamp(value *float64, low, high float64) *float64 {
	return helper.Float64PtrMin(helper.Float64PtrMax(value, high), low)
}

// stopSequences reads Chat's stop, a string or a list of strings. Parameters: stop is
// the caller's value. Returns: the sequences, nil without any.
func stopSequences(stop any) []string {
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

// convertResponseFormat maps Chat's response format. Cohere has one JSON type whose
// schema is optional. Parameters: format is the caller's format or nil. Returns: nil
// for text, which is the default.
func convertResponseFormat(format *model.ResponseFormat) *ChatResponseFormat {
	if format == nil {
		return nil
	}
	switch format.Type {
	case "json_schema":
		converted := &ChatResponseFormat{Type: "json_object"}
		if format.JsonSchema != nil {
			converted.JSONSchema = format.JsonSchema.Schema
		}
		return converted
	case "json_object":
		return &ChatResponseFormat{Type: "json_object"}
	default:
		return nil
	}
}

// convertThinking maps the reasoning controls of the client formats. Cohere switches
// reasoning on or off and takes a token budget; it has no effort levels, so every
// effort but "none" means on. A listed model without reasoning gets no control, which
// it would refuse. Parameters: request is the Chat request. Returns: nil when the
// caller stated no control, so that the model decides.
func convertThinking(request *model.GeneralOpenAIRequest) *ChatThinking {
	effort := request.ReasoningEffort
	if effort == nil && request.Reasoning != nil {
		effort = request.Reasoning.Effort
	}
	if config, listed := ModelRatios[request.Model]; listed && !slices.Contains(config.SupportedFeatures, "reasoning") {
		return nil
	}
	switch {
	case request.Thinking != nil && strings.EqualFold(request.Thinking.Type, "disabled"):
		return &ChatThinking{Type: "disabled"}
	case request.Thinking != nil:
		thinking := &ChatThinking{Type: "enabled"}
		if budget := request.Thinking.BudgetTokens; budget != nil {
			thinking.TokenBudget = *budget
		}
		return thinking
	case effort == nil:
		return nil
	case strings.EqualFold(strings.TrimSpace(*effort), "none"):
		return &ChatThinking{Type: "disabled"}
	default:
		return &ChatThinking{Type: "enabled"}
	}
}

// convertMessage converts one history message. Parameters: message is the Chat
// message. Returns: the v2 message or a refusal for media that v2 does not take.
func convertMessage(message *model.Message) (ChatMessage, error) {
	converted := ChatMessage{Role: message.Role}
	switch message.Role {
	case "assistant":
		if text := message.StringContent(); text != "" || len(message.ToolCalls) == 0 {
			converted.Content = text
		}
		if len(message.ToolCalls) == 0 {
			return converted, nil
		}
		// The plan is where v2 keeps what the model thought before its calls.
		converted.ToolPlan = reasoningreplay.Text(message)
		for i := range message.ToolCalls {
			call := &message.ToolCalls[i]
			if call.Function == nil {
				return converted, errors.WithStack(adaptor.UnsupportedTool(call.CallerType()))
			}
			arguments, err := call.Function.ArgumentsJSON()
			if err != nil {
				return converted, errors.Wrap(err, "encode tool call")
			}
			native := ChatToolCall{ID: call.Id, Type: "function"}
			native.Function.Name, native.Function.Arguments = call.Function.Name, arguments
			converted.ToolCalls = append(converted.ToolCalls, native)
		}
		return converted, nil
	case "tool":
		converted.Content, converted.ToolCallID = message.StringContent(), message.ToolCallId
		return converted, nil
	case "developer":
		converted.Role = "system"
	}
	parts := message.ParseContent()
	hasImage := false
	native := make([]ChatPart, 0, len(parts))
	for i := range parts {
		switch part := &parts[i]; {
		case part.Type == model.ContentTypeText && part.Text != nil:
			native = append(native, ChatPart{Type: model.ContentTypeText, Text: *part.Text})
		case part.Type == model.ContentTypeImageURL && part.ImageURL != nil:
			native, hasImage = append(native, ChatPart{Type: model.ContentTypeImageURL, ImageURL: part.ImageURL}), true
		default:
			return converted, adaptor.UnbillableRequestControl(errors.Errorf(
				"content of type %q is not supported by Cohere's chat API; send text or images", part.Type))
		}
	}
	if hasImage {
		converted.Content = native
	} else {
		converted.Content = message.StringContent()
	}
	return converted, nil
}

// setTools converts the function tools and the tool choice. Cohere's choices are
// REQUIRED and NONE; leaving it out means auto, and a named function is required by
// offering that one only. Parameters: request is the Chat request. Returns: a refusal
// for a tool that is no function or a choice that cannot be expressed.
func (r *ChatRequest) setTools(request *model.GeneralOpenAIRequest) error {
	strict := len(request.Tools) > 0
	for i := range request.Tools {
		tool := &request.Tools[i]
		if tool.Function == nil || tool.CustomDefinition() != nil {
			return errors.WithStack(adaptor.UnsupportedTool(tool.CallerType()))
		}
		native := ChatTool{Type: "function"}
		native.Function.Name, native.Function.Description = tool.Function.Name, tool.Function.Description
		if native.Function.Parameters = tool.Function.Parameters; native.Function.Parameters == nil {
			native.Function.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		strict = strict && tool.Function.Strict != nil && *tool.Function.Strict
		r.Tools = append(r.Tools, native)
	}
	r.StrictTools = strict
	if len(r.Tools) == 0 || request.ToolChoice == nil {
		return nil
	}
	if mode, ok := request.ToolChoice.(string); ok {
		switch strings.ToLower(strings.TrimSpace(mode)) {
		case "", "auto":
			return nil
		case "none":
			r.ToolChoice = "NONE"
			return nil
		case "required", "any":
			r.ToolChoice = "REQUIRED"
			return nil
		}
	}
	name := chosenFunction(request.ToolChoice)
	for _, tool := range r.Tools {
		if name != "" && tool.Function.Name == name {
			r.Tools, r.ToolChoice = []ChatTool{tool}, "REQUIRED"
			return nil
		}
	}
	return adaptor.UnbillableRequestControl(errors.New(
		"this tool_choice is not supported by Cohere's chat API; use auto, none, required or the name of a declared function"))
}

// chosenFunction returns the function that a tool_choice object names. Parameters:
// choice is the caller's value, in Chat's or in the flat form. Returns: the name or "".
func chosenFunction(choice any) string {
	fields, ok := choice.(map[string]any)
	if !ok {
		return ""
	}
	if function, nested := fields["function"].(map[string]any); nested {
		fields = function
	}
	name, _ := fields["name"].(string)
	return name
}
