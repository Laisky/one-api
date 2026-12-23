package openai_compatible

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// claudeLowering selects what the Claude conversion keeps beside plain text and tools.
type claudeLowering struct {
	// nativeMedia preserves media for native-capable transports.
	nativeMedia bool
	// cacheControl keeps prompt-cache breakpoints for an upstream that accepts them.
	cacheControl bool
}

// keepBreakpoint copies the cache breakpoint of a block to its content part.
// Parameters: parts end with the part made from block, whose controls were validated.
// It returns nothing.
func (l claudeLowering) keepBreakpoint(parts []model.MessageContent, block map[string]any) {
	if !l.cacheControl {
		return
	}
	if control, err := blockCacheControl(block); err == nil {
		parts[len(parts)-1].CacheControl = control
	}
}

// keepToolResultBreakpoint gives a tool message the cache breakpoint of its block. An
// empty result keeps none, because an empty text cannot be cached. Parameters: message
// is made from block, whose controls were validated. It returns nothing.
func (l claudeLowering) keepToolResultBreakpoint(message *model.Message, block map[string]any) {
	text, _ := message.Content.(string)
	if !l.cacheControl || text == "" {
		return
	}
	if control := toolResultCacheBreakpoint(block); control != nil {
		message.Content = controlledParts(text, control)
	}
}

// DeclarePromptCache states how a provider with a documented usage format counts
// cached input, so that the model name does not have to be interpreted. OpenRouter's
// prompt_tokens includes cache reads and writes for every model, Claude as well
// (https://openrouter.ai/docs/guides/best-practices/prompt-caching). Parameters: c
// carries the request meta and usage is the receipt, which may be nil. A receipt that
// already declares its semantics is left unchanged. It returns nothing.
func DeclarePromptCache(c *gin.Context, usage *model.Usage) {
	if usage != nil && usage.PromptCache == model.PromptCacheUnspecified && servedByOpenRouter(contextMeta(c)) {
		usage.PromptCache = model.PromptCacheIncluded
	}
}

// contextMeta returns the request meta. Parameters: c is the request context, which
// may be nil. Returns: the meta, nil when the context has none.
func contextMeta(c *gin.Context) *meta.Meta {
	if c == nil {
		return nil
	}
	stored, _ := c.Get(ctxkey.Meta)
	info, _ := stored.(*meta.Meta)
	return info
}

// servedByOpenRouter reports whether the request goes to an OpenRouter channel. Its
// Chat API takes cache_control in every message part and tool definition and applies
// it, translates it or ignores it according to the model. Parameters: info is the
// request meta, which may be nil. Returns: false for every other channel type.
func servedByOpenRouter(info *meta.Meta) bool {
	return info != nil && info.ChannelType == channeltype.OpenRouter
}

// controlledParts returns text as one content part with a cache breakpoint.
// Parameters: text is the content and control the cache_control object. Returns: the
// parts.
func controlledParts(text string, control json.RawMessage) []model.MessageContent {
	return []model.MessageContent{{Type: model.ContentTypeText, Text: &text, CacheControl: control}}
}

// claudeSystemParts returns the text blocks of a Claude system prompt as content parts
// with their cache breakpoints. Parameters: system are the blocks. Returns: nil when no
// block has a breakpoint, or an error for a malformed one.
func claudeSystemParts(system []any) ([]model.MessageContent, error) {
	var parts []model.MessageContent
	controlled := false
	for _, raw := range system {
		block, _ := raw.(map[string]any)
		text, _ := block["text"].(string)
		if block["type"] != "text" || text == "" {
			continue
		}
		control, err := blockCacheControl(block)
		if err != nil {
			return nil, err
		}
		controlled = controlled || control != nil
		parts = append(parts, controlledParts(text, control)...)
	}
	if !controlled {
		return nil, nil
	}
	return parts, nil
}

// blockCacheControl returns the cache breakpoint of a Claude block. Parameters: block
// is the decoded block. Returns: nil without one, or a "validation failed" error, which
// callers answer with HTTP 400.
func blockCacheControl(block map[string]any) (json.RawMessage, error) {
	control, err := model.DecodeCacheControl(block["cache_control"])
	return control, errors.Wrap(err, "validation failed: Claude content")
}

// toolResultCacheBreakpoint returns the breakpoint of a tool_result block, or the last
// one inside its content. Parameters: block is the decoded block, whose controls were
// validated. Returns: nil without one.
func toolResultCacheBreakpoint(block map[string]any) json.RawMessage {
	if control, err := blockCacheControl(block); err == nil && control != nil {
		return control
	}
	var last json.RawMessage
	nested, _ := block["content"].([]any)
	for _, raw := range nested {
		inner, _ := raw.(map[string]any)
		if control, err := blockCacheControl(inner); err == nil && control != nil {
			last = control
		}
	}
	return last
}

// validateClaudeCacheControls checks every breakpoint of the messages before they are
// converted. Parameters: messages are the caller's. Returns: a "validation failed"
// error for a breakpoint that is not an object.
func validateClaudeCacheControls(messages []model.ClaudeMessage) error {
	for _, message := range messages {
		blocks, _ := message.Content.([]any)
		for _, raw := range blocks {
			block, _ := raw.(map[string]any)
			nested, _ := block["content"].([]any)
			for _, candidate := range append([]any{raw}, nested...) {
				inner, _ := candidate.(map[string]any)
				if _, err := blockCacheControl(inner); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// applyAutomaticCache lowers automatic prompt caching, a cache_control at the root of
// a Messages request, to what Anthropic defines it as: a breakpoint on the last block
// that can have one. Parameters: c holds the caller's body and request is the converted
// request, changed in place. Returns: a "validation failed" error for a malformed
// control.
func applyAutomaticCache(c *gin.Context, request *model.GeneralOpenAIRequest) error {
	body, _ := c.Get(ctxkey.KeyRequestBody)
	raw, _ := body.([]byte)
	var root struct {
		CacheControl any `json:"cache_control"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &root) != nil || root.CacheControl == nil {
		return nil
	}
	control, err := model.DecodeCacheControl(root.CacheControl)
	if err != nil {
		return errors.Wrap(err, "validation failed: automatic caching")
	}
	for i := len(request.Messages) - 1; i >= 0; i-- {
		switch content := request.Messages[i].Content.(type) {
		case string:
			if content != "" {
				request.Messages[i].Content = controlledParts(content, control)
				return nil
			}
		case []model.MessageContent:
			if len(content) > 0 {
				if len(content[len(content)-1].CacheControl) == 0 {
					content[len(content)-1].CacheControl = control
				}
				return nil
			}
		}
	}
	return nil
}
