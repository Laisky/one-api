package anthropic

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
)

// IsClaude56 reports whether name is one of the published native Claude 5.6
// IDs (claude-opus-5-6 or claude-sonnet-5-6). It ignores casing and
// surrounding whitespace, but never guesses cloud namespaces or deployment
// aliases. Parameters: name is a requested or mapped model ID. Returns: true
// for the two canonical IDs only.
func IsClaude56(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude-opus-5-6", "claude-sonnet-5-6":
		return true
	default:
		return false
	}
}

// NormalizeClaude56Controls validates and normalizes the documented Claude 5.6
// request controls in obj. Both models think adaptively on every request:
// legacy manual (enabled), opt-out (disabled) and between_tools modes are
// rewritten to adaptive, matching the gateway's handling of the other
// always-thinking Claude models, and budget_tokens is removed. Unsupported
// controls the provider would reject with HTTP 400 are refused locally:
// forced tool_choice (any/tool), assistant prefill, and unknown effort values.
// Sampling parameters are removed. It changes only top-level controls and
// preserves conversation blocks, signatures and unknown fields.
// Parameters: name is the compatibility model ID; obj is the decoded root
// object and is modified in place. Returns: nil, or a validation error.
// Sources (verified 2026-12-21):
//   - https://platform.claude.com/docs/en/models/opus-5-6/migration-guide
//   - https://platform.claude.com/docs/en/models/sonnet-5-6/migration-guide
//   - https://platform.claude.com/docs/en/build-with-claude/effort
func NormalizeClaude56Controls(name string, obj map[string]json.RawMessage) error {
	if !IsClaude56(name) {
		return nil
	}
	if obj == nil {
		return errors.New("validation failed: Claude request must be an object")
	}
	if raw := obj["thinking"]; !isAbsentJSONValue(raw) {
		var thinking map[string]json.RawMessage
		if err := json.Unmarshal(raw, &thinking); err != nil || thinking == nil {
			return errors.New("validation failed: thinking must be an object")
		}
		var mode string
		if err := json.Unmarshal(thinking["type"], &mode); err != nil {
			return errors.Wrap(err, "validation failed: thinking.type must be a string")
		}
		switch mode {
		case "adaptive":
		case "enabled", "disabled", "between_tools":
			thinking["type"] = json.RawMessage(`"adaptive"`)
		default:
			return errors.New("validation failed: unsupported Claude 5.6 thinking.type")
		}
		delete(thinking, "budget_tokens")
		normalized, err := json.Marshal(thinking)
		if err != nil {
			return errors.Wrap(err, "validation failed: encode thinking")
		}
		obj["thinking"] = normalized
	}
	if raw := obj["output_config"]; !isAbsentJSONValue(raw) {
		var output map[string]json.RawMessage
		if err := json.Unmarshal(raw, &output); err != nil || output == nil {
			return errors.New("validation failed: output_config must be an object")
		}
		if rawEffort, exists := output["effort"]; exists {
			var effort string
			if err := json.Unmarshal(rawEffort, &effort); err != nil {
				return errors.Wrap(err, "validation failed: output_config.effort must be a string")
			}
			switch effort {
			case "low", "medium", "high", "xhigh", "max":
			default:
				return errors.New("validation failed: unsupported Claude 5.6 effort")
			}
		}
	}
	if raw := obj["tool_choice"]; !isAbsentJSONValue(raw) {
		var kind string
		if err := json.Unmarshal(raw, &kind); err != nil {
			var choice struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(raw, &choice); err != nil {
				return errors.Wrap(err, "validation failed: invalid tool_choice")
			}
			kind = choice.Type
		}
		switch kind {
		case "auto", "none":
		default:
			return errors.New("validation failed: Claude 5.6 does not support forced tool_choice; choose auto or none explicitly")
		}
	}
	if len(obj["messages"]) > 0 {
		var messages []struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(obj["messages"], &messages); err != nil {
			return errors.Wrap(err, "validation failed: invalid Claude messages")
		}
		if len(messages) > 0 && messages[len(messages)-1].Role == "assistant" {
			return errors.New("validation failed: Claude 5.6 does not support assistant prefill")
		}
	}
	for _, key := range []string{"temperature", "top_p", "top_k"} {
		delete(obj, key)
	}
	return nil
}

// isAbsentJSONValue reports whether raw is a missing or null JSON member.
// Parameters: raw is a member value. Returns: true for empty or null input.
func isAbsentJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}
