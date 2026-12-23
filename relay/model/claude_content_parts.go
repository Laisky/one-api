package model

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
)

// Claude content-part errors. Messages are client-facing and never include
// input payloads.
var (
	errPartNotObject         = stderrors.New("content part must be an object")
	errRefusalNotString      = stderrors.New("refusal must be a string")
	errThinkingOutsideAnswer = stderrors.New("thinking belongs to assistant messages")
	errCacheControlNotObject = stderrors.New("cache_control must be an object")
	errAudioUnsupported      = stderrors.New("input_audio is not supported by Claude models")
	errVideoUnsupported      = stderrors.New("video is not supported by Claude models")
)

// maxQuotedPartType bounds the caller-supplied type name an error repeats.
const maxQuotedPartType = 64

// ClaudeMessageParts is the content of one Chat message as the Claude Messages
// converter consumes it.
type ClaudeMessageParts struct {
	// Content holds text, image_url and file parts in their original order.
	Content []MessageContent
	// ThinkingBlocks holds the signed or redacted thinking the message replays.
	ThinkingBlocks []ClaudeThinkingBlock
	// Reasoning joins reasoning text that carries no provider signature.
	Reasoning string
}

// ClaudeContentParts decodes the message content for the Claude Messages
// converter without losing a part silently: each part is kept, or refused with
// an error that names it. Only a text part without any text is skipped. Returns:
// the parts, or an error that never quotes a payload. No URL is fetched and no
// file is read here.
func (m Message) ClaudeContentParts() (ClaudeMessageParts, error) {
	refusal := string(m.Refusal)
	if refusal == "" || m.Role != "assistant" {
		return m.claudeContentParts()
	}
	// Claude has no refusal field, so the text the caller saw continues the answer.
	if content, ok := m.Content.(string); ok && content == "" {
		m.Content = nil
	}
	parts, err := m.claudeContentParts()
	if err != nil {
		return ClaudeMessageParts{}, err
	}
	parts.Content = append(slices.Clone(parts.Content), MessageContent{Type: ContentTypeText, Text: &refusal})
	return parts, nil
}

// claudeContentParts decodes the content field alone for ClaudeContentParts and
// returns the same values.
func (m Message) claudeContentParts() (ClaudeMessageParts, error) {
	switch content := m.Content.(type) {
	case nil:
		return ClaudeMessageParts{}, nil
	case string:
		return ClaudeMessageParts{Content: []MessageContent{{Type: ContentTypeText, Text: &content}}}, nil
	case []MessageContent:
		for i, part := range content {
			if err := validateClaudePart(part); err != nil {
				return ClaudeMessageParts{}, errors.WithMessagef(err, "content part %d", i)
			}
		}
		return ClaudeMessageParts{Content: content}, nil
	case []map[string]any:
		// Requests built inside the gateway may keep this decoded form.
		objects := make([]any, len(content))
		for i := range content {
			objects[i] = content[i]
		}
		m.Content = objects
		return m.claudeContentParts()
	case []any:
		var parts ClaudeMessageParts
		var structured strings.Builder
		for i, raw := range content {
			object, ok := raw.(map[string]any)
			if !ok {
				return ClaudeMessageParts{}, errors.WithMessagef(errors.WithStack(errPartNotObject), "content part %d", i)
			}
			if err := parts.add(m.Role, object, &structured); err != nil {
				return ClaudeMessageParts{}, errors.WithMessagef(err, "content part %d", i)
			}
		}
		if structured.Len() > 0 {
			// Streamed JSON fragments form one document, so they are joined.
			text := structured.String()
			parts.Content = append(parts.Content, MessageContent{Type: ContentTypeText, Text: &text})
		}
		return parts, nil
	default:
		return ClaudeMessageParts{}, errors.WithStack(errContentNotTextOrParts)
	}
}

// add decodes one content part. Parameters: role is the message role, object the
// decoded part and structured collects the fragments of a JSON answer. Returns:
// an error for a malformed part or one that Claude cannot take.
func (p *ClaudeMessageParts) add(role string, object map[string]any, structured *strings.Builder) error {
	kind, _ := object["type"].(string)
	var part MessageContent
	switch strings.ToLower(kind) {
	case ContentTypeText, "input_text", "output_text":
		text, ok := object["text"].(string)
		if !ok {
			if object["text"] == nil {
				return nil
			}
			return errors.WithStack(errTextNotString)
		}
		part = MessageContent{Type: ContentTypeText, Text: &text}
	case "refusal":
		text, ok := object["refusal"].(string)
		if !ok {
			return errors.WithStack(errRefusalNotString)
		}
		part = MessageContent{Type: ContentTypeText, Text: &text}
	case "output_json", "output_json_delta":
		structured.WriteString(extractJSONText(object["json"]))
		for _, key := range []string{"text", "partial_json"} {
			fragment, _ := object[key].(string)
			structured.WriteString(fragment)
		}
		return nil
	case ClaudeThinkingBlockTypeThinking, ClaudeThinkingBlockTypeRedacted, "reasoning":
		return p.addThinking(role, object)
	case ContentTypeImageURL, "input_image":
		part = claudeImagePart(object)
	default:
		media, recognized, err := decodeMediaPart(object)
		if err != nil {
			return err
		}
		if !recognized {
			if strings.EqualFold(kind, ContentTypeInputAudio) {
				return errors.WithStack(errAudioUnsupported)
			}
			return errors.WithStack(fmt.Errorf("type %.*q is not supported by Claude models", maxQuotedPartType, kind)) //nolint:err113 // client-facing text names the part type
		}
		part = media
	}
	if err := validateClaudePart(part); err != nil {
		return err
	}
	control, err := DecodeCacheControl(object["cache_control"])
	if err != nil {
		return err
	}
	part.CacheControl = control
	p.Content = append(p.Content, part)
	return nil
}

// addThinking keeps the reasoning part of an assistant message: verbatim when it
// carries the provider state Claude verifies, otherwise as text. Parameters: role
// is the message role and object the decoded part. Returns: an error for a part
// in a message of another role.
func (p *ClaudeMessageParts) addThinking(role string, object map[string]any) error {
	if role != "assistant" {
		return errors.WithStack(errThinkingOutsideAnswer)
	}
	kind, _ := object["type"].(string)
	block := ClaudeThinkingBlock{Type: strings.ToLower(kind), AfterText: len(p.Content) > 0}
	block.Thinking, _ = object["thinking"].(string)
	block.Signature, _ = object["signature"].(string)
	block.Data, _ = object["data"].(string)
	if block.Replayable() {
		p.ThinkingBlocks = append(p.ThinkingBlocks, block)
		return nil
	}
	text := block.Thinking
	if text == "" {
		text, _ = object["text"].(string)
	}
	if text != "" && p.Reasoning != "" {
		p.Reasoning += "\n"
	}
	p.Reasoning += text
	return nil
}

// claudeImagePart decodes a Chat image_url or Responses input_image part, whose
// URL is an object or a string and whose bytes may also be a file. Parameters:
// object is the decoded part. Returns: an image or file part, whose shape the
// caller validates.
func claudeImagePart(object map[string]any) MessageContent {
	image := &ImageURL{}
	switch value := object["image_url"].(type) {
	case string:
		image.Url = value
		image.Detail, _ = object["detail"].(string)
	case map[string]any:
		image.Url, _ = value["url"].(string)
		image.Detail, _ = value["detail"].(string)
	}
	if image.Url == "" {
		file := MessageContent{Type: ContentTypeFile}
		file.FileID, _ = object["file_id"].(string)
		file.FileData, _ = object["file_data"].(string)
		file.Filename, _ = object["filename"].(string)
		if file.FileID != "" || file.FileData != "" {
			return file
		}
	}
	return MessageContent{Type: ContentTypeImageURL, ImageURL: image}
}

// validateClaudePart checks the shape of a decoded part and that Claude has a
// block for its type. Parameters: part is a canonical content part. Returns: an
// error that names the problem without quoting the payload.
func validateClaudePart(part MessageContent) error {
	switch part.Type {
	case ContentTypeInputAudio:
		return errors.WithStack(errAudioUnsupported)
	case ContentTypeVideoURL:
		return errors.WithStack(errVideoUnsupported)
	default:
		return validateMessagePart(part)
	}
}

// DecodeCacheControl returns the JSON of a decoded cache_control member.
// Parameters: value is the decoded member, nil when it is absent or null.
// Returns: nil without a control, or an error when it is not an object. The
// provider validates its members.
func DecodeCacheControl(value any) (json.RawMessage, error) {
	if value == nil {
		return nil, nil
	}
	control, ok := value.(map[string]any)
	if !ok {
		return nil, errors.WithStack(errCacheControlNotObject)
	}
	encoded, err := json.Marshal(control)
	return encoded, errors.Wrap(err, "encode cache_control")
}
