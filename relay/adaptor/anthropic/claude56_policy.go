package anthropic

import (
	"encoding/json"
	"strings"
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
	return claude56Controls.normalize(obj)
}

// claude56Controls are the documented controls of Claude 5.6. A request may change its
// effort at any message.
var claude56Controls = modelControls{
	label:  "Claude 5.6",
	modes:  map[string]string{"adaptive": "adaptive", "enabled": "adaptive", "disabled": "adaptive", "between_tools": "adaptive"},
	effort: "high",
}
