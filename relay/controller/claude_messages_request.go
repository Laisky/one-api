package controller

import (
	"bytes"
	"encoding/json"
	"strconv"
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
	name := request.Model
	if request.CompatibilityModel != "" {
		name = request.CompatibilityModel
	}
	anthropic.NormalizeModelCompatibility(name, &request.Temperature, &request.TopP, &request.TopK, &request.Thinking)
}

// applyClaudeRequestRewriteFields rewrites sanitized top-level Claude request fields in obj.
// It updates only the top-level fields that one-api intentionally normalizes and returns any rewrite error.
func applyClaudeRequestRewriteFields(obj map[string]json.RawMessage, request *ClaudeMessagesRequest) error {
	if obj == nil {
		return errors.New("validation failed: Claude request must be an object")
	}
	name := request.Model
	if request.CompatibilityModel != "" {
		name = request.CompatibilityModel
	}
	if err := anthropic.NormalizeSonnet55Controls(name, obj); err != nil {
		return err
	}
	if err := anthropic.NormalizeClaude56Controls(name, obj); err != nil {
		return err
	}
	if request.Model != "" {
		modelBytes, merr := json.Marshal(request.Model)
		if merr != nil {
			return errors.Wrap(merr, "marshal model name")
		}
		obj["model"] = json.RawMessage(modelBytes)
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

	if anthropic.IsClaudeAdaptiveThinkingModel(name) && !anthropic.IsClaudeSonnet55(name) {
		if name == "claude-sonnet-5" && request.Thinking != nil && request.Thinking.Type == "disabled" {
			return nil
		}
		rewrittenThinking, changed, err := rewriteClaudeAdaptiveThinking(obj["thinking"])
		if err != nil {
			return errors.Wrap(err, "rewrite Claude adaptive thinking")
		}
		if changed {
			if len(rewrittenThinking) == 0 {
				delete(obj, "thinking")
			} else {
				obj["thinking"] = rewrittenThinking
			}
		}
	}

	return nil
}

// rewriteClaudeAdaptiveThinking normalizes a raw thinking object for Claude models on the
// adaptive-thinking-only profile (Opus 4.7/4.8, Sonnet 5, ...).
// It preserves valid adaptive settings where possible, rewrites legacy manual thinking to adaptive, and returns whether the raw field changed.
func rewriteClaudeAdaptiveThinking(rawThinking json.RawMessage) (json.RawMessage, bool, error) {
	if len(rawThinking) == 0 {
		return nil, false, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawThinking, &obj); err != nil {
		rewritten, merr := json.Marshal(map[string]string{"type": "adaptive"})
		if merr != nil {
			return nil, false, errors.Wrap(merr, "marshal adaptive thinking")
		}
		return json.RawMessage(rewritten), true, nil
	}
	if obj == nil {
		// JSON null represents an absent optional thinking configuration. Preserve it
		// rather than synthesizing adaptive thinking or assigning into a nil map.
		return rawThinking, false, nil
	}

	var thinkingType string
	if rawType, ok := obj["type"]; ok {
		if err := json.Unmarshal(rawType, &thinkingType); err != nil {
			return nil, false, errors.Wrap(err, "unmarshal thinking type")
		}
	}

	if strings.EqualFold(strings.TrimSpace(thinkingType), "adaptive") {
		if _, ok := obj["budget_tokens"]; !ok {
			return rawThinking, false, nil
		}
	}

	adaptiveType, err := json.Marshal("adaptive")
	if err != nil {
		return nil, false, errors.Wrap(err, "marshal adaptive thinking type")
	}
	obj["type"] = json.RawMessage(adaptiveType)
	delete(obj, "budget_tokens")

	rewritten, err := encodeClaudeRawJSONObject(obj)
	if err != nil {
		return nil, false, errors.Wrap(err, "marshal adaptive thinking")
	}
	return json.RawMessage(rewritten), true, nil
}

// rewriteClaudeRequestBody updates the raw JSON payload to reflect sanitized request fields.
//
// IMPORTANT: This function uses map[string]json.RawMessage to preserve the exact byte
// representation of nested values (especially the "messages" array). This is critical
// because Claude's extended thinking feature includes cryptographic "signature" fields
// in thinking blocks. A full json.Unmarshal -> map[string]any -> json.Marshal round-trip
// would corrupt these signatures due to:
//   - Go's default HTML escaping of <, >, & characters in strings
//   - Potential floating-point precision loss for numbers
//   - Key reordering within nested objects
//
// By using json.RawMessage, only the top-level fields we explicitly modify (model,
// extra_body, temperature, top_p, top_k, and adaptive-thinking normalization) are re-encoded;
// all other fields pass through byte-for-byte.
func rewriteClaudeRequestBody(raw []byte, request *ClaudeMessagesRequest) ([]byte, error) {
	if len(raw) == 0 || request == nil {
		return raw, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, errors.Wrap(err, "unmarshal raw claude body for rewrite")
	}
	if err := applyClaudeRequestRewriteFields(obj, request); err != nil {
		return nil, errors.Wrap(err, "apply Claude rewrite fields")
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, errors.Wrap(err, "marshal rewritten claude body")
	}
	// json.Encoder.Encode appends a trailing newline; trim it
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// rewriteAndSanitizeClaudeRequestBody combines rewriteClaudeRequestBody and
// stripClaudeUnsignedThinkingFromAssistantHistory into a single JSON parse/encode pass.
// This avoids parsing the (potentially very large) request body twice.
func rewriteAndSanitizeClaudeRequestBody(raw []byte, request *ClaudeMessagesRequest) ([]byte, claudeUnsignedThinkingStats, error) {
	var stats claudeUnsignedThinkingStats
	if len(raw) == 0 || request == nil {
		return raw, stats, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal raw claude body for rewrite+sanitize")
	}

	// --- rewrite phase (model, extra_body, sampling, thinking) ---
	if err := applyClaudeRequestRewriteFields(obj, request); err != nil {
		return nil, stats, errors.Wrap(err, "apply Claude rewrite fields")
	}

	// --- sanitize phase (strip unsigned thinking blocks) ---
	rawMessages, hasMessages := obj["messages"]
	if hasMessages {
		var messages []json.RawMessage
		if err := json.Unmarshal(rawMessages, &messages); err != nil {
			return nil, stats, errors.Wrap(err, "unmarshal messages for unsigned thinking sanitization")
		}

		keptMessages := make([]json.RawMessage, 0, len(messages))
		for messageIndex, messageRaw := range messages {
			sanitizedMessage, messageStats, keepMessage, err := stripClaudeUnsignedThinkingFromAssistantMessage(messageRaw, messageIndex)
			if err != nil {
				return nil, stats, errors.Wrap(err, "sanitize Claude assistant message for unsigned thinking")
			}
			stats.RemovedThinkingBlocks += messageStats.RemovedThinkingBlocks
			stats.RemovedAssistantMessages += messageStats.RemovedAssistantMessages
			stats.Locations = append(stats.Locations, messageStats.Locations...)
			if keepMessage {
				keptMessages = append(keptMessages, sanitizedMessage)
			}
		}

		if stats.RemovedThinkingBlocks > 0 {
			encodedMessages, err := encodeClaudeRawJSONArray(keptMessages)
			if err != nil {
				return nil, stats, errors.Wrap(err, "marshal sanitized messages")
			}
			obj["messages"] = json.RawMessage(encodedMessages)
		}
	}

	// --- scope phase (gateway provider metadata) ---
	// Clients replay the extra_content carriers the gateway emits for Gemini turns; every
	// Anthropic Messages wire (Anthropic, Bedrock, Vertex Claude, compatible hosts) rejects them.
	if rawMessages, hasMessages := obj["messages"]; hasMessages {
		scopedMessages, removed, err := relaymodel.StripClaudeMessagesProviderMetadata(rawMessages)
		if err != nil {
			return nil, stats, errors.Wrap(err, "strip gateway provider metadata from Claude messages")
		}
		if removed > 0 {
			obj["messages"] = scopedMessages
			stats.RemovedProviderMetadata = removed
		}
	}

	// --- encode final result ---
	result, err := encodeClaudeRawJSONObject(obj)
	if err != nil {
		return nil, stats, errors.Wrap(err, "marshal rewritten+sanitized claude body")
	}
	return result, stats, nil
}

// countThinkingSignatures counts the number of "signature" fields co-located
// with "thinking" type blocks in the raw JSON body. Used for debug logging only.
func countThinkingSignatures(raw []byte) int {
	count := 0
	// Simple heuristic: count occurrences of "signature" near "thinking" type blocks
	idx := 0
	signatureKey := []byte(`"signature"`)
	for {
		pos := bytes.Index(raw[idx:], signatureKey)
		if pos < 0 {
			break
		}
		count++
		idx += pos + len(signatureKey)
	}
	return count
}

type claudeSignatureRetryStats struct {
	RemovedThinkingBlocks    int
	RemovedAssistantMessages int
}

type claudeUnsignedThinkingStats struct {
	RemovedThinkingBlocks    int
	RemovedAssistantMessages int
	Locations                []string
	// RemovedProviderMetadata counts gateway extra_content carriers removed before an Anthropic wire.
	RemovedProviderMetadata int
}

// encodeClaudeRawJSONArray marshals an array of raw JSON values without altering retained elements.
// encodeClaudeRawJSONArray returns a valid JSON array containing each raw element in order.
func encodeClaudeRawJSONArray(items []json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, item := range items {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(item)
	}
	buf.WriteByte(']')
	return buf.Bytes(), nil
}

// encodeClaudeRawJSONObject marshals a map of raw JSON fields while preserving nested raw payloads.
// encodeClaudeRawJSONObject returns a valid JSON object with HTML escaping disabled.
func encodeClaudeRawJSONObject(obj map[string]json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, errors.Wrap(err, "marshal Claude raw object")
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// stripClaudeThinkingFromAssistantMessage removes replayed thinking blocks from an assistant message.
// stripClaudeThinkingFromAssistantMessage returns the rewritten message, removal stats, whether the message should be kept, and any error.
func stripClaudeThinkingFromAssistantMessage(messageRaw json.RawMessage) ([]byte, claudeSignatureRetryStats, bool, error) {
	var stats claudeSignatureRetryStats
	var message map[string]json.RawMessage
	if err := json.Unmarshal(messageRaw, &message); err != nil {
		return nil, stats, false, errors.Wrap(err, "unmarshal Claude message")
	}

	var role string
	if rawRole, ok := message["role"]; ok {
		if err := json.Unmarshal(rawRole, &role); err != nil {
			return nil, stats, false, errors.Wrap(err, "unmarshal Claude message role")
		}
	}
	if role != "assistant" {
		return messageRaw, stats, true, nil
	}

	rawContent, ok := message["content"]
	if !ok || len(rawContent) == 0 || rawContent[0] != '[' {
		return messageRaw, stats, true, nil
	}

	var contentBlocks []json.RawMessage
	if err := json.Unmarshal(rawContent, &contentBlocks); err != nil {
		return nil, stats, false, errors.Wrap(err, "unmarshal Claude message content blocks")
	}

	keptBlocks := make([]json.RawMessage, 0, len(contentBlocks))
	for _, blockRaw := range contentBlocks {
		var block map[string]json.RawMessage
		if err := json.Unmarshal(blockRaw, &block); err != nil {
			return nil, stats, false, errors.Wrap(err, "unmarshal Claude content block")
		}

		var blockType string
		if rawType, exists := block["type"]; exists {
			if err := json.Unmarshal(rawType, &blockType); err != nil {
				return nil, stats, false, errors.Wrap(err, "unmarshal Claude content block type")
			}
		}

		normalizedType := strings.ToLower(strings.TrimSpace(blockType))
		if normalizedType == "thinking" || normalizedType == "redacted_thinking" {
			stats.RemovedThinkingBlocks++
			continue
		}

		keptBlocks = append(keptBlocks, blockRaw)
	}

	if stats.RemovedThinkingBlocks == 0 {
		return messageRaw, stats, true, nil
	}
	if len(keptBlocks) == 0 {
		stats.RemovedAssistantMessages++
		return nil, stats, false, nil
	}

	encodedBlocks, err := encodeClaudeRawJSONArray(keptBlocks)
	if err != nil {
		return nil, stats, false, errors.Wrap(err, "marshal sanitized Claude content blocks")
	}
	message["content"] = json.RawMessage(encodedBlocks)

	encodedMessage, err := encodeClaudeRawJSONObject(message)
	if err != nil {
		return nil, stats, false, errors.Wrap(err, "marshal sanitized Claude message")
	}

	return encodedMessage, stats, true, nil
}

// stripClaudeThinkingFromAssistantHistory removes replayed thinking blocks from assistant history in a raw Claude Messages request.
// stripClaudeThinkingFromAssistantHistory preserves untouched fields where possible and returns the rewritten payload plus removal stats.
func stripClaudeThinkingFromAssistantHistory(raw []byte) ([]byte, claudeSignatureRetryStats, error) {
	var stats claudeSignatureRetryStats
	if len(raw) == 0 {
		return raw, stats, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal Claude request for signature retry")
	}

	rawMessages, ok := obj["messages"]
	if !ok {
		return raw, stats, nil
	}

	var messages []json.RawMessage
	if err := json.Unmarshal(rawMessages, &messages); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal Claude request messages for signature retry")
	}

	keptMessages := make([]json.RawMessage, 0, len(messages))
	for _, messageRaw := range messages {
		sanitizedMessage, messageStats, keepMessage, err := stripClaudeThinkingFromAssistantMessage(messageRaw)
		if err != nil {
			return nil, stats, errors.Wrap(err, "sanitize Claude assistant message for signature retry")
		}
		stats.RemovedThinkingBlocks += messageStats.RemovedThinkingBlocks
		stats.RemovedAssistantMessages += messageStats.RemovedAssistantMessages
		if keepMessage {
			keptMessages = append(keptMessages, sanitizedMessage)
		}
	}

	if stats.RemovedThinkingBlocks == 0 {
		return raw, stats, nil
	}

	encodedMessages, err := encodeClaudeRawJSONArray(keptMessages)
	if err != nil {
		return nil, stats, errors.Wrap(err, "marshal sanitized Claude request messages")
	}
	obj["messages"] = json.RawMessage(encodedMessages)

	encodedRequest, err := encodeClaudeRawJSONObject(obj)
	if err != nil {
		return nil, stats, errors.Wrap(err, "marshal sanitized Claude request")
	}

	return encodedRequest, stats, nil
}

// stripClaudeUnsignedThinkingFromAssistantMessage removes visible assistant thinking blocks that cannot be replayed because they lack signatures.
// Redacted thinking blocks carry opaque data instead of a signature and must be replayed unchanged.
// The function returns the rewritten message, removal stats, whether the message should be kept, and any error.
func stripClaudeUnsignedThinkingFromAssistantMessage(messageRaw json.RawMessage, messageIndex int) ([]byte, claudeUnsignedThinkingStats, bool, error) {
	var stats claudeUnsignedThinkingStats
	var message map[string]json.RawMessage
	if err := json.Unmarshal(messageRaw, &message); err != nil {
		return nil, stats, false, errors.Wrap(err, "unmarshal Claude message")
	}

	var role string
	if rawRole, ok := message["role"]; ok {
		if err := json.Unmarshal(rawRole, &role); err != nil {
			return nil, stats, false, errors.Wrap(err, "unmarshal Claude message role")
		}
	}
	if role != "assistant" {
		return messageRaw, stats, true, nil
	}

	rawContent, ok := message["content"]
	if !ok || len(rawContent) == 0 || rawContent[0] != '[' {
		return messageRaw, stats, true, nil
	}

	var contentBlocks []json.RawMessage
	if err := json.Unmarshal(rawContent, &contentBlocks); err != nil {
		return nil, stats, false, errors.Wrap(err, "unmarshal Claude message content blocks")
	}

	keptBlocks := make([]json.RawMessage, 0, len(contentBlocks))
	for blockIndex, blockRaw := range contentBlocks {
		var block map[string]json.RawMessage
		if err := json.Unmarshal(blockRaw, &block); err != nil {
			return nil, stats, false, errors.Wrap(err, "unmarshal Claude content block")
		}

		var blockType string
		if rawType, exists := block["type"]; exists {
			if err := json.Unmarshal(rawType, &blockType); err != nil {
				return nil, stats, false, errors.Wrap(err, "unmarshal Claude content block type")
			}
		}

		normalizedType := strings.ToLower(strings.TrimSpace(blockType))
		if normalizedType != "thinking" {
			// redacted_thinking has an opaque data field and no signature field.
			// Preserve it, along with unknown future block types, byte-for-byte.
			keptBlocks = append(keptBlocks, blockRaw)
			continue
		}

		var signature string
		if rawSignature, exists := block["signature"]; exists {
			if err := json.Unmarshal(rawSignature, &signature); err != nil {
				return nil, stats, false, errors.Wrap(err, "unmarshal Claude thinking signature")
			}
		}

		if strings.TrimSpace(signature) == "" {
			stats.RemovedThinkingBlocks++
			stats.Locations = append(stats.Locations, messageLocation(messageIndex, blockIndex))
			continue
		}

		keptBlocks = append(keptBlocks, blockRaw)
	}

	if stats.RemovedThinkingBlocks == 0 {
		return messageRaw, stats, true, nil
	}
	if len(keptBlocks) == 0 {
		stats.RemovedAssistantMessages++
		return nil, stats, false, nil
	}

	encodedBlocks, err := encodeClaudeRawJSONArray(keptBlocks)
	if err != nil {
		return nil, stats, false, errors.Wrap(err, "marshal sanitized Claude content blocks")
	}
	message["content"] = json.RawMessage(encodedBlocks)

	encodedMessage, err := encodeClaudeRawJSONObject(message)
	if err != nil {
		return nil, stats, false, errors.Wrap(err, "marshal sanitized Claude message")
	}

	return encodedMessage, stats, true, nil
}

// stripClaudeUnsignedThinkingFromAssistantHistory removes replayed assistant thinking blocks that are missing required signatures.
// stripClaudeUnsignedThinkingFromAssistantHistory preserves untouched fields where possible and returns the rewritten payload plus removal stats.
func stripClaudeUnsignedThinkingFromAssistantHistory(raw []byte) ([]byte, claudeUnsignedThinkingStats, error) {
	var stats claudeUnsignedThinkingStats
	if len(raw) == 0 {
		return raw, stats, nil
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal Claude request for unsigned thinking sanitization")
	}

	rawMessages, ok := obj["messages"]
	if !ok {
		return raw, stats, nil
	}

	var messages []json.RawMessage
	if err := json.Unmarshal(rawMessages, &messages); err != nil {
		return nil, stats, errors.Wrap(err, "unmarshal Claude request messages for unsigned thinking sanitization")
	}

	keptMessages := make([]json.RawMessage, 0, len(messages))
	for messageIndex, messageRaw := range messages {
		sanitizedMessage, messageStats, keepMessage, err := stripClaudeUnsignedThinkingFromAssistantMessage(messageRaw, messageIndex)
		if err != nil {
			return nil, stats, errors.Wrap(err, "sanitize Claude assistant message for unsigned thinking")
		}
		stats.RemovedThinkingBlocks += messageStats.RemovedThinkingBlocks
		stats.RemovedAssistantMessages += messageStats.RemovedAssistantMessages
		stats.Locations = append(stats.Locations, messageStats.Locations...)
		if keepMessage {
			keptMessages = append(keptMessages, sanitizedMessage)
		}
	}

	if stats.RemovedThinkingBlocks == 0 {
		return raw, stats, nil
	}

	encodedMessages, err := encodeClaudeRawJSONArray(keptMessages)
	if err != nil {
		return nil, stats, errors.Wrap(err, "marshal sanitized Claude request messages")
	}
	obj["messages"] = json.RawMessage(encodedMessages)

	encodedRequest, err := encodeClaudeRawJSONObject(obj)
	if err != nil {
		return nil, stats, errors.Wrap(err, "marshal sanitized Claude request")
	}

	return encodedRequest, stats, nil
}

// messageLocation names one content block in validation errors, e.g.
// messages[0].content[1].
func messageLocation(messageIndex, blockIndex int) string {
	return "messages[" + strconv.Itoa(messageIndex) + "].content[" + strconv.Itoa(blockIndex) + "]"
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
