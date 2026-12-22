package openai_compatible

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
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
	nativeMedia := conversion.nativeMedia
	if nativeMedia {
		if err := validateClaudeNativeMetadata(request); err != nil {
			return nil, err
		}
	}

	// Convert Claude Messages API request to OpenAI format first
	openaiRequest := &model.GeneralOpenAIRequest{
		Model:               request.Model,
		ExtraBody:           maps.Clone(request.ExtraBody),
		MaxCompletionTokens: &request.MaxTokens,
		Temperature:         request.Temperature,
		TopP:                request.TopP,
		Stream:              request.Stream != nil && *request.Stream,
	}

	// GeneralOpenAIRequest.Stop is `any`, and `omitempty` does not omit a non-nil
	// interface that holds a nil slice. Assigning StopSequences unconditionally
	// therefore put `"stop": null` on the wire for every request without stop
	// sequences, which strict OpenAI-compatible upstreams reject, and which made
	// aws.ValidateUnsupportedParameters report a stop parameter that was never sent.
	if len(request.StopSequences) > 0 {
		openaiRequest.Stop = request.StopSequences
	}

	schemaName, schemaPayload, schemaDescription, promoteStructured := detectStructuredToolSchema(request)
	var metaInfo *meta.Meta
	if c != nil {
		if cached, exists := c.Get(ctxkey.Meta); exists {
			if stored, ok := cached.(*meta.Meta); ok {
				metaInfo = stored
			}
		} else if c.Request != nil && c.Request.URL != nil {
			metaInfo = meta.GetByContext(c)
		}
	}
	if isGemini4ClaudeDestination(metaInfo, request) {
		// MCP planning consumes this canonical DTO directly, so carry native
		// controls here before either dispatch path performs provider lowering.
		openaiRequest.OutputConfig = bytes.Clone(request.OutputConfig)
		openaiRequest.Thinking = request.Thinking
	}
	if promoteStructured && (nativeMedia || conversion.keepTools || structuredPromotionDisabled(metaInfo)) {
		promoteStructured = false
	}
	if promoteStructured {
		explicitFormat, err := hasExplicitGemini4OutputFormat(metaInfo, request)
		if err != nil {
			return nil, errors.Wrap(err, "decide Claude structured tool promotion")
		}
		// Keep real tools and the forced choice when a native format already
		// specifies output constraints; implicit promotion would erase both.
		promoteStructured = !explicitFormat
	}
	if promoteStructured {
		strict := true
		openaiRequest.ResponseFormat = &model.ResponseFormat{
			Type: "json_schema",
			JsonSchema: &model.JSONSchema{
				Name:        schemaName,
				Description: schemaDescription,
				Schema:      schemaPayload,
				Strict:      &strict,
			},
		}
		openaiRequest.ToolChoice = nil
	}

	lowering := claudeLowering{nativeMedia: nativeMedia, cacheControl: servedByOpenRouter(metaInfo)}
	if lowering.cacheControl {
		if err := validateClaudeCacheControls(request.Messages); err != nil {
			return nil, err
		}
	}

	// Convert system message if present.
	//
	// Mid-array role:"system" messages (Claude Code v2.1.154+, issue #350) are
	// already folded into adjacent turns upstream by the controller's
	// mergeMidArraySystemMessages, so request.Messages carries no system role here
	// and the head System field is untouched (cache-preserving).
	if request.System != nil {
		switch system := request.System.(type) {
		case string:
			if system != "" {
				openaiRequest.Messages = append(openaiRequest.Messages, model.Message{
					Role:    "system",
					Content: system,
				})
			}
		case []any:
			if lowering.cacheControl {
				controlled, err := claudeSystemParts(system)
				if err != nil {
					return nil, err
				}
				if controlled != nil {
					openaiRequest.Messages = append(openaiRequest.Messages, model.Message{Role: "system", Content: controlled})
					break
				}
			}
			// Extract text parts and join; ignore non-text
			var parts []string
			for _, block := range system {
				if blockMap, ok := block.(map[string]any); ok {
					if t, ok := blockMap["type"].(string); ok && t == "text" {
						if text, exists := blockMap["text"]; exists {
							if textStr, ok := text.(string); ok && textStr != "" {
								parts = append(parts, textStr)
							}
						}
					}
				}
			}
			if len(parts) > 0 {
				openaiRequest.Messages = append(openaiRequest.Messages, model.Message{
					Role:    "system",
					Content: strings.Join(parts, "\n"),
				})
			}
		}
	}

	// Convert messages
	for _, msg := range request.Messages {
		if nativeMedia {
			if blocks, ok := msg.Content.([]any); ok {
				for _, raw := range blocks {
					block, ok := raw.(map[string]any)
					if !ok {
						return nil, errors.New("validation failed: Claude content must contain objects")
					}
					if _, _, err := model.DecodeClaudeMediaPart(block); err != nil {
						return nil, errors.Wrap(err, "validation failed: Claude media")
					}
				}
				if err := validateClaudeNativeToolResults(blocks); err != nil {
					return nil, err
				}
			}
		}
		converted := convertClaudeMessageToOpenAI(msg, lowering)
		openaiRequest.Messages = append(openaiRequest.Messages, converted...)
	}

	// Convert tools if present
	if !promoteStructured && len(request.Tools) > 0 {
		openaiRequest.Tools = ConvertClaudeToolsToChat(request.Tools)
		if lowering.cacheControl {
			for i := range openaiRequest.Tools {
				control := request.Tools[i].CacheControl
				openaiRequest.Tools[i].CacheControl, openaiRequest.Tools[i].ForwardedCacheControl = control, control
			}
		}
	}
	if lowering.cacheControl {
		if err := applyAutomaticCache(c, openaiRequest); err != nil {
			return nil, err
		}
	}

	// Convert tool choice if present
	if request.ToolChoice != nil {
		openaiRequest.ToolChoice = normalizeClaudeToolChoice(request.ToolChoice)
		if promoteStructured {
			openaiRequest.ToolChoice = nil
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

func structuredPromotionDisabled(metaInfo *meta.Meta) bool {
	if metaInfo == nil {
		return false
	}

	lowerModel := strings.ToLower(strings.TrimSpace(metaInfo.ActualModelName))
	switch metaInfo.ChannelType {
	case channeltype.DeepSeek:
		return true
	case channeltype.OpenAICompatible:
		if strings.Contains(lowerModel, "deepseek") {
			return true
		}
	}

	return false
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

type pendingOpenAIMessage struct {
	message      model.Message
	contentParts []model.MessageContent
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
		if b, err := json.Marshal(content); err == nil {
			return []model.Message{{Role: msg.Role, Content: string(b)}}
		}
		return []model.Message{{Role: msg.Role, Content: ""}}
	}
}

// convertClaudeBlocks converts the content blocks of one Claude message. Parameters:
// role is its role, blocks its content and lowering selects what is kept beside text
// and tools. Returns: the Chat messages in order.
func convertClaudeBlocks(role string, blocks []any, lowering claudeLowering) []model.Message {
	native := lowering.nativeMedia
	var (
		result  []model.Message
		pending *pendingOpenAIMessage
	)

	flush := func() {
		if pending == nil {
			return
		}
		msg := pending.message
		if len(pending.contentParts) > 0 {
			snapshot := make([]model.MessageContent, len(pending.contentParts))
			copy(snapshot, pending.contentParts)
			msg.Content = snapshot
		}
		if msg.Content == nil && len(msg.ToolCalls) > 0 {
			msg.Content = ""
		}
		if msg.Content != nil || len(msg.ToolCalls) > 0 || msg.ToolCallId != "" {
			result = append(result, msg)
		}
		pending = nil
	}

	ensurePending := func() *pendingOpenAIMessage {
		if pending == nil {
			pending = &pendingOpenAIMessage{message: model.Message{Role: role}}
		}
		return pending
	}

	for _, raw := range blocks {
		blockMap, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		bt, _ := blockMap["type"].(string)
		if native {
			if part, recognized, err := model.DecodeClaudeMediaPart(blockMap); recognized && err == nil {
				msg := ensurePending()
				recordClaudeNativePart(msg, false, native)
				msg.contentParts = append(msg.contentParts, part)
				continue
			}
		}
		switch bt {
		case "text":
			if text, ok := blockMap["text"].(string); ok {
				msg := ensurePending()
				textCopy := text
				recordClaudeNativePart(msg, false, native)
				msg.contentParts = append(msg.contentParts, model.MessageContent{Type: model.ContentTypeText, Text: &textCopy, ExtraContent: claudeNativePartMetadata(blockMap, native)})
				lowering.keepBreakpoint(msg.contentParts, blockMap)
			}
		case "image":
			if part, ok := claudeImageBlockPart(blockMap); ok {
				msg := ensurePending()
				recordClaudeNativePart(msg, false, native)
				msg.contentParts = append(msg.contentParts, part)
				lowering.keepBreakpoint(msg.contentParts, blockMap)
			}
		case "tool_use":
			id, _ := blockMap["id"].(string)
			name, _ := blockMap["name"].(string)
			msg := ensurePending()
			var argsStr string
			if input := blockMap["input"]; input != nil {
				if inputBytes, err := json.Marshal(input); err == nil {
					argsStr = string(inputBytes)
				}
			}
			recordClaudeNativePart(msg, true, native)
			msg.message.ToolCalls = append(msg.message.ToolCalls, model.Tool{
				Id:           id,
				Type:         "function",
				ExtraContent: claudeNativePartMetadata(blockMap, native),
				Function: &model.Function{
					Name:      name,
					Arguments: argsStr,
				},
			})
		case "server_tool_use":
			id, _ := blockMap["id"].(string)
			name, _ := blockMap["name"].(string)
			msg := ensurePending()
			var argsStr string
			if input := blockMap["input"]; input != nil {
				if inputBytes, err := json.Marshal(input); err == nil {
					argsStr = string(inputBytes)
				}
			}
			recordClaudeNativePart(msg, true, native)
			msg.message.ToolCalls = append(msg.message.ToolCalls, model.Tool{
				Id:   id,
				Type: "function",
				Function: &model.Function{
					Name:      name,
					Arguments: argsStr,
				},
			})
		case "thinking", "redacted_thinking":
			// Map Claude thinking blocks to OpenAI reasoning content.
			// Signatures are intentionally not carried over since the OpenAI
			// format has no equivalent field; the upstream OpenAI-compatible
			// provider will generate its own reasoning tokens.
			if thinking, ok := blockMap["thinking"].(string); ok && thinking != "" {
				msg := ensurePending()
				if earlier := msg.message.Thinking; earlier != nil {
					thinking = *earlier + "\n" + thinking
				}
				msg.message.Thinking = &thinking
			}
		case "tool_result":
			flush()
			if toolMsg := convertClaudeToolResultBlock(blockMap, native); toolMsg != nil {
				lowering.keepToolResultBreakpoint(toolMsg, blockMap)
				result = append(result, *toolMsg)
			}
		default:
			// Preserve unexpected blocks as JSON text to avoid silent data loss
			if len(blockMap) > 0 {
				msg := ensurePending()
				if encoded, err := json.Marshal(blockMap); err == nil {
					text := string(encoded)
					recordClaudeNativePart(msg, false, native)
					msg.contentParts = append(msg.contentParts, model.MessageContent{Type: model.ContentTypeText, Text: &text})
					lowering.keepBreakpoint(msg.contentParts, blockMap)
				}
			}
		}
	}

	flush()
	return result
}

// convertClaudeToolResultBlock lowers one Claude tool_result block to a Chat tool message.
// Parameters: block is the decoded tool_result and native selects native-media routes,
// which additionally retain media-bearing results as ordered ToolResultParts. Returns
// the tool message, or nil for a nil block. Content always keeps the established
// flattened text so non-native consumers observe unchanged behavior.
func convertClaudeToolResultBlock(block map[string]any, native bool) *model.Message {
	if block == nil {
		return nil
	}
	toolCallID, _ := block["tool_call_id"].(string)
	if toolCallID == "" {
		toolCallID, _ = block["tool_use_id"].(string)
	}
	if toolCallID == "" {
		toolCallID, _ = block["id"].(string)
	}

	contentStr := extractClaudeToolResultContent(block["content"])
	if contentStr == "" {
		if text, ok := block["text"].(string); ok {
			contentStr = text
		}
	}

	toolMsg := model.Message{
		Role:              "tool",
		ToolCallId:        toolCallID,
		ToolResultIsError: block["is_error"] == true,
	}
	if contentStr != "" {
		toolMsg.Content = contentStr
	} else {
		toolMsg.Content = ""
	}
	if name, ok := block["name"].(string); ok && name != "" {
		toolMsg.Name = &name
	}
	if native {
		toolMsg.ToolResultParts = claudeToolResultParts(block["content"])
	}
	return &toolMsg
}

func extractClaudeToolResultContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []any:
		var builder strings.Builder
		for _, raw := range v {
			itemMap, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			typeStr, _ := itemMap["type"].(string)
			if strings.EqualFold(typeStr, "text") {
				if txt, ok := itemMap["text"].(string); ok {
					builder.WriteString(txt)
				}
				continue
			}
			if encoded, err := json.Marshal(itemMap); err == nil {
				builder.WriteString(string(encoded))
			}
		}
		return builder.String()
	case map[string]any:
		if encoded, err := json.Marshal(v); err == nil {
			return string(encoded)
		}
	}
	if content == nil {
		return ""
	}
	if encoded, err := json.Marshal(content); err == nil {
		return string(encoded)
	}
	return fmt.Sprintf("%v", content)
}

// normalizeClaudeToolChoice adapts Claude tool_choice payloads to the OpenAI ChatCompletion schema.
// Claude clients often set type=tool with a top-level name; OpenAI-compatible upstreams expect
// type=function with the name nested under the function field.
func normalizeClaudeToolChoice(choice any) any {
	switch src := choice.(type) {
	case map[string]any:
		typeVal, _ := src["type"].(string)
		kind := strings.ToLower(strings.TrimSpace(typeVal))
		// Chat uses strings for modes. An object is a named function choice.
		switch kind {
		case "none", "auto", "required":
			return kind
		case "any":
			return "required"
		}
		cloned := maps.Clone(src)
		switch kind {
		case "tool":
			name, _ := cloned["name"].(string)
			var fn map[string]any
			if existing, ok := cloned["function"].(map[string]any); ok {
				fn = cloneMap(existing)
			} else {
				fn = map[string]any{}
			}
			if name != "" && fn["name"] == nil {
				fn["name"] = name
			}
			if len(fn) > 0 {
				cloned["function"] = fn
			}
			cloned["type"] = "function"
			delete(cloned, "name")
		case "function":
			if name, ok := cloned["name"].(string); ok && name != "" {
				fn, _ := cloned["function"].(map[string]any)
				if fn == nil {
					fn = map[string]any{}
				}
				if fn["name"] == nil {
					fn["name"] = name
				}
				cloned["function"] = fn
				delete(cloned, "name")
			}
		}
		return cloned
	default:
		return choice
	}
}

// cloneMap returns a shallow copy of a map[string]any. It avoids mutating caller state when normalizing payloads.
func cloneMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	cloned := make(map[string]any, len(input))
	maps.Copy(cloned, input)
	return cloned
}

// detectStructuredToolSchema inspects the Claude request for the single-tool structured output pattern.
// It returns the promoted schema name, schema payload, optional description, and a boolean indicating detection success.
func detectStructuredToolSchema(request *model.ClaudeRequest) (string, map[string]any, string, bool) {
	if request == nil {
		return "", nil, "", false
	}
	if len(request.Tools) != 1 {
		return "", nil, "", false
	}
	if containsClaudeToolUsage(request.Messages) {
		return "", nil, "", false
	}
	tool := request.Tools[0]
	choiceName, hasChoice := extractToolChoiceName(request.ToolChoice)
	if !hasChoice || !strings.EqualFold(choiceName, tool.Name) {
		return "", nil, "", false
	}
	schemaMap, ok := tool.InputSchema.(map[string]any)
	if !ok || len(schemaMap) == 0 {
		return "", nil, "", false
	}
	if !schemaIndicatesStructured(schemaMap) {
		return "", nil, "", false
	}
	if !hasStructuredIntent(request, tool.Description) {
		return "", nil, "", false
	}
	return tool.Name, deepCopyMapAny(schemaMap), strings.TrimSpace(tool.Description), true
}

// extractToolChoiceName extracts the tool name from a Claude tool_choice payload and reports whether a name was found.
func extractToolChoiceName(toolChoice any) (string, bool) {
	switch v := toolChoice.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return "", false
		}
		return v, true
	case map[string]any:
		if name, ok := v["name"].(string); ok && strings.TrimSpace(name) != "" {
			return name, true
		}
		if fn, ok := v["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok && strings.TrimSpace(name) != "" {
				return name, true
			}
		}
	}
	return "", false
}

// containsClaudeToolUsage reports whether the Claude message list already embeds tool_use or tool_result blocks.
// Such requests represent real tool invocation flows and should not be promoted to structured output.
func containsClaudeToolUsage(messages []model.ClaudeMessage) bool {
	for _, msg := range messages {
		switch content := msg.Content.(type) {
		case []any:
			for _, entry := range content {
				block, ok := entry.(map[string]any)
				if !ok {
					continue
				}
				typeStr, _ := block["type"].(string)
				if strings.EqualFold(typeStr, "tool_use") ||
					strings.EqualFold(typeStr, "tool_result") ||
					strings.EqualFold(typeStr, "server_tool_use") ||
					strings.EqualFold(typeStr, "tool_search_tool_result") {
					return true
				}
			}
		}
	}
	return false
}

// deepCopyMapAny creates a deep copy of a map[string]any to prevent accidental mutation of the caller-provided schema.
func deepCopyMapAny(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	dup := make(map[string]any, len(input))
	for k, v := range input {
		dup[k] = deepCopyValue(v)
	}
	return dup
}

// deepCopySliceAny creates a deep copy of a []any to support deepCopyMapAny recursion.
func deepCopySliceAny(input []any) []any {
	if input == nil {
		return nil
	}
	dup := make([]any, len(input))
	for idx, v := range input {
		dup[idx] = deepCopyValue(v)
	}
	return dup
}

// deepCopyValue performs a recursive deep copy for arbitrary JSON-like structures.
func deepCopyValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return deepCopyMapAny(typed)
	case []any:
		return deepCopySliceAny(typed)
	default:
		return typed
	}
}

// schemaIndicatesStructured ensures the schema includes explicit structured-output hints such as additionalProperties=false.
func schemaIndicatesStructured(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	apRaw, exists := schema["additionalProperties"]
	if !exists {
		return false
	}
	ap, ok := apRaw.(bool)
	if !ok || ap {
		return false
	}
	return true
}

// hasStructuredIntent inspects request messages and tool metadata for keywords suggesting structured JSON output.
func hasStructuredIntent(request *model.ClaudeRequest, toolDescription string) bool {
	keywords := []string{"json", "structured", "schema", "fields"}
	if containsKeyword(toolDescription, keywords) {
		return true
	}
	if request == nil {
		return false
	}
	if request.System != nil {
		if containsKeyword(extractClaudeContentText(request.System), keywords) {
			return true
		}
	}
	for _, msg := range request.Messages {
		if containsKeyword(extractClaudeContentText(msg.Content), keywords) {
			return true
		}
	}
	return false
}

// containsKeyword reports whether the provided text contains any of the keywords (case-insensitive).
func containsKeyword(text string, keywords []string) bool {
	if strings.TrimSpace(text) == "" {
		return false
	}
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// extractClaudeContentText flattens Claude content payloads to a single text blob for keyword matching.
func extractClaudeContentText(content any) string {
	return relayadaptor.ExtractClaudeContentText(content)
}

// HandleClaudeMessagesResponse handles Claude Messages response conversion for OpenAI-compatible adapters
// This should be called in the adapter's DoResponse method when ClaudeMessagesConversion flag is set
func HandleClaudeMessagesResponse(c *gin.Context, resp *http.Response, meta *meta.Meta, handler func(*gin.Context, *http.Response, int, string) (*model.ErrorWithStatusCode, *model.Usage)) (*model.Usage, *model.ErrorWithStatusCode) {
	// Check if this is a Claude Messages conversion
	if isClaudeConversion, exists := c.Get(ctxkey.ClaudeMessagesConversion); !exists || !isClaudeConversion.(bool) {
		// Not a Claude Messages conversion, proceed normally
		errWithStatus, usage := handler(c, resp, meta.PromptTokens, meta.ActualModelName)
		return usage, errWithStatus
	}

	// Claude Messages conversion path
	if meta.IsStream {
		// Convert OpenAI-compatible SSE to Claude-native SSE, write to client, return usage
		usage, convErr := ConvertOpenAIStreamToClaudeSSE(c, resp, meta.PromptTokens, meta.ActualModelName)
		if convErr != nil {
			return nil, convErr
		}
		return usage, nil
	}

	// Non-stream: convert to Claude JSON and let controller forward it
	claudeResp, convErr := ConvertOpenAIResponseToClaudeResponse(c, resp)
	if convErr != nil {
		return nil, convErr
	}
	c.Set(ctxkey.ConvertedResponse, claudeResp)
	return nil, nil
}
