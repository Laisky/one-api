package model

import (
	"encoding/json"
	"strings"
)

// ReasoningFormat is the format of reasoning content,
// can be set by the reasoning_format parameter in the request url.
type ReasoningFormat string

const (
	ReasoningFormatUnspecified ReasoningFormat = ""
	// ReasoningFormatReasoningContent is the reasoning format used by deepseek official API
	ReasoningFormatReasoningContent ReasoningFormat = "reasoning_content"
	// ReasoningFormatReasoning is the reasoning format used by openrouter
	ReasoningFormatReasoning ReasoningFormat = "reasoning"

	// ReasoningFormatThinkTag is the reasoning format used by 3rd party deepseek-r1 providers.
	//
	// Deprecated: I believe <think> is a very poor format, especially in stream mode, it is difficult to extract and convert.
	// Considering that only a few deepseek-r1 third-party providers use this format, it has been decided to no longer support it.
	// ReasoningFormatThinkTag ReasoningFormat = "think-tag"

	// ReasoningFormatThinking is the reasoning format used by anthropic
	ReasoningFormatThinking ReasoningFormat = "thinking"
)

type Message struct {
	// NativePartOrder preserves original ordered content and function-call parts within native conversions.
	NativePartOrder []NativePartReference `json:"-"`
	ExtraContent    *ToolExtraContent     `json:"extra_content,omitempty"`
	Role            string                `json:"role,omitempty"`
	// Content is a string or a list of objects
	Content    any           `json:"content,omitempty"`
	Name       *string       `json:"name,omitempty"`
	ToolCalls  []Tool        `json:"tool_calls,omitempty"`
	ToolCallId string        `json:"tool_call_id,omitempty"`
	Audio      *messageAudio `json:"audio,omitempty"`
	// Annotations are the web sources of an assistant message. They describe an answer,
	// so they are never sent to a provider with the history of a converted request.
	Annotations Annotations `json:"annotations,omitempty"`
	// ExecutedTools are the tools that Groq ran for an assistant message, with their
	// results. Like Annotations, they are never sent to a provider with the history.
	ExecutedTools AnswerDetails `json:"executed_tools,omitempty"`

	// -------------------------------------
	// DeepSeek specific fields
	// https://api-docs.deepseek.com/api/create-chat-completion
	// -------------------------------------
	// Prefix forces the model to begin its answer with the supplied prefix in the assistant message.
	// To enable this feature, set base_url to "https://api.deepseek.com/beta".
	Prefix *bool `json:"prefix,omitempty"` // ReasoningContent is Used for the deepseek-reasoner model in the Chat
	// Prefix Completion feature as the input for the CoT in the last assistant message.
	// When using this feature, the prefix parameter must be set to true.
	ReasoningContent *string `json:"reasoning_content,omitempty"`

	// -------------------------------------
	// Openrouter
	// -------------------------------------
	Reasoning *string `json:"reasoning,omitempty"`
	// ReasoningDetails are the reasoning blocks of an assistant message, some of them
	// signed or encrypted. OpenRouter wants them back unchanged with the history; no other
	// provider receives them.
	// https://openrouter.ai/docs/guides/best-practices/reasoning-tokens
	ReasoningDetails AnswerDetails `json:"reasoning_details,omitempty"`
	// Refusal is the text of an assistant message that declines to answer.
	Refusal RefusalText `json:"refusal,omitempty"`

	// -------------------------------------
	// Anthropic
	// -------------------------------------
	Thinking  *string `json:"thinking,omitempty"`
	Signature *string `json:"signature,omitempty"`

	// -------------------------------------
	// Gateway-internal tool result media (never serialized)
	// -------------------------------------
	// ToolResultParts carries the ordered text and image parts of a tool
	// result whose Content holds only its text. Chat upstreams keep receiving
	// that text-only tool message (plus a ToolResultMediaCarrier message);
	// converters that can place images inside a tool result, such as Claude
	// tool_result blocks, rebuild the result from these parts instead.
	// Native Claude lowering also records media-bearing tool_result blocks here
	// while Content keeps its established flattened text, so a native consumer
	// that cannot represent the media fails closed instead of sending it as text.
	ToolResultParts []MessageContent `json:"-"`
	// ToolResultIsError carries an explicitly declared tool execution failure.
	ToolResultIsError bool `json:"-"`
	// ToolResultMediaCarrier marks a synthetic user message that only
	// re-delivers the images held in the ToolResultParts of the directly
	// preceding run of tool messages. Converters that consume ToolResultParts
	// skip it; every other path forwards it as an ordinary user message.
	ToolResultMediaCarrier bool `json:"-"`
	// ClaudeThinkingBlocks carries Claude thinking/redacted_thinking blocks
	// verbatim (text, signature or redacted data, and position) between the
	// Claude adaptor and the Responses API bridge. It is populated only for
	// Responses fallback requests and is stripped before any non-Claude upstream.
	ClaudeThinkingBlocks []ClaudeThinkingBlock `json:"oneapi_claude_thinking_blocks,omitempty"`
	// WebSearchCalls is a gateway response extension carrying provider-executed
	// web searches (Claude server_tool_use web_search) observed on a converted
	// upstream, so the Responses fallback can render web_search_call items.
	WebSearchCalls []WebSearchCall `json:"web_search_calls,omitempty"`
	// CodeExecutionCalls carries the code that a provider ran for the answer in the same way.
	CodeExecutionCalls []CodeExecutionCall `json:"code_execution_calls,omitempty"`
}

// SetReasoningContent sets the reasoning content based on the format
func (m *Message) SetReasoningContent(format string, reasoningContent string) {
	normalized := ReasoningFormat(strings.ToLower(strings.TrimSpace(format)))
	content := reasoningContent

	switch normalized {
	case ReasoningFormatReasoningContent:
		m.Reasoning = nil
		m.Thinking = nil
		m.ReasoningContent = &content
		// case ReasoningFormatThinkTag:
		// 	m.Content = fmt.Sprintf("<think>%s</think>%s", reasoningContent, m.Content)
	case ReasoningFormatThinking:
		m.Reasoning = nil
		m.ReasoningContent = nil
		m.Thinking = &content
	case ReasoningFormatReasoning,
		ReasoningFormatUnspecified:
		m.ReasoningContent = nil
		m.Thinking = nil
		m.Reasoning = &content
	default:
		return
	}
}

type messageAudio struct {
	Id         string `json:"id"`
	Data       string `json:"data,omitempty"`
	ExpiresAt  int    `json:"expires_at,omitempty"`
	Transcript string `json:"transcript,omitempty"`
}

func (m Message) IsStringContent() bool {
	_, ok := m.Content.(string)
	return ok
}

// StringContent returns the textual message fragments concatenated in their original order.
func (m Message) StringContent() string {
	content, ok := m.Content.(string)
	if ok {
		return content
	}
	if parts, ok := m.Content.([]MessageContent); ok {
		// Conversions between protocols build typed parts.
		var text strings.Builder
		for i := range parts {
			if parts[i].Text != nil && strings.EqualFold(parts[i].Type, ContentTypeText) {
				text.WriteString(*parts[i].Text)
			}
		}
		return text.String()
	}
	contentList, ok := m.Content.([]any)
	if ok {
		// Keep common small messages allocation-free, then join once to avoid
		// repeatedly copying the accumulated output for long structured responses.
		var inlineFragments [4]string
		fragments := inlineFragments[:0]
		for _, contentItem := range contentList {
			contentMap, ok := contentItem.(map[string]any)
			if !ok {
				continue
			}
			typeStr, _ := contentMap["type"].(string)
			switch strings.ToLower(typeStr) {
			case strings.ToLower(ContentTypeText):
				if subStr, ok := contentMap["text"].(string); ok {
					fragments = append(fragments, subStr)
				}
			case "output_json":
				if jsonText := extractJSONText(contentMap["json"]); jsonText != "" {
					fragments = append(fragments, jsonText)
				}
				if text, ok := contentMap["text"].(string); ok {
					fragments = append(fragments, text)
				}
			case "output_json_delta":
				if partial, ok := contentMap["partial_json"].(string); ok {
					fragments = append(fragments, partial)
				}
			}
		}
		return strings.Join(fragments, "")
	}

	return ""
}

func (m Message) ParseContent() []MessageContent {
	var contentList []MessageContent
	content, ok := m.Content.(string)
	if ok {
		contentList = append(contentList, MessageContent{
			Type: ContentTypeText,
			Text: &content,
		})
		return contentList
	}

	// Handle []MessageContent directly
	messageContentList, ok := m.Content.([]MessageContent)
	if ok {
		return messageContentList
	}

	anyList, ok := m.Content.([]any)
	if ok {
		var jsonAccumulator strings.Builder
		var outputJSONSeen bool
		for _, contentItem := range anyList {
			contentMap, ok := contentItem.(map[string]any)
			if !ok {
				continue
			}
			if media, recognized, err := decodeMediaPart(contentMap); recognized && err == nil {
				contentList = append(contentList, media)
				continue
			}
			typeStr, _ := contentMap["type"].(string)
			switch strings.ToLower(typeStr) {
			case strings.ToLower(ContentTypeText):
				if subStr, ok := contentMap["text"].(string); ok {
					contentList = append(contentList, MessageContent{
						Type: ContentTypeText,
						Text: &subStr,
					})
				}
			case "output_json", "output_json_delta":
				if jsonText := extractJSONText(contentMap["json"]); jsonText != "" {
					jsonAccumulator.WriteString(jsonText)
					outputJSONSeen = true
				}
				if text, ok := contentMap["text"].(string); ok {
					jsonAccumulator.WriteString(text)
					outputJSONSeen = true
				}
				if partial, ok := contentMap["partial_json"].(string); ok {
					jsonAccumulator.WriteString(partial)
					outputJSONSeen = true
				}
			case ContentTypeImageURL:
				if subObj, ok := contentMap["image_url"].(map[string]any); ok {
					var urlStr string
					if u, ok := subObj["url"].(string); ok {
						urlStr = u
					}
					var detailStr string
					if d, ok := subObj["detail"].(string); ok {
						detailStr = d
					}
					contentList = append(contentList, MessageContent{
						Type: ContentTypeImageURL,
						ImageURL: &ImageURL{
							Url:    urlStr,
							Detail: detailStr,
						},
					})
				}
			case ContentTypeInputAudio:
				if subObj, ok := contentMap["input_audio"].(map[string]any); ok {
					// Client-supplied audio fields can be absent or have the wrong
					// type. Skip malformed parts instead of panicking before the
					// provider's request validator can return a controlled error.
					data, hasData := subObj["data"].(string)
					format, hasFormat := subObj["format"].(string)
					if !hasData || !hasFormat {
						continue
					}
					contentList = append(contentList, MessageContent{
						Type: ContentTypeInputAudio,
						InputAudio: &InputAudio{
							Data:   data,
							Format: format,
						},
					})
				}
			case ContentTypeFile:
				fileID, _ := contentMap["file_id"].(string)
				fileData, _ := contentMap["file_data"].(string)
				filename, _ := contentMap["filename"].(string)
				if fileID != "" || fileData != "" {
					contentList = append(contentList, MessageContent{
						Type:     ContentTypeFile,
						FileID:   fileID,
						FileData: fileData,
						Filename: filename,
					})
				}
			default:
				continue
			}
		}
		if outputJSONSeen && jsonAccumulator.Len() > 0 {
			jsonText := jsonAccumulator.String()
			contentList = append(contentList, MessageContent{Type: ContentTypeText, Text: &jsonText})
		}

		return contentList
	}
	return nil
}

// extractJSONText normalizes JSON payloads that may appear as strings, bytes, or nested objects.
func extractJSONText(raw any) string {
	switch val := raw.(type) {
	case string:
		return val
	case json.RawMessage:
		return string(val)
	case []byte:
		return string(val)
	case map[string]any, []any:
		if encoded, err := json.Marshal(val); err == nil {
			return string(encoded)
		}
	}
	return ""
}

type ImageURL struct {
	Url    string `json:"url,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type MessageContent struct {
	ExtraContent *ToolExtraContent `json:"extra_content,omitempty"`
	// Type identifies text, image_url, video_url, file, or input_audio.
	Type       string      `json:"type,omitempty"`
	Text       *string     `json:"text,omitempty"`
	ImageURL   *ImageURL   `json:"image_url,omitempty"`
	InputAudio *InputAudio `json:"input_audio,omitempty"`
	VideoURL   *VideoURL   `json:"video_url,omitempty"`
	FileURL    string      `json:"file_url,omitempty"`
	MIMEType   string      `json:"mime_type,omitempty"`
	FileID     string      `json:"file_id,omitempty"`
	FileData   string      `json:"file_data,omitempty"`
	Filename   string      `json:"filename,omitempty"`
	// -------------------------------------
	// Anthropic
	// -------------------------------------
	// CacheControl is the part's prompt-cache breakpoint, a JSON object. Only
	// conversions for a Claude upstream set it, so no other provider receives it.
	CacheControl json.RawMessage `json:"cache_control,omitempty"`

	Thinking  *string `json:"thinking,omitempty"`
	Signature *string `json:"signature,omitempty"`
}

type InputAudio struct {
	// Data is the base64 encoded audio data
	Data string `json:"data" binding:"required"`
	// Format is the audio format, should be one of the
	// following: mp3/mp4/mpeg/mpga/m4a/wav/webm/pcm16.
	// When stream=true, format should be pcm16
	Format string `json:"format"`
}
