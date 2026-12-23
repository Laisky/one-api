package anthropic

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// blocks converts checked Chat parts to Claude content blocks in their original
// order, with the prompt-cache control of each part. Parameters: parts are the
// text, image_url and file parts of one message or tool result. Returns: the
// blocks without empty text, which Claude rejects, or a validation error when a
// part cannot be loaded, is unreadable for Claude, or exhausts the budget.
func (b *requestMediaBudget) blocks(parts []model.MessageContent) ([]Content, error) {
	blocks := make([]Content, 0, len(parts))
	for index, part := range parts {
		var block Content
		switch part.Type {
		case model.ContentTypeText:
			if part.Text == nil || *part.Text == "" {
				continue
			}
			block = Content{Type: "text", Text: *part.Text}
		case model.ContentTypeImageURL:
			if part.ImageURL == nil || part.ImageURL.Url == "" {
				return nil, errors.Errorf("validation failed: content part %d: image_url requires a url", index)
			}
			mimeType, data, err := b.load(part.ImageURL.Url)
			if err != nil {
				return nil, errors.Wrapf(err, "load image in content part %d", index)
			}
			block = Content{Type: "image", Source: &ImageSource{Type: "base64", MediaType: mimeType, Data: data}}
		case model.ContentTypeFile:
			var err error
			if block, err = fileContent(b, part); err != nil {
				return nil, errors.Wrapf(err, "content part %d", index)
			}
		default:
			return nil, errors.Errorf("validation failed: content part %d has a type Claude does not support", index)
		}
		block.CacheControl = part.CacheControl
		blocks = append(blocks, block)
	}
	return blocks, nil
}

// systemPrompt collects the system messages of a Chat request.
type systemPrompt struct {
	texts  []string
	blocks []Content
	// controlled reports that a block carries a prompt-cache control, which only
	// the block form of the system field can express.
	controlled bool
}

// add appends one system message. Parameters: message is the Chat message.
// Returns: whether it holds any text, or a validation error for content that a
// Claude system prompt cannot hold.
func (s *systemPrompt) add(message model.Message) (bool, error) {
	parts, err := message.ClaudeContentParts()
	if err != nil {
		return false, errors.Wrap(err, "validation failed: system message")
	}
	var text strings.Builder
	var blocks []Content
	controlled := false
	for index, part := range parts.Content {
		if part.Type != model.ContentTypeText {
			return false, errors.Errorf("validation failed: system message: content part %d: Claude system prompts hold only text", index)
		}
		text.WriteString(*part.Text)
		if strings.TrimSpace(*part.Text) == "" {
			continue
		}
		blocks = append(blocks, Content{Type: "text", Text: *part.Text, CacheControl: part.CacheControl})
		controlled = controlled || len(part.CacheControl) > 0
	}
	trimmed := strings.TrimSpace(text.String())
	if trimmed == "" {
		return false, nil
	}
	s.texts = append(s.texts, trimmed)
	s.blocks = append(s.blocks, blocks...)
	s.controlled = s.controlled || controlled
	return true, nil
}

// value returns the system field: nil without a system message, one string, or
// text blocks when any of them carries a prompt-cache control.
func (s *systemPrompt) value() any {
	switch {
	case len(s.texts) == 0:
		return nil
	case s.controlled:
		return s.blocks
	default:
		return strings.Join(s.texts, "\n\n")
	}
}

// toolResultCacheControl returns the prompt-cache control of a tool result.
// Claude caches the tool_result block as a whole, so the last control inside a
// tool message applies to its block. parts are the message's content parts; the
// result is nil without a control.
func toolResultCacheControl(parts []model.MessageContent) json.RawMessage {
	for index := len(parts) - 1; index >= 0; index-- {
		if len(parts[index].CacheControl) > 0 {
			return parts[index].CacheControl
		}
	}
	return nil
}

// cacheControlObject validates a raw cache_control member. Parameters: raw may be
// empty. Returns: nil for an absent or null control, or a validation error when it
// is not a JSON object; the provider validates its members.
func cacheControlObject(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	if raw[0] != '{' {
		return nil, errors.New("validation failed: cache_control must be an object")
	}
	return raw, nil
}

// cacheConversation applies an automatic prompt-cache control to request.
// Parameters: control is the validated root cache_control, or empty, and
// automatic whether the platform serves the field. A platform without it gets the
// explicit breakpoint that automatic caching places itself, on the last cacheable
// block, unless that block already has its own.
// https://platform.claude.com/docs/en/build-with-claude/prompt-caching#automatic-caching
func (r *Request) cacheConversation(control json.RawMessage, automatic bool) {
	if len(control) == 0 {
		return
	}
	if automatic {
		r.CacheControl = control
		return
	}
	for m := len(r.Messages) - 1; m >= 0; m-- {
		content := r.Messages[m].Content
		for i := len(content) - 1; i >= 0; i-- {
			switch content[i].Type {
			case model.ClaudeThinkingBlockTypeThinking, model.ClaudeThinkingBlockTypeRedacted:
				continue
			}
			if len(content[i].CacheControl) == 0 {
				content[i].CacheControl = control
			}
			return
		}
	}
}

// CacheControls returns every prompt-cache control of the request: the automatic
// one and those of its tools, system blocks and message blocks.
func (r *Request) CacheControls() []json.RawMessage {
	if r == nil {
		return nil
	}
	var controls []json.RawMessage
	add := func(control json.RawMessage) {
		if len(control) > 0 {
			controls = append(controls, control)
		}
	}
	add(r.CacheControl)
	for _, tool := range r.Tools {
		add(tool.CacheControl)
	}
	system, _ := r.System.([]Content)
	for _, block := range system {
		add(block.CacheControl)
	}
	for _, message := range r.Messages {
		for _, block := range message.Content {
			add(block.CacheControl)
		}
	}
	return controls
}
