package model

import (
	"encoding/json"
	"strings"
)

// OutputEstimate says how the output of a receipt was counted.
type OutputEstimate uint8

const (
	// OutputReported is the provider's own count.
	OutputReported OutputEstimate = iota
	// OutputWithReasoning is a local count of the answer's text, tool calls and
	// reasoning text.
	OutputWithReasoning
	// OutputWithoutReasoning is a local count of an answer that showed no
	// reasoning. A model can have reasoned without showing or reporting it.
	OutputWithoutReasoning
)

// LocalOutputEstimate classifies a local output count. Parameters: reasoningSeen
// states whether the counted answer showed reasoning text. Returns: the class.
func LocalOutputEstimate(reasoningSeen bool) OutputEstimate {
	if reasoningSeen {
		return OutputWithReasoning
	}
	return OutputWithoutReasoning
}

// UnattributedOutputReason labels tokens that a provider counted outside both of
// its counters without saying what they are. They are charged as output, the
// dearest token kind of a text model.
const UnattributedOutputReason = "unattributed_total_tokens_charged_as_output"

// maxRestatedUsageCounter bounds the counters RestateFromTotal reads, so a sum of
// them cannot overflow. No request can reach a token count this large.
const maxRestatedUsageCounter = 1 << 40

// RestateFromTotal gives a receipt OpenAI semantics: completion_tokens includes
// reasoning and total_tokens is prompt plus completion. Some providers count
// tokens only in total_tokens. xAI Chat reports 32 + 9 with 94 reasoning tokens
// and a total of 135, and the Gemini compatibility endpoint reports 15 + 18 with a
// total of 175. Charging the two counters alone would leave those tokens free.
//
// Tokens that only the total contains become input when the receipt names a
// matching input count (cache reads or writes outside prompt_tokens, or audio
// input that Mistral reports in seconds), and output otherwise. Output without a
// matching reasoning count is labeled with BillingUpperBoundReason. A reasoning
// count above completion_tokens cannot be part of it and is added too. A receipt
// whose numbers already agree is left alone, so calling this again is harmless and
// providers that count reasoning inside completion_tokens are never charged twice.
//
// Call it only for a provider's own receipt in an OpenAI format, never for native
// Anthropic or Gemini counters, embeddings or local estimates. A receipt without a
// prompt or an output count is left to the caller's estimate.
//
// Returns: whether a counter changed.
func (u *Usage) RestateFromTotal() bool {
	if u == nil || u.PromptCache == PromptCacheExcluded || u.PromptTokens <= 0 || u.CompletionTokens < 0 ||
		max(u.PromptTokens, u.CompletionTokens, u.TotalTokens) > maxRestatedUsageCounter {
		return false
	}
	reasoning := 0
	if details := u.CompletionTokensDetails; details != nil {
		reasoning = min(max(details.ReasoningTokens, 0), maxRestatedUsageCounter)
	}
	if u.CompletionTokens == 0 && reasoning == 0 {
		return false
	}
	changed := false
	if gap := u.TotalTokens - u.PromptTokens - u.CompletionTokens; gap > 0 {
		input, cache := u.inputOnlyInTotal(gap, reasoning)
		if input == 0 && gap != reasoning && u.BillingUpperBoundReason == "" {
			u.BillingUpperBoundReason = UnattributedOutputReason
		}
		if cache {
			u.PromptCache = PromptCacheIncluded
		} else if input > 0 {
			// These are the recordings that PromptAudioSeconds measures. Naming them as
			// audio keeps a tariff per second from charging them again as text.
			var details UsagePromptTokensDetails
			if u.PromptTokensDetails != nil {
				details = *u.PromptTokensDetails
			}
			details.AudioTokens = max(details.AudioTokens, input)
			u.PromptTokensDetails = &details
		}
		u.PromptTokens += input
		u.CompletionTokens += gap - input
		changed = true
	}
	if reasoning > u.CompletionTokens {
		u.CompletionTokens += reasoning
		changed = true
	}
	if changed {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return changed
}

// inputOnlyInTotal splits tokens that only total_tokens contains. Parameters: gap
// is their positive count and reasoning the reported reasoning count. Returns: how
// many of them are input, and whether that input is prompt cache traffic.
func (u *Usage) inputOnlyInTotal(gap, reasoning int) (input int, cache bool) {
	if gap == reasoning {
		return 0, false
	}
	cached := max(u.CachedTokens, u.PromptCacheHitTokens, 0)
	writes := max(u.CacheWriteTokens, u.CacheWrite5mTokens+u.CacheWrite1hTokens+u.CacheWrite12hTokens, 0)
	if details := u.PromptTokensDetails; details != nil {
		cached = max(cached, details.CachedTokens)
		writes = max(writes, details.CacheWriteTokens)
	}
	for _, count := range []int{cached, writes, cached + writes} {
		if count > 0 && (count == gap || count == gap-reasoning) {
			return count, true
		}
	}
	if u.PromptAudioSeconds > 0 {
		return gap, false
	}
	return 0, false
}

// RewriteUsageCounters puts restated counters into a provider's JSON body without
// touching any other member, for handlers that forward the provider's bytes.
// Parameters: raw is a Chat Completions body or chunk, a Responses object or a
// Responses stream event; usage holds the counters. Returns: the rewritten body, or
// raw itself when it carries no usage object.
func RewriteUsageCounters(raw []byte, usage *Usage) []byte {
	var root map[string]json.RawMessage
	if usage == nil || json.Unmarshal(raw, &root) != nil || root == nil {
		return raw
	}
	changed := rewriteUsageMember(root, usage)
	var response map[string]json.RawMessage
	if json.Unmarshal(root["response"], &response) == nil && response != nil && rewriteUsageMember(response, usage) {
		if encoded, err := json.Marshal(response); err == nil {
			root["response"], changed = encoded, true
		}
	}
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return encoded
}

// rewriteUsageMember replaces the counters of the usage object in envelope.
// Parameters: envelope is a decoded JSON object, changed in place, and usage holds
// the counters. Returns: whether envelope carried a usage object.
func rewriteUsageMember(envelope map[string]json.RawMessage, usage *Usage) bool {
	var counters map[string]json.RawMessage
	if json.Unmarshal(envelope["usage"], &counters) != nil || counters == nil {
		return false
	}
	prompt, completion := "prompt_tokens", "completion_tokens"
	if _, ok := counters["output_tokens"]; ok {
		prompt, completion = "input_tokens", "output_tokens"
	}
	for name, count := range map[string]int{prompt: usage.PromptTokens, completion: usage.CompletionTokens, "total_tokens": usage.TotalTokens} {
		encoded, err := json.Marshal(count)
		if err != nil {
			return false
		}
		counters[name] = encoded
	}
	encoded, err := json.Marshal(counters)
	if err != nil {
		return false
	}
	envelope["usage"] = encoded
	return true
}

// GeneratedText joins everything a chat message or delta shows that the model
// generated: text, a refusal, reasoning, and the arguments of tool calls. Images and
// speech are not text. Returns: the text, and whether it includes reasoning.
func (m *Message) GeneratedText() (string, bool) {
	if m == nil {
		return "", false
	}
	text := m.StringContent()
	if parts, ok := m.Content.([]MessageContent); ok {
		for i := range parts {
			if parts[i].Text != nil && strings.EqualFold(parts[i].Type, ContentTypeText) {
				text += *parts[i].Text
			}
		}
	}
	reasoning := m.ReasoningText()
	text += string(m.Refusal) + reasoning
	for i := range m.ToolCalls {
		text += m.ToolCalls[i].CallText()
	}
	return text, reasoning != ""
}

// ReasoningText joins the reasoning a chat message shows. Providers repeat the same
// text under several field names, so equal texts count once. Returns: the text, or
// an empty string when the message shows no reasoning.
func (m *Message) ReasoningText() string {
	if m == nil {
		return ""
	}
	text := ""
	seen := map[string]bool{"": true}
	for _, alias := range []*string{m.ReasoningContent, m.Reasoning, m.Thinking} {
		if alias != nil && !seen[*alias] {
			seen[*alias] = true
			text += *alias
		}
	}
	return text
}
