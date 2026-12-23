package openai

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// convertMessageToResponseAPIFormat converts a Chat message to a Responses input
// message. Parameters: message is the Chat message without its tool calls. Returns:
// the input item, or nil when the message has no content the API accepts.
func convertMessageToResponseAPIFormat(message model.Message) map[string]any {
	textType := "input_text"
	if message.Role == "assistant" {
		textType = "output_text"
	}

	var parts []map[string]any
	add := func(part map[string]any) {
		if part = sanitizeResponseAPIContentItem(part, textType); part != nil {
			parts = append(parts, part)
		}
	}
	switch content := message.Content.(type) {
	case string:
		if content != "" {
			parts = append(parts, map[string]any{"type": textType, "text": content})
		}
	case []model.MessageContent:
		for _, part := range content {
			add(chatContentPartItem(part))
		}
	case []any:
		// Decoded JSON keeps its generic form.
		for _, raw := range content {
			if part, ok := raw.(map[string]any); ok {
				add(flattenChatImageURL(part))
			}
		}
	default:
		if text := fmt.Sprintf("%v", content); text != "" && text != "<nil>" {
			parts = append(parts, map[string]any{"type": textType, "text": text})
		}
	}

	if message.Role == "assistant" && message.Refusal != "" {
		// Chat has a field for what is a content part here.
		parts = append(parts, map[string]any{"type": "refusal", "refusal": string(message.Refusal)})
	}
	if len(parts) == 0 {
		return nil
	}

	item := map[string]any{"role": message.Role, "content": parts}
	if message.Name != nil {
		item["name"] = *message.Name
	}
	return item
}

// chatContentPartItem states a typed Chat content part as the generic item that
// sanitizeResponseAPIContentItem reads. Parameters: part is the Chat part. Returns:
// the item, or nil for a part without a value.
func chatContentPartItem(part model.MessageContent) map[string]any {
	switch {
	case part.Type == model.ContentTypeImageURL:
		if part.ImageURL == nil {
			return nil
		}
		return map[string]any{"type": "input_image", "image_url": part.ImageURL.Url, "detail": part.ImageURL.Detail}
	case part.Type == model.ContentTypeInputAudio:
		if part.InputAudio == nil {
			return nil
		}
		return map[string]any{"type": "input_audio", "input_audio": part.InputAudio}
	case part.Text == nil:
		return nil
	default:
		return map[string]any{"type": "text", "text": *part.Text}
	}
}

// flattenChatImageURL turns the image object of a Chat part into the URL and detail
// fields of the Responses API. Parameters: part is the decoded part, which is not
// modified. Returns: part itself, or a flattened copy.
func flattenChatImageURL(part map[string]any) map[string]any {
	image, ok := part["image_url"].(map[string]any)
	if !ok || part["type"] != "image_url" {
		return part
	}
	flat := maps.Clone(part)
	if url, ok := image["url"].(string); ok {
		flat["image_url"] = url
	}
	if detail, ok := image["detail"].(string); ok && detail != "" {
		flat["detail"] = detail
	}
	return flat
}

// sanitizeResponseAPIContentItem reduces a content part to the fields the Responses
// API accepts. Parameters: item is the decoded part and textContentType the type of
// text in the message's role. Returns: the new part, or nil when nothing is usable.
func sanitizeResponseAPIContentItem(item map[string]any, textContentType string) map[string]any {
	itemType, _ := item["type"].(string)
	kind := strings.ToLower(strings.TrimSpace(itemType))
	text, _ := item["text"].(string)
	if strings.TrimSpace(text) == "" {
		text = ""
	}

	switch kind {
	case "reasoning":
		// Reasoning of other providers may carry encrypted payloads that OpenAI cannot
		// verify. Its readable summary survives as text; without one it is dropped.
		if summary := extractReasoningSummaryText(item); summary != "" {
			text = summary
		}
	case "refusal":
		if refusal, _ := item["refusal"].(string); refusal != "" && textContentType == "output_text" {
			return map[string]any{"type": "refusal", "refusal": refusal}
		}
	case "input_text", "output_text":
		textContentType = kind
	case "input_image", "image_url":
		image := copyTextFields("input_image", item, "image_url", "file_id")
		if len(image) > 1 {
			maps.Copy(image, copyTextFields("input_image", item, "detail"))
			return image
		}
	case "input_audio":
		if audio := item["input_audio"]; audio != nil {
			return map[string]any{"type": "input_audio", "input_audio": audio}
		}
	case "input_file":
		if file := copyTextFields("input_file", item, "file_id", "file_url", "file_data", "filename"); len(file) > 1 {
			return file
		}
	}

	if text == "" {
		return nil
	}
	return map[string]any{"type": textContentType, "text": text}
}

// copyTextFields builds a content part from the text fields of another. Parameters:
// kind is the type of the new part, item the source and fields the names to copy
// when they are not blank. Returns: the new part.
func copyTextFields(kind string, item map[string]any, fields ...string) map[string]any {
	part := map[string]any{"type": kind}
	for _, field := range fields {
		if value, _ := item[field].(string); strings.TrimSpace(value) != "" {
			part[field] = value
		}
	}
	return part
}

// extractReasoningSummaryText joins the summary texts of a reasoning part.
// Parameters: item is the decoded part. Returns: the lines, or "" without a summary.
func extractReasoningSummaryText(item map[string]any) string {
	summary, _ := item["summary"].([]any)
	var lines []string
	for _, raw := range summary {
		entry, _ := raw.(map[string]any)
		text, _ := entry["text"].(string)
		if text = strings.TrimSpace(text); text != "" {
			lines = append(lines, text)
		}
	}
	return strings.Join(lines, "\n")
}

// ConvertChatCompletionToResponseAPI converts a Chat request to the Responses API.
// Parameters: request is the Chat request; its reasoning effort is normalized for the
// model in place. Returns: the Responses request, which shares the request's values.
func ConvertChatCompletionToResponseAPI(request *model.GeneralOpenAIRequest) *ResponseAPIRequest {
	responseReq := &ResponseAPIRequest{
		Model:             request.Model,
		Temperature:       request.Temperature,
		TopP:              request.TopP,
		Stream:            &request.Stream,
		User:              &request.User,
		Store:             request.Store,
		Metadata:          request.Metadata,
		ServiceTier:       request.ServiceTier,
		ParallelToolCalls: request.ParallelTooCalls,
		// Carries the client value plus any tenant-scoped forwarded value; only a
		// value the native OpenAI converter scoped is ever encoded upstream.
		PromptCacheKey: request.PromptCacheKey,
	}
	responseReq.Instructions, responseReq.Input = chatMessagesToResponseInput(request.Messages)

	// Prefer MaxCompletionTokens; fall back to MaxTokens for compatibility.
	if request.MaxCompletionTokens != nil && *request.MaxCompletionTokens > 0 {
		responseReq.MaxOutputTokens = request.MaxCompletionTokens
	} else if request.MaxTokens > 0 {
		responseReq.MaxOutputTokens = &request.MaxTokens
	}

	responseReq.setChatTools(request)
	// The request's own limit counts the calls of all tools, as the provider does.
	if request.MaxToolCalls != nil {
		responseReq.MaxToolCalls = request.MaxToolCalls
	}

	if !isModelSupportedReasoning(request.Model) {
		request.ReasoningEffort = nil
	} else {
		request.ReasoningEffort = normalizeReasoningEffortForModel(request.Model, request.ReasoningEffort)
		responseReq.Reasoning = &model.OpenAIResponseReasoning{
			Effort:  request.ReasoningEffort,
			Summary: new(DefaultResponseReasoningSummaryForModel(request.Model)),
		}
		// Ensure the default summary is compatible with the target model.
		_ = NormalizeResponseReasoningSummaryForModel(request.Model, responseReq.Reasoning)
	}

	if format := request.ResponseFormat; format != nil {
		text := &ResponseTextFormat{Type: format.Type}
		if schema := format.JsonSchema; schema != nil {
			text.Name, text.Description, text.Schema, text.Strict = schema.Name, schema.Description, schema.Schema, schema.Strict
		}
		responseReq.Text = &ResponseTextConfig{Format: text}
	}
	// Verbosity (GPT-5 series) belongs to the text settings here.
	if request.Verbosity != nil {
		if responseReq.Text == nil {
			responseReq.Text = &ResponseTextConfig{}
		}
		responseReq.Text.Verbosity = request.Verbosity
	}
	return responseReq
}

// chatMessagesToResponseInput converts a Chat conversation. Parameters: messages are
// the Chat messages. Returns: the instructions, taken from a leading system message
// or nil, and the input items.
func chatMessagesToResponseInput(messages []model.Message) (*string, ResponseAPIInput) {
	input := make(ResponseAPIInput, 0, len(messages))
	var instructions *string
	if len(messages) > 0 && messages[0].Role == "system" {
		instructions = new(messages[0].StringContent())
		messages = messages[1:]
	}

	customCalls := make(map[string]bool)
	for _, message := range messages {
		if message.Role == "tool" {
			input = append(input, chatToolResultItem(message, customCalls[message.ToolCallId]))
			continue
		}
		if converted := convertMessageToResponseAPIFormat(message); converted != nil {
			input = append(input, converted)
		}
		if message.Role != "assistant" {
			continue
		}
		for _, call := range message.ToolCalls {
			if item, ok := convertChatCustomCall(call); ok {
				customCalls[call.Id] = true
				input = append(input, item)
				continue
			}
			input = append(input, chatFunctionCallItem(call))
		}
	}
	return instructions, input
}

// chatFunctionCallItem converts a function call of the history. Parameters: call is
// the Chat tool call. Returns: the function_call item.
func chatFunctionCallItem(call model.Tool) map[string]any {
	item := toolItem("function_call", call.Id)
	if call.Function == nil {
		return item
	}
	if call.Function.Name != "" {
		item["name"] = call.Function.Name
	}
	if call.Function.Arguments != "" {
		item["arguments"] = call.Function.Arguments
	}
	return item
}

// chatToolResultItem converts a tool message. Parameters: message is the Chat message
// and custom marks the result of a custom tool, whose item has no ID of its own.
// Returns: the output item.
func chatToolResultItem(message model.Message, custom bool) map[string]any {
	item := toolItem("function_call_output", message.ToolCallId)
	if custom {
		item["type"] = customToolOutputType
		delete(item, "id")
	}
	item["output"] = message.StringContent()
	return item
}

// toolItem starts an input item of a tool call. Parameters: kind is the item type and
// callID the Chat tool-call ID. Returns: the item with the IDs the API expects.
func toolItem(kind, callID string) map[string]any {
	item := map[string]any{"type": kind}
	if callID != "" {
		item["id"], item["call_id"] = convertToolCallIDToResponseAPI(callID)
	}
	return item
}

// setChatTools converts the tools, legacy functions and tool choice of a Chat request.
// Parameters: request is the Chat request. Returns nothing.
func (responseReq *ResponseAPIRequest) setChatTools(request *model.GeneralOpenAIRequest) {
	// Sized from the tool list alone; append grows it for legacy functions and
	// web search without an overflow-prone sum of request-controlled lengths.
	tools := make([]ResponseAPITool, 0, len(request.Tools))
	searches := false
	for _, tool := range request.Tools {
		if tool.Type == "mcp" {
			tools = append(tools, ResponseAPITool{
				Type:            tool.Type,
				ServerLabel:     tool.ServerLabel,
				ServerUrl:       tool.ServerUrl,
				RequireApproval: tool.RequireApproval,
				AllowedTools:    tool.AllowedTools,
				Headers:         tool.Headers,
			})
		} else if search, ok := convertHostedSearchTool(tool, request.WebSearchOptions); ok {
			tools = append(tools, search)
			responseReq.limitToolCalls(tool.MaxUses)
			searches = true
		} else if custom, ok := convertChatCustomTool(tool); ok {
			tools = append(tools, custom)
		} else if tool.Function != nil {
			tools = append(tools, responseFunctionTool(tool.Type, tool.Function))
		}
		// The API has no other tool; the caller of the conversion refuses the
		// request, see tooling.TypedTools.
	}
	if len(request.Tools) > 0 && request.ToolChoice != nil {
		if forced, ok := forcedSearchChoice(request.ToolChoice, tools); ok {
			responseReq.ToolChoice = forced
		} else {
			responseReq.ToolChoice = responseChoice(request.ToolChoice)
		}
	}

	for _, function := range request.Functions {
		tools = append(tools, responseFunctionTool("function", &function))
	}
	if len(request.Functions) > 0 && request.FunctionCall != nil {
		responseReq.ToolChoice = responseChoice(request.FunctionCall)
	}

	if !searches && request.WebSearchOptions != nil {
		search, _ := convertHostedSearchTool(model.Tool{Type: webSearchToolType}, request.WebSearchOptions)
		tools = append(tools, search)
	}
	if len(tools) > 0 {
		responseReq.Tools = tools
	}
}

// responseFunctionTool converts a function definition. Parameters: kind is the tool
// type and function the Chat definition. Returns: the Responses tool, which states
// the definition both flat and nested.
func responseFunctionTool(kind string, function *model.Function) ResponseAPITool {
	parameters, _ := function.Parameters.(map[string]any)
	return ResponseAPITool{
		Type:        kind,
		Name:        function.Name,
		Description: function.Description,
		Parameters:  parameters,
		Function: &model.Function{
			Name:        function.Name,
			Description: function.Description,
			Parameters:  function.Parameters,
			Required:    function.Required,
			Strict:      function.Strict,
		},
	}
}

// responseChoice converts a Chat tool choice. Parameters: choice is the client's
// value. Returns: the Responses form, or choice itself when it needs no change.
func responseChoice(choice any) any {
	if normalized, changed := NormalizeToolChoiceForResponse(choice); changed {
		return normalized
	}
	return choice
}

// sanitizeToolChoiceAgainstTools replaces a forced choice of a tool that the request
// does not define. Parameters: choice is the client's tool choice and tools are the
// tools sent upstream. Returns: the normalized choice, or an automatic one.
func sanitizeToolChoiceAgainstTools(choice any, tools []model.Tool) any {
	normalized, _ := NormalizeToolChoice(choice)
	named, ok := normalized.(map[string]any)
	if !ok {
		return normalized
	}

	kind, _ := named["type"].(string)
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "tool":
	case "function":
		named, _ = named["function"].(map[string]any)
	default:
		return normalized
	}
	name, _ := named["name"].(string)
	if name == "" || slices.ContainsFunc(tools, func(tool model.Tool) bool {
		return tool.Function != nil && tool.Function.Name == name
	}) {
		return normalized
	}
	return map[string]any{"type": "auto"}
}
