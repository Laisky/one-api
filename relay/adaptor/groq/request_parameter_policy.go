package groq

import (
	"encoding/json"
	"slices"
)

// groqAcceptsReasoningHistory reports whether assistant messages may carry
// reasoning. Groq documents the member only for models that support reasoning, so
// a listed model without that feature does not get it. Unlisted models keep it.
// Parameters: modelName is the upstream model. Returns: false only for a listed
// model that does not reason.
// Source (verified 2026-12-22): https://console.groq.com/docs/api-reference
func groqAcceptsReasoningHistory(modelName string) bool {
	config, listed := ModelRatios[modelName]
	return !listed || slices.Contains(config.SupportedFeatures, "reasoning")
}

// normalizeGroqChatParameters removes fields explicitly rejected by Groq Chat
// Completions. It preserves opaque JSON, tool identities, supported sampling,
// output limits and invalid values that need an ordinary validation error.
// Input bytes are never modified. Malformed input is left for normal validation.
// Source (verified 2026-09-24): https://console.groq.com/docs/openai
func normalizeGroqChatParameters(body []byte) ([]byte, int) {
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil || root == nil {
		return body, 0
	}
	// Audio, embedding and native Responses requests do not use this contract.
	var messages []json.RawMessage
	if json.Unmarshal(root["messages"], &messages) != nil {
		return body, 0
	}
	removed := 0
	for _, key := range []string{"logprobs", "logit_bias", "top_logprobs", "top_k"} {
		if _, ok := root[key]; ok {
			delete(root, key)
			removed++
		}
	}
	drop := []string{"name"}
	var modelName string
	if json.Unmarshal(root["model"], &modelName) == nil && !groqAcceptsReasoningHistory(modelName) {
		drop = append(drop, "reasoning", "reasoning_content", "thinking")
	}
	messagesChanged := false
	for i, raw := range messages {
		var message map[string]json.RawMessage
		if json.Unmarshal(raw, &message) != nil || message == nil {
			continue
		}
		before := len(message)
		for _, key := range drop {
			delete(message, key)
		}
		if len(message) == before {
			continue
		}
		encoded, err := json.Marshal(message)
		if err != nil {
			return body, 0
		}
		messages[i] = encoded
		messagesChanged = true
		removed += before - len(message)
	}
	if messagesChanged {
		encoded, err := json.Marshal(messages)
		if err != nil {
			return body, 0
		}
		root["messages"] = encoded
	}
	if removed == 0 {
		return body, 0
	}
	encoded, err := json.Marshal(root)
	if err != nil {
		return body, 0
	}
	return encoded, removed
}
