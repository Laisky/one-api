package model

import (
	"bytes"
	"encoding/json"
	"strings"
)

// ClaudeToolInvalidJSONKey is the single key of the tool_use input that
// carries tool-call arguments which are not a JSON object. Anthropic documents
// this wrapping for handing unparseable tool input back to the model, so a
// Claude client that validates the call against its schema reports an input
// error to the model instead of running the tool with fabricated arguments.
const ClaudeToolInvalidJSONKey = "INVALID_JSON"

// NormalizeClaudeToolInput turns upstream tool-call argument text into a
// Messages tool_use input, which must be a JSON object. It is the one policy
// every buffered and streamed Claude rendering applies:
//
//   - no arguments (empty, whitespace, or JSON null) become {};
//   - a JSON object is kept unchanged;
//   - a JSON string that itself encodes a JSON object (double-encoded
//     arguments) is unwrapped once;
//   - anything else (invalid or truncated JSON, an array, a scalar, a string
//     that is not an object) becomes {"INVALID_JSON": "<the text>"}.
//
// Parameters: raw is the argument text as the upstream produced it. Returns
// the input object and whether raw was nonempty malformed arguments.
func NormalizeClaudeToolInput(raw []byte) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`), false
	}
	if json.Valid(trimmed) {
		switch trimmed[0] {
		case '{':
			return json.RawMessage(trimmed), false
		case '"':
			var inner string
			if json.Unmarshal(trimmed, &inner) == nil {
				inner = strings.TrimSpace(inner)
				if strings.HasPrefix(inner, "{") && json.Valid([]byte(inner)) {
					return json.RawMessage(inner), false
				}
			}
		}
	}
	return invalidClaudeToolInput(string(trimmed)), true
}

// invalidClaudeToolInput wraps malformed argument text as
// {"INVALID_JSON": text}. Parameters: text is the argument text. Returns the
// wrapped input object.
func invalidClaudeToolInput(text string) json.RawMessage {
	// Marshalling a map with a string value cannot fail; the key is constant.
	out, err := json.Marshal(map[string]string{ClaudeToolInvalidJSONKey: strings.ToValidUTF8(text, "�")})
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return out
}
