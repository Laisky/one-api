package model

import (
	"cmp"
	"encoding/json"

	"github.com/Laisky/errors/v2"
)

// ClaudeResponse is the non-streaming Anthropic Messages API Message object that
// converted (non-Anthropic) upstream answers are rendered into.
//
// stop_reason and stop_sequence are always serialized: the Messages contract
// marks them present-but-nullable, so StopSequence encodes as null rather than
// disappearing when no stop sequence matched.
type ClaudeResponse struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Role         string          `json:"role"`
	Model        string          `json:"model"`
	Content      []ClaudeContent `json:"content"`
	StopReason   string          `json:"stop_reason"`
	StopSequence *string         `json:"stop_sequence"`
	Usage        ClaudeUsage     `json:"usage"`
}

// ClaudeContent is one content block of a Messages API response. Its JSON shape
// depends on Type (see MarshalJSON); decoding accepts every field.
type ClaudeContent struct {
	Type string `json:"type"`
	// ExtraContent is a gateway provider-state extension for non-Anthropic tool calls.
	ExtraContent *ToolExtraContent `json:"extra_content,omitempty"`
	Text         string            `json:"text,omitempty"`
	ID           string            `json:"id,omitempty"`
	Name         string            `json:"name,omitempty"`
	Input        json.RawMessage   `json:"input,omitempty"`
	Thinking     string            `json:"thinking,omitempty"`
	Signature    string            `json:"signature,omitempty"`
	// Citations are the sources of a text block. ToolUseID and Content belong to the result
	// block of a server tool. All three keep the encoding of whoever produced them.
	Citations json.RawMessage `json:"citations,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
}

// claudeTextBlockWire is the text block wire shape; text is always present.
type claudeTextBlockWire struct {
	Type         string            `json:"type"`
	Text         string            `json:"text"`
	Citations    json.RawMessage   `json:"citations,omitempty"`
	ExtraContent *ToolExtraContent `json:"extra_content,omitempty"`
}

// claudeThinkingBlockWire is the thinking block wire shape; both thinking and
// signature are always present (an unsigned block carries an empty signature).
type claudeThinkingBlockWire struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

// claudeToolUseBlockWire is the tool_use block wire shape; input is always a
// JSON value, {} when the tool takes no arguments.
type claudeToolUseBlockWire struct {
	Type         string            `json:"type"`
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Input        json.RawMessage   `json:"input"`
	ExtraContent *ToolExtraContent `json:"extra_content,omitempty"`
}

// MarshalJSON renders the block with the field set the Messages contract
// requires for its type: text blocks always carry "text" (even when empty),
// thinking blocks always carry "thinking" and "signature", and tool_use blocks
// always carry "id", "name", and an object "input" normalized by
// NormalizeClaudeToolInput. Other block types keep the generic omitempty
// encoding. It returns the encoded bytes or the marshaling error.
func (c ClaudeContent) MarshalJSON() ([]byte, error) {
	var (
		out []byte
		err error
	)
	switch c.Type {
	case "text":
		out, err = json.Marshal(claudeTextBlockWire{Type: c.Type, Text: c.Text, Citations: c.Citations, ExtraContent: c.ExtraContent})
	case "thinking":
		out, err = json.Marshal(claudeThinkingBlockWire{Type: c.Type, Thinking: c.Thinking, Signature: c.Signature})
	case "tool_use":
		input, _ := NormalizeClaudeToolInput(c.Input)
		out, err = json.Marshal(claudeToolUseBlockWire{Type: c.Type, ID: c.ID, Name: c.Name, Input: input, ExtraContent: c.ExtraContent})
	default:
		type plainClaudeContent ClaudeContent
		out, err = json.Marshal(plainClaudeContent(c))
	}
	if err != nil {
		return nil, errors.Wrapf(err, "marshal Claude %q content block", c.Type)
	}
	return out, nil
}

// ClaudeUsage is the Messages API usage object. input_tokens and output_tokens
// are required; the cache counters are optional and omitted when zero.
type ClaudeUsage struct {
	InputTokens              int                  `json:"input_tokens"`
	OutputTokens             int                  `json:"output_tokens"`
	CacheReadInputTokens     int                  `json:"cache_read_input_tokens,omitempty"`
	CacheCreationInputTokens int                  `json:"cache_creation_input_tokens,omitempty"`
	CacheCreation            *ClaudeCacheCreation `json:"cache_creation,omitempty"`
}

// ClaudeCacheCreation stores Claude cache creation token buckets for different TTL windows.
type ClaudeCacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens,omitempty"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens,omitempty"`
}

// ClaudeUsageFromUsage presents a canonical usage receipt as the Anthropic
// Messages usage object. Anthropic input_tokens excludes cache reads and cache
// writes, and Claude clients (Claude Code's context window, auto-compaction
// trigger, and /context display) size the prompt as input_tokens +
// cache_read_input_tokens + cache_creation_input_tokens.
//
// For OpenAI-semantics usage (see PromptIncludesCacheBuckets) cache_read is the
// cached count, cache_creation is the 5m + 1h writes with their TTL split, and
// input_tokens is the remainder. Buckets that add up to more than the prompt are
// fitted like quota.Compute does at ordinary cache prices: the reads give way, so
// the three buckets sum to PromptTokens. Usage already in Anthropic semantics keeps PromptTokens as
// input_tokens. 12h cache writes have no Anthropic bucket and stay in
// input_tokens. Output is unchanged. Parameters: usage is the receipt (nil
// yields zero usage) and modelName the model it is billed under. Returns: the
// Claude usage object.
func ClaudeUsageFromUsage(usage *Usage, modelName string) ClaudeUsage {
	if usage == nil {
		return ClaudeUsage{}
	}
	read := 0
	if usage.PromptTokensDetails != nil {
		read = max(usage.PromptTokensDetails.CachedTokens, 0)
	}
	write5m, write1h := max(usage.CacheWrite5mTokens, 0), max(usage.CacheWrite1hTokens, 0)
	input := max(usage.PromptTokens, 0)
	if usage.PromptIncludesCacheBuckets(modelName) {
		writes := write5m + write1h
		read = min(read, input-writes-max(usage.CacheWrite12hTokens, 0))
		input -= read + writes
	}
	out := ClaudeUsage{
		InputTokens:              input,
		OutputTokens:             usage.CompletionTokens,
		CacheReadInputTokens:     read,
		CacheCreationInputTokens: write5m + write1h,
	}
	if write5m > 0 || write1h > 0 {
		out.CacheCreation = &ClaudeCacheCreation{Ephemeral5mInputTokens: write5m, Ephemeral1hInputTokens: write1h}
	}
	return out
}

// ConvertedClaudeBillingUsage returns the server-only settlement receipt of a
// Claude Messages response converted from an OpenAI-semantics upstream: the
// prompt, completion, cache-read, and cache-write counters of usage, the breakdown
// of a side with audio and the labels of an estimated count, with TotalTokens =
// prompt + completion.
// Parameters: usage is the measured upstream receipt. Returns: a fresh receipt,
// or nil when usage reports no positive prompt or completion count (the
// controller then keeps its estimate fallback).
func ConvertedClaudeBillingUsage(usage *Usage) *Usage {
	if usage == nil || (usage.PromptTokens <= 0 && usage.CompletionTokens <= 0) {
		return nil
	}
	completion, reason := usage.CompletionTokens, usage.BillingEstimateReason
	if completion <= 0 && usage.PromptTokens > 0 && usage.TotalTokens > usage.PromptTokens && usage.PromptCache != PromptCacheExcluded {
		// The total still states the output that the provider left out.
		completion = usage.TotalTokens - usage.PromptTokens
		reason = cmp.Or(reason, "converted_claude_usage_missing_counters")
	}
	receipt := &Usage{
		PromptTokens:       usage.PromptTokens,
		CompletionTokens:   completion,
		TotalTokens:        usage.PromptTokens + completion,
		CacheWrite5mTokens: max(usage.CacheWrite5mTokens, 0),
		CacheWrite1hTokens: max(usage.CacheWrite1hTokens, 0),
		// The body has no bucket for these, but they have their own price.
		CacheWrite12hTokens: max(usage.CacheWrite12hTokens, 0),
		PromptCache:         usage.PromptCache,
		// The labels of an estimated or upper-bound count belong to the count.
		BillingEstimateReason:   reason,
		BillingUpperBoundReason: usage.BillingUpperBoundReason,
		OutputEstimate:          usage.OutputEstimate,
	}
	if usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens > 0 {
		receipt.PromptTokensDetails = &UsagePromptTokensDetails{CachedTokens: usage.PromptTokensDetails.CachedTokens}
	}
	// Audio has a price of its own, so its breakdown belongs to the receipt.
	if details := usage.PromptTokensDetails; details != nil && details.AudioTokens > 0 {
		owned := *details
		owned.CachedTokens = max(owned.CachedTokens, 0)
		receipt.PromptTokensDetails = &owned
	}
	if details := usage.CompletionTokensDetails; details != nil && details.AudioTokens > 0 {
		owned := *details
		receipt.CompletionTokensDetails = &owned
	}
	return receipt
}
