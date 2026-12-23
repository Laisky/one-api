package openai_compatible

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/builtinname"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// claudeToolTypeWebSearch is the undated name of the web search tool.
const claudeToolTypeWebSearch = "web_search"

// ConvertClaudeRequest converts Claude Messages API request to OpenAI format for OpenAI-compatible adapters
func ConvertClaudeRequest(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	return convertClaudeRequest(c, request, claudeConversion{})
}

// ConvertClaudeRequestWithNativeMedia preserves media only for native-capable
// transports. Other OpenAI-compatible routes retain their established contract.
func ConvertClaudeRequestWithNativeMedia(c *gin.Context, request *model.ClaudeRequest) (any, error) {
	return convertClaudeRequest(c, request, claudeConversion{nativeMedia: true})
}

// claudeConversion selects how much of a Claude request the provider behind the Chat
// form can take.
type claudeConversion struct {
	// nativeMedia keeps media for transports with a native form of it.
	nativeMedia bool
	// keepTools never replaces a forced tool by a JSON schema response format. It is
	// for a request that is converted again: that provider's API has its own rules for
	// tools, and few of them know the format, so the tool would be lost.
	keepTools bool
}

// convertClaudeRequest converts a Claude Messages request to Chat Completions and
// marks the attempt as a Claude conversion. Parameters: c is the request context,
// request the Claude request and conversion the abilities of the destination.
// Returns: a *model.GeneralOpenAIRequest or an error for an invalid request.
func convertClaudeRequest(c *gin.Context, request *model.ClaudeRequest, conversion claudeConversion) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	if conversion.nativeMedia {
		if err := validateClaudeNativeMetadata(request); err != nil {
			return nil, err
		}
	}
	openaiRequest := &model.GeneralOpenAIRequest{
		Model:               request.Model,
		ExtraBody:           maps.Clone(request.ExtraBody),
		MaxCompletionTokens: &request.MaxTokens,
		Temperature:         request.Temperature,
		TopP:                request.TopP,
		Stream:              request.Stream != nil && *request.Stream,
	}
	// Stop is an interface: a nil slice in it would send "stop": null, which strict
	// upstreams reject and aws.ValidateUnsupportedParameters reports.
	if len(request.StopSequences) > 0 {
		openaiRequest.Stop = request.StopSequences
	}

	metaInfo := contextMeta(c)
	if _, exists := c.Get(ctxkey.Meta); !exists && c.Request != nil && c.Request.URL != nil {
		metaInfo = meta.GetByContext(c)
	}
	if isGemini4ClaudeDestination(metaInfo, request) {
		// MCP planning consumes this canonical DTO directly, so carry native
		// controls here before either dispatch path performs provider lowering.
		openaiRequest.OutputConfig = bytes.Clone(request.OutputConfig)
		openaiRequest.Thinking = request.Thinking
	}
	promoted, err := promoteStructuredTool(metaInfo, request, conversion)
	if err != nil {
		return nil, err
	}

	lowering := claudeLowering{nativeMedia: conversion.nativeMedia, cacheControl: servedByOpenRouter(metaInfo)}
	if lowering.cacheControl {
		if err := validateClaudeCacheControls(request.Messages); err != nil {
			return nil, err
		}
	}
	// System messages inside the conversation (Claude Code v2.1.154+, issue #350) were
	// folded into adjacent turns by the controller's mergeMidArraySystemMessages.
	system, err := claudeSystemContent(request.System, lowering)
	if err != nil {
		return nil, err
	}
	if system != nil {
		openaiRequest.Messages = append(openaiRequest.Messages, model.Message{Role: "system", Content: system})
	}
	for _, msg := range request.Messages {
		if blocks, ok := msg.Content.([]any); ok && conversion.nativeMedia {
			if err := validateClaudeNativeContent(blocks); err != nil {
				return nil, err
			}
		}
		openaiRequest.Messages = append(openaiRequest.Messages, convertClaudeMessageToOpenAI(msg, lowering)...)
	}

	if promoted != nil {
		openaiRequest.ResponseFormat = promoted
	} else {
		if len(request.Tools) > 0 {
			openaiRequest.Tools = ConvertClaudeToolsToChat(request.Tools)
		}
		if lowering.cacheControl {
			for i := range openaiRequest.Tools {
				control := request.Tools[i].CacheControl
				openaiRequest.Tools[i].CacheControl, openaiRequest.Tools[i].ForwardedCacheControl = control, control
			}
		}
		if request.ToolChoice != nil {
			openaiRequest.ToolChoice = normalizeClaudeToolChoice(request.ToolChoice)
		}
	}
	if lowering.cacheControl {
		if err := applyAutomaticCache(c, openaiRequest); err != nil {
			return nil, err
		}
	}

	// Mark this as a Claude Messages conversion for response handling
	c.Set(ctxkey.ClaudeMessagesConversion, true)
	c.Set(ctxkey.OriginalClaudeRequest, request)

	// Sanitize tool/function names so downstream providers with strict regex
	// validators (OpenAI, DeepSeek, Anthropic) accept the converted payload.
	// The reverse map stashed on c lets response handlers restore originals
	// before forwarding to the client.
	toolnamesafe.SanitizeRequestToolNames(c, openaiRequest)
	return openaiRequest, nil
}

// claudeSystemContent converts a Claude system prompt. Parameters: system is a string or a
// list of blocks, of which only text counts, and lowering selects whether their cache
// breakpoints stay. Returns: the content of the Chat system message, nil without a text, or
// an error for a malformed breakpoint.
func claudeSystemContent(system any, lowering claudeLowering) (any, error) {
	if blocks, ok := system.([]any); ok && lowering.cacheControl {
		if controlled, err := claudeSystemParts(blocks); err != nil {
			return nil, err
		} else if controlled != nil {
			return controlled, nil
		}
	}
	if text := ClaudeSystemText(system); text != "" {
		return text, nil
	}
	return nil, nil
}

// validateClaudeNativeContent checks the content blocks of a message for a provider with a
// native form of media. Parameter blocks is the content. Returns: a "validation failed"
// error, which callers answer with HTTP 400.
func validateClaudeNativeContent(blocks []any) error {
	for _, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok {
			return errors.New("validation failed: Claude content must contain objects")
		}
		if _, _, err := model.DecodeClaudeMediaPart(block); err != nil {
			return errors.Wrap(err, "validation failed: Claude media")
		}
	}
	return validateClaudeNativeToolResults(blocks)
}

// promoteStructuredTool replaces a forced tool that only describes the form of the answer by
// a JSON schema response format. Parameters: metaInfo is the request meta or nil, request the
// Claude request and conversion the abilities of the destination. Returns: the format, nil
// when the tool stays a tool, or an error for a malformed output configuration.
func promoteStructuredTool(metaInfo *meta.Meta, request *model.ClaudeRequest, conversion claudeConversion) (*model.ResponseFormat, error) {
	schema := structuredToolSchema(request)
	if schema == nil || conversion.nativeMedia || conversion.keepTools || structuredPromotionDisabled(metaInfo) {
		return nil, nil
	}
	// Keep real tools and the forced choice when a native format already
	// specifies output constraints; implicit promotion would erase both.
	explicitFormat, err := hasExplicitGemini4OutputFormat(metaInfo, request)
	if err != nil {
		return nil, errors.Wrap(err, "decide Claude structured tool promotion")
	}
	if explicitFormat {
		return nil, nil
	}
	return &model.ResponseFormat{Type: "json_schema", JsonSchema: schema}, nil
}

// structuredPromotionDisabled reports whether the destination does not take a JSON schema
// response format. Parameter metaInfo is the request meta, which may be nil.
func structuredPromotionDisabled(metaInfo *meta.Meta) bool {
	if metaInfo == nil {
		return false
	}
	return metaInfo.ChannelType == channeltype.DeepSeek ||
		(metaInfo.ChannelType == channeltype.OpenAICompatible && strings.Contains(strings.ToLower(metaInfo.ActualModelName), "deepseek"))
}

// normalizeClaudeBuiltinToolType maps the web search tool, whose documented types
// carry a version date such as web_search_20250305, to the name OpenAI-compatible
// upstreams use. Parameters: toolType is the declared type. Returns: "web_search",
// or the trimmed type of any other tool.
func normalizeClaudeBuiltinToolType(toolType string) string {
	if builtinname.Normalize(toolType) == claudeToolTypeWebSearch {
		return claudeToolTypeWebSearch
	}
	// Every other type keeps its spelling, so local tool planning and admission
	// handle it explicitly. Deferred tool discovery is not a web search.
	return strings.TrimSpace(toolType)
}

// convertClaudeMessageToOpenAI converts one Claude message. Parameters: msg is the
// message and lowering selects what is kept beside text and tools. Returns: the Chat
// messages in order.
func convertClaudeMessageToOpenAI(msg model.ClaudeMessage, lowering claudeLowering) []model.Message {
	switch content := msg.Content.(type) {
	case string:
		return []model.Message{{Role: msg.Role, Content: content}}
	case []any:
		return convertClaudeBlocks(msg.Role, content, lowering)
	default:
		return []model.Message{{Role: msg.Role, Content: jsonString(content)}}
	}
}

// jsonString returns value as JSON text, empty when it cannot be encoded.
func jsonString(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// convertClaudeBlocks converts the content blocks of one Claude message. Parameters:
// role is its role, blocks its content and lowering selects what is kept beside text
// and tools. Returns: the Chat messages in order.
func convertClaudeBlocks(role string, blocks []any, lowering claudeLowering) []model.Message {
	native := lowering.nativeMedia
	var result []model.Message
	pending := model.Message{Role: role}
	var parts []model.MessageContent
	// flush ends the message before a tool result, which is a message of its own.
	flush := func() {
		if len(parts) > 0 {
			pending.Content = parts
		} else if len(pending.ToolCalls) > 0 {
			pending.Content = ""
		}
		if pending.Content != nil {
			result = append(result, pending)
		}
		pending, parts = model.Message{Role: role}, nil
	}
	addPart := func(part model.MessageContent, block map[string]any) {
		if native {
			index := len(parts)
			pending.NativePartOrder = append(pending.NativePartOrder, model.NativePartReference{ContentIndex: &index})
		}
		parts = append(parts, part)
		lowering.keepBreakpoint(parts, block)
	}

	for _, raw := range blocks {
		block, ok := raw.(map[string]any)
		if !ok || len(block) == 0 {
			continue
		}
		if native {
			if part, recognized, err := model.DecodeClaudeMediaPart(block); recognized && err == nil {
				addPart(part, nil)
				continue
			}
		}
		switch kind, _ := block["type"].(string); kind {
		case "text":
			if text, ok := block["text"].(string); ok {
				addPart(model.MessageContent{Type: model.ContentTypeText, Text: &text, ExtraContent: claudeNativePartMetadata(block, native)}, block)
			}
		case "image":
			if part, ok := claudeImageBlockPart(block); ok {
				addPart(part, block)
			}
		case "tool_use", "server_tool_use":
			call := model.Tool{Type: "function", Function: &model.Function{}}
			call.Id, _ = block["id"].(string)
			call.Function.Name, _ = block["name"].(string)
			arguments := ""
			if input := block["input"]; input != nil {
				arguments = jsonString(input)
			}
			call.Function.Arguments = arguments
			if kind == "tool_use" {
				call.ExtraContent = claudeNativePartMetadata(block, native)
			}
			if native {
				index := len(pending.ToolCalls)
				pending.NativePartOrder = append(pending.NativePartOrder, model.NativePartReference{ToolCallIndex: &index})
			}
			pending.ToolCalls = append(pending.ToolCalls, call)
		case "thinking", "redacted_thinking":
			// Signatures are not carried over: the OpenAI format has no field for them, and
			// the provider generates its own reasoning.
			if thinking, _ := block["thinking"].(string); thinking != "" {
				if earlier := pending.Thinking; earlier != nil {
					thinking = *earlier + "\n" + thinking
				}
				pending.Thinking = &thinking
			}
		case "tool_result":
			flush()
			message := convertClaudeToolResultBlock(block, native)
			lowering.keepToolResultBreakpoint(message, block)
			result = append(result, *message)
		default:
			// Preserve unexpected blocks as JSON text to avoid silent data loss
			text := jsonString(block)
			addPart(model.MessageContent{Type: model.ContentTypeText, Text: &text}, block)
		}
	}
	flush()
	return result
}

// convertClaudeToolResultBlock lowers one Claude tool_result block to a Chat tool message.
// Parameters: block is the decoded tool_result and native selects native-media routes,
// which additionally retain media-bearing results as ordered ToolResultParts. Returns
// the tool message. Content always keeps the established flattened text so non-native
// consumers observe unchanged behavior.
func convertClaudeToolResultBlock(block map[string]any, native bool) *model.Message {
	message := &model.Message{Role: "tool", ToolResultIsError: block["is_error"] == true}
	for _, field := range []string{"tool_call_id", "tool_use_id", "id"} {
		if message.ToolCallId == "" {
			message.ToolCallId, _ = block[field].(string)
		}
	}
	text := extractClaudeToolResultContent(block["content"])
	if text == "" {
		text, _ = block["text"].(string)
	}
	message.Content = text
	if name, _ := block["name"].(string); name != "" {
		message.Name = &name
	}
	if native {
		message.ToolResultParts = claudeToolResultParts(block["content"])
	}
	return message
}

// extractClaudeToolResultContent returns the text of a tool result. Parameter content is a
// string or a list of blocks, of which text counts as it is and others as JSON; any other
// value becomes JSON too.
func extractClaudeToolResultContent(content any) string {
	switch value := content.(type) {
	case nil:
		return ""
	case string:
		return value
	case []any:
		var text strings.Builder
		for _, raw := range value {
			block, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if kind, _ := block["type"].(string); strings.EqualFold(kind, "text") {
				part, _ := block["text"].(string)
				text.WriteString(part)
				continue
			}
			text.WriteString(jsonString(block))
		}
		return text.String()
	}
	return jsonString(content)
}

// normalizeClaudeToolChoice converts a Claude tool_choice to its Chat form. Parameter choice
// is the decoded value, which stays unchanged. Returns: a string for a mode, or an object
// with type function and the name below function, also when the caller named a tool at the
// top level.
func normalizeClaudeToolChoice(choice any) any {
	object, ok := choice.(map[string]any)
	if !ok {
		return choice
	}
	kind, _ := object["type"].(string)
	kind = strings.ToLower(strings.TrimSpace(kind))
	name, _ := object["name"].(string)
	converted := maps.Clone(object)
	switch kind {
	case "none", "auto", "required":
		return kind
	case "any":
		return "required"
	case "tool":
		converted["type"] = "function"
		delete(converted, "name")
	case "function":
		if name == "" {
			return converted
		}
		delete(converted, "name")
	default:
		return converted
	}
	function, _ := object["function"].(map[string]any)
	if function = maps.Clone(function); function == nil {
		function = map[string]any{}
	}
	if name != "" && function["name"] == nil {
		function["name"] = name
	}
	if len(function) > 0 {
		converted["function"] = function
	}
	return converted
}

// structuredToolSchema recognizes a request that uses its only tool, which it forces, as a
// description of the answer: the schema is closed, the texts ask for structured output, and
// no tool was called yet. Parameter request is the Claude request. Returns: a copy of the
// schema, nil for every other request.
func structuredToolSchema(request *model.ClaudeRequest) *model.JSONSchema {
	if len(request.Tools) != 1 || containsClaudeToolUsage(request.Messages) {
		return nil
	}
	tool := request.Tools[0]
	schema, _ := tool.InputSchema.(map[string]any)
	open, stated := schema["additionalProperties"].(bool)
	forced := forcedToolName(request.ToolChoice)
	if !stated || open || strings.TrimSpace(forced) == "" || !strings.EqualFold(forced, tool.Name) || !hasStructuredIntent(request, tool.Description) {
		return nil
	}
	strict := true
	return &model.JSONSchema{Name: tool.Name, Description: strings.TrimSpace(tool.Description), Schema: deepCopyJSON(schema).(map[string]any), Strict: &strict}
}

// forcedToolName returns the tool that a Claude tool_choice names, empty without one.
// Parameter choice is the decoded value.
func forcedToolName(choice any) string {
	if name, ok := choice.(string); ok {
		return name
	}
	object, _ := choice.(map[string]any)
	if name, _ := object["name"].(string); strings.TrimSpace(name) != "" {
		return name
	}
	function, _ := object["function"].(map[string]any)
	name, _ := function["name"].(string)
	return name
}

// containsClaudeToolUsage reports whether a conversation holds tool calls or their results.
// Parameter messages is the conversation.
func containsClaudeToolUsage(messages []model.ClaudeMessage) bool {
	for _, message := range messages {
		blocks, _ := message.Content.([]any)
		for _, raw := range blocks {
			block, _ := raw.(map[string]any)
			kind, _ := block["type"].(string)
			switch strings.ToLower(kind) {
			case "tool_use", "tool_result", "server_tool_use", "tool_search_tool_result":
				return true
			}
		}
	}
	return false
}

// deepCopyJSON returns an independent copy of a decoded JSON value.
func deepCopyJSON(value any) any {
	switch value := value.(type) {
	case map[string]any:
		clone := maps.Clone(value)
		for name, member := range clone {
			clone[name] = deepCopyJSON(member)
		}
		return clone
	case []any:
		clone := slices.Clone(value)
		for i, member := range clone {
			clone[i] = deepCopyJSON(member)
		}
		return clone
	}
	return value
}

// hasStructuredIntent reports whether the texts of a request ask for structured output.
// Parameters: request is the Claude request and description the one of its tool.
func hasStructuredIntent(request *model.ClaudeRequest, description string) bool {
	texts := []string{description, relayadaptor.ExtractClaudeContentText(request.System)}
	for _, message := range request.Messages {
		texts = append(texts, relayadaptor.ExtractClaudeContentText(message.Content))
	}
	return slices.ContainsFunc(texts, func(text string) bool {
		text = strings.ToLower(text)
		return strings.Contains(text, "json") || strings.Contains(text, "structured") || strings.Contains(text, "schema") || strings.Contains(text, "fields")
	})
}

// HandleClaudeMessagesResponse relays an answer to a request that ConvertClaudeRequest
// converted, and any other answer with handler. Parameters: c is the request context, resp
// the provider's answer, meta the request and handler the buffered Chat handler. Returns: the
// usage, nil for a buffered Claude answer, which the controller forwards and settles from
// the context, and the failure if any.
func HandleClaudeMessagesResponse(c *gin.Context, resp *http.Response, meta *meta.Meta, handler func(*gin.Context, *http.Response, int, string) (*model.ErrorWithStatusCode, *model.Usage)) (*model.Usage, *model.ErrorWithStatusCode) {
	if !c.GetBool(ctxkey.ClaudeMessagesConversion) {
		failure, usage := handler(c, resp, meta.PromptTokens, meta.ActualModelName)
		return usage, failure
	}
	if meta.IsStream {
		return ConvertOpenAIStreamToClaudeSSE(c, resp, meta.PromptTokens, meta.ActualModelName)
	}
	converted, failure := ConvertOpenAIResponseToClaudeResponse(c, resp)
	if failure == nil {
		c.Set(ctxkey.ConvertedResponse, converted)
	}
	return nil, failure
}
