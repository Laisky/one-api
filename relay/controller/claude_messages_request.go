package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// sanitizeClaudeMessagesRequest enforces parameter constraints required by upstream providers.
func sanitizeClaudeMessagesRequest(request *ClaudeMessagesRequest) {
	if request == nil {
		return
	}
	anthropic.NormalizeModelCompatibility(claudeReservationModel(request), &request.Temperature, &request.TopP, &request.TopK, &request.Thinking)
}

// applyClaudeRequestRewriteFields writes the top-level fields that one-api normalizes
// into obj, the raw request, and leaves every other field as it is. It returns an error
// for a control that the model does not accept.
func applyClaudeRequestRewriteFields(obj map[string]json.RawMessage, request *ClaudeMessagesRequest) error {
	if obj == nil {
		return errors.New("validation failed: Claude request must be an object")
	}
	name := claudeReservationModel(request)
	if err := anthropic.NormalizeSonnet55Controls(name, obj); err != nil {
		return err
	}
	if err := anthropic.NormalizeClaude56Controls(name, obj); err != nil {
		return err
	}
	if request.Model != "" {
		model, err := json.Marshal(request.Model)
		if err != nil {
			return errors.Wrap(err, "marshal model name")
		}
		obj["model"] = model
	}

	delete(obj, "extra_body")
	if request.Temperature == nil {
		delete(obj, "temperature")
	}
	if request.TopP == nil {
		delete(obj, "top_p")
	}
	if request.TopK == nil {
		delete(obj, "top_k")
	}

	thinking, stated := obj["thinking"]
	if !stated || !anthropic.IsClaudeAdaptiveThinkingModel(name) || anthropic.IsClaudeSonnet55(name) ||
		(name == "claude-sonnet-5" && request.Thinking != nil && request.Thinking.Type == "disabled") {
		return nil
	}
	adaptive, err := rewriteClaudeAdaptiveThinking(thinking)
	if err != nil {
		return errors.Wrap(err, "rewrite Claude adaptive thinking")
	}
	obj["thinking"] = adaptive
	return nil
}

// rewriteClaudeAdaptiveThinking returns the raw thinking configuration for a model that
// accepts only adaptive thinking (Opus 4.7 and later, Sonnet 5): raw itself when it is
// valid or null, and an adaptive one with its other settings for a manual budget.
func rewriteClaudeAdaptiveThinking(raw json.RawMessage) (json.RawMessage, error) {
	const adaptive = `"adaptive"`
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return json.RawMessage(`{"type":` + adaptive + `}`), nil
	}
	if fields == nil {
		return raw, nil
	}
	kind, err := claudeStringField(fields, "type")
	if err != nil {
		return nil, errors.Wrap(err, "unmarshal thinking type")
	}
	if _, manual := fields["budget_tokens"]; !manual && strings.EqualFold(strings.TrimSpace(kind), "adaptive") {
		return raw, nil
	}
	fields["type"] = json.RawMessage(adaptive)
	delete(fields, "budget_tokens")
	rewritten, err := encodeClaudeRawJSONObject(fields)
	return rewritten, errors.Wrap(err, "marshal adaptive thinking")
}

// rewriteAndSanitizeClaudeRequestBody applies the fields one-api changes in request
// to the client's raw body and drops unsigned thinking blocks from its assistant
// history. Untouched fields stay raw, so signed blocks keep their exact bytes.
// It returns the new body and what was dropped.
func rewriteAndSanitizeClaudeRequestBody(raw []byte, request *ClaudeMessagesRequest) ([]byte, claudeHistoryStats, error) {
	var stats claudeHistoryStats
	if len(raw) == 0 || request == nil {
		return raw, stats, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal raw claude body for rewrite+sanitize")
	}
	if err := applyClaudeRequestRewriteFields(obj, request); err != nil {
		return nil, stats, errors.Wrap(err, "apply Claude rewrite fields")
	}
	if messages, ok := obj["messages"]; ok {
		messages, thinking, err := stripClaudeThinking(messages, unsignedClaudeThinking)
		if err != nil {
			return nil, stats, errors.Wrap(err, "sanitize Claude assistant message for unsigned thinking")
		}
		stats = thinking
		// Clients replay the extra_content that the gateway adds to Gemini turns, and every
		// host of the Messages format refuses it.
		if messages, stats.RemovedProviderMetadata, err = relaymodel.StripClaudeMessagesProviderMetadata(messages); err != nil {
			return nil, stats, errors.Wrap(err, "strip gateway provider metadata from Claude messages")
		}
		obj["messages"] = messages
	}
	result, err := encodeClaudeRawJSONObject(obj)
	if err != nil {
		return nil, stats, errors.Wrap(err, "marshal rewritten+sanitized claude body")
	}
	return result, stats, nil
}

// claudeHistoryStats counts what was removed from the replayed turns of a request.
type claudeHistoryStats struct {
	RemovedThinkingBlocks    int
	RemovedAssistantMessages int      // turns that held nothing but removed blocks
	Locations                []string // of the thinking blocks, like messages[0].content[1]
	RemovedProviderMetadata  int      // extra_content members that the gateway had added
}

// encodeClaudeRawJSONArray returns the JSON array of items with their exact bytes.
func encodeClaudeRawJSONArray(items []json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(item)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

// encodeClaudeRawJSONObject returns obj as a JSON object without HTML escaping, so the raw
// fields keep their text.
func encodeClaudeRawJSONObject(obj map[string]json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, errors.Wrap(err, "marshal Claude raw object")
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// claudeStringField returns the string that fields holds under name, or "" without one.
func claudeStringField(fields map[string]json.RawMessage, name string) (string, error) {
	var value string
	if raw, ok := fields[name]; ok {
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", errors.WithStack(err)
		}
	}
	return value, nil
}

// claudeThinkingFilter reports whether a content block of an assistant turn is a thinking
// block to remove. Parameters: kind is its normalized type and block its raw fields.
type claudeThinkingFilter func(kind string, block map[string]json.RawMessage) (bool, error)

// anyClaudeThinking is the claudeThinkingFilter of a retry after a refused signature.
func anyClaudeThinking(kind string, _ map[string]json.RawMessage) (bool, error) {
	return kind == "thinking" || kind == "redacted_thinking", nil
}

// unsignedClaudeThinking is the claudeThinkingFilter of blocks that Claude refuses because
// their signature is missing. A redacted block carries opaque data instead and is kept.
func unsignedClaudeThinking(kind string, block map[string]json.RawMessage) (bool, error) {
	if kind != "thinking" {
		return false, nil
	}
	signature, err := claudeStringField(block, "signature")
	return strings.TrimSpace(signature) == "", errors.Wrap(err, "unmarshal Claude thinking signature")
}

// stripClaudeThinking removes the blocks that filter selects from the assistant turns of a
// raw messages array, and a turn that holds nothing else. Everything it keeps retains its
// exact bytes. Returns: the array, which is raw itself when nothing was removed.
func stripClaudeThinking(raw json.RawMessage, filter claudeThinkingFilter) (json.RawMessage, claudeHistoryStats, error) {
	var stats claudeHistoryStats
	var messages []json.RawMessage
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal Claude messages")
	}
	kept := make([]json.RawMessage, 0, len(messages))
	for index, encoded := range messages {
		var message map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &message); err != nil {
			return nil, stats, errors.Wrap(err, "unmarshal Claude message")
		}
		role, err := claudeStringField(message, "role")
		if err != nil {
			return nil, stats, errors.Wrap(err, "unmarshal Claude message role")
		}
		var blocks []json.RawMessage
		var positions []int
		if content := message["content"]; role == "assistant" && len(content) > 0 && content[0] == '[' {
			if blocks, positions, err = splitClaudeThinking(content, filter); err != nil {
				return nil, stats, err
			}
		}
		if len(positions) > 0 {
			for _, position := range positions {
				stats.Locations = append(stats.Locations, fmt.Sprintf("messages[%d].content[%d]", index, position))
			}
			stats.RemovedThinkingBlocks += len(positions)
			if len(blocks) == 0 {
				stats.RemovedAssistantMessages++
				continue
			}
			message["content"] = encodeClaudeRawJSONArray(blocks)
			if encoded, err = encodeClaudeRawJSONObject(message); err != nil {
				return nil, stats, errors.Wrap(err, "marshal sanitized Claude message")
			}
		}
		kept = append(kept, encoded)
	}
	if stats.RemovedThinkingBlocks == 0 {
		return raw, stats, nil
	}
	return encodeClaudeRawJSONArray(kept), stats, nil
}

// splitClaudeThinking returns the blocks of a raw content array that filter does not
// select, and the positions of those it does.
func splitClaudeThinking(content json.RawMessage, filter claudeThinkingFilter) ([]json.RawMessage, []int, error) {
	var blocks []json.RawMessage
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, nil, errors.Wrap(err, "unmarshal Claude message content blocks")
	}
	kept := make([]json.RawMessage, 0, len(blocks))
	var positions []int
	for position, encoded := range blocks {
		var block map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &block); err != nil {
			return nil, nil, errors.Wrap(err, "unmarshal Claude content block")
		}
		kind, err := claudeStringField(block, "type")
		if err != nil {
			return nil, nil, errors.Wrap(err, "unmarshal Claude content block type")
		}
		selected, err := filter(strings.ToLower(strings.TrimSpace(kind)), block)
		if err != nil {
			return nil, nil, err
		}
		if selected {
			positions = append(positions, position)
		} else {
			kept = append(kept, encoded)
		}
	}
	return kept, positions, nil
}

// stripClaudeThinkingFromAssistantHistory removes every thinking block from the assistant
// turns of a raw Messages request. Returns: raw itself when it holds none.
func stripClaudeThinkingFromAssistantHistory(raw []byte) ([]byte, claudeHistoryStats, error) {
	var stats claudeHistoryStats
	var request map[string]json.RawMessage
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal Claude request for signature retry")
	}
	messages, ok := request["messages"]
	if !ok {
		return raw, stats, nil
	}
	messages, stats, err := stripClaudeThinking(messages, anyClaudeThinking)
	if err != nil || stats.RemovedThinkingBlocks == 0 {
		return raw, stats, err
	}
	request["messages"] = messages
	encoded, err := encodeClaudeRawJSONObject(request)
	return encoded, stats, errors.Wrap(err, "marshal sanitized Claude request")
}

// getAndValidateClaudeMessagesRequest gets and validates Claude Messages API request.
func getAndValidateClaudeMessagesRequest(c *gin.Context) (*ClaudeMessagesRequest, error) {
	claudeRequest := &ClaudeMessagesRequest{}
	err := common.UnmarshalBodyReusable(c, claudeRequest)
	if err != nil {
		return nil, errors.Wrap(err, "unmarshal Claude messages request")
	}

	// Basic validation
	if claudeRequest.Model == "" {
		return nil, errors.New("model is required")
	}
	if claudeRequest.MaxTokens <= 0 {
		return nil, errors.New("max_tokens must be greater than 0")
	}
	if err := validateClaudeMessagesContent(claudeRequest); err != nil {
		return nil, errors.WithStack(err)
	}

	return claudeRequest, nil
}

// validateClaudeMessagesContent validates the system prompt and messages that
// the Messages and count_tokens endpoints share: a non-empty messages array,
// supported image hints, and a role and non-empty content on every message.
// Parameters: claudeRequest is the decoded request. Returns: an input error
// describing the first invalid field, or nil.
func validateClaudeMessagesContent(claudeRequest *ClaudeMessagesRequest) error {
	if len(claudeRequest.Messages) == 0 {
		return errors.New("messages array cannot be empty")
	}

	if err := validateClaudeImageDetails(claudeRequest.System); err != nil {
		return errors.Wrap(err, "validate system images")
	}

	// Validate messages
	for i, message := range claudeRequest.Messages {
		if err := validateClaudeImageDetails(message.Content); err != nil {
			return errors.Wrapf(err, "validate message[%d] images", i)
		}
		if message.Role == "" {
			return errors.Errorf("message[%d].role is required", i)
		}
		// Claude Code v2.1.154+ (e.g. "adaptive thinking") may inject role:"system"
		// messages inside the messages array (issue #350). Tolerate them here; the
		// downstream conversion folds mid-array system content into an adjacent
		// turn for rebuilt upstreams, while direct HTTP passthrough forwards the
		// raw body unchanged.
		if message.Role != "user" && message.Role != "assistant" && message.Role != "system" {
			return errors.Errorf("message[%d].role must be 'user', 'assistant', or 'system'", i)
		}
		if message.Content == nil {
			return errors.Errorf("message[%d].content is required", i)
		}
		// Additional validation for content based on type
		switch content := message.Content.(type) {
		case string:
			if content == "" {
				return errors.Errorf("message[%d].content cannot be empty string", i)
			}
		case []any:
			if len(content) == 0 {
				return errors.Errorf("message[%d].content array cannot be empty", i)
			}
		default:
			// Allow other content types (like structured content blocks)
		}
	}

	return nil
}
