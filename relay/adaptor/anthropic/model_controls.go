package anthropic

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/Laisky/errors/v2"
)

// modelControls states which raw request controls a model takes.
type modelControls struct {
	// label names the model in errors.
	label string
	// modes maps each accepted thinking.type to the type that the model gets.
	modes map[string]string
	// nullIsDefault accepts a null thinking.type and a null effort.
	nullIsDefault bool
	// effort is the effort of a request without one.
	effort string
	// steady is the thinking.type, called steadyName in errors, that takes no xhigh or max
	// effort and keeps one effort for the whole conversation. It is empty for a model
	// without such a type.
	steady, steadyName string
	// forcedTools accepts a tool_choice that forces a call.
	forcedTools bool
}

// controlsOf returns the control policy of a model, or nil for a model without one.
// Parameters: name is the compatibility model ID.
func controlsOf(name string) *modelControls {
	switch {
	case IsClaudeSonnet55(name):
		return &sonnet55Controls
	case IsClaudeHaiku55(name):
		return &haiku55Controls
	case IsClaude56(name):
		return &claude56Controls
	default:
		return nil
	}
}

// normalize checks and rewrites the top-level controls of a request and removes the
// sampling controls. Parameters: obj is the request. Returns: a validation error.
func (m *modelControls) normalize(obj map[string]json.RawMessage) error {
	if obj == nil {
		return errors.New("validation failed: Claude request must be an object")
	}
	mode, err := m.normalizeThinking(obj)
	if err != nil {
		return err
	}
	effort, err := m.requestEffort(obj["output_config"])
	if err != nil {
		return err
	}
	switch effort {
	case "low", "medium", "high":
	case "xhigh", "max":
		if mode == m.steady {
			return errors.Errorf("validation failed: %s requires low, medium or high effort", m.steadyName)
		}
	default:
		return errors.Errorf("validation failed: unsupported %s effort", m.label)
	}
	if err := m.checkToolChoice(obj["tool_choice"]); err != nil {
		return err
	}
	if raw := obj["messages"]; len(raw) > 0 {
		if err := m.checkMessages(raw, mode, effort); err != nil {
			return err
		}
	}
	for _, key := range []string{"temperature", "top_p", "top_k"} {
		delete(obj, key)
	}
	return nil
}

// normalizeThinking stores the thinking.type that the model gets. Parameters: obj is the
// request. Returns: the type, adaptive without the control, or a validation error.
func (m *modelControls) normalizeThinking(obj map[string]json.RawMessage) (string, error) {
	raw := obj["thinking"]
	if isAbsentJSONValue(raw) {
		return "adaptive", nil
	}
	var thinking map[string]json.RawMessage
	if err := json.Unmarshal(raw, &thinking); err != nil {
		return "", errors.Wrap(err, "validation failed: thinking must be an object")
	}
	asked := ""
	if m.nullIsDefault {
		asked = "adaptive"
	}
	if err := json.Unmarshal(thinking["type"], &asked); err != nil {
		return "", errors.Wrap(err, "validation failed: thinking.type must be a string")
	}
	mode, known := m.modes[asked]
	if !known {
		return "", errors.Errorf("validation failed: unsupported %s thinking.type", m.label)
	}
	if mode == "between_tools" && len(thinking) != 1 {
		return "", errors.New("validation failed: between_tools accepts only type, without display, budget_tokens or block_binding")
	}
	if mode != asked {
		thinking["type"] = json.RawMessage(strconv.Quote(mode))
	}
	delete(thinking, "budget_tokens")
	encoded, err := json.Marshal(thinking)
	if err != nil {
		return "", errors.Wrap(err, "validation failed: encode thinking")
	}
	obj["thinking"] = encoded
	return mode, nil
}

// requestEffort reads the effort of a request. Parameters: raw is the output_config.
// Returns: the effort or a validation error. Claude 5.6 also takes a null output_config.
func (m *modelControls) requestEffort(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || m.steady == "" && isAbsentJSONValue(raw) {
		return m.effort, nil
	}
	var output map[string]json.RawMessage
	if err := json.Unmarshal(raw, &output); err != nil {
		return "", errors.Wrap(err, "validation failed: output_config must be an object")
	}
	if output == nil {
		return "", errors.New("validation failed: output_config must be an object")
	}
	effort := m.effort
	raw, exists := output["effort"]
	if exists && !m.nullIsDefault && isAbsentJSONValue(raw) {
		return "", errors.New("validation failed: output_config.effort must be a string")
	}
	if exists {
		if err := json.Unmarshal(raw, &effort); err != nil {
			return "", errors.Wrap(err, "validation failed: output_config.effort must be a string")
		}
	}
	return effort, nil
}

// checkToolChoice refuses a forced tool call for a model without one. Parameters: raw is the
// tool_choice. Returns: a validation error.
func (m *modelControls) checkToolChoice(raw json.RawMessage) error {
	if m.forcedTools || isAbsentJSONValue(raw) {
		return nil
	}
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
	if kind != "auto" && kind != "none" {
		return errors.Errorf("validation failed: %s does not support forced tool_choice; choose auto or none explicitly", m.label)
	}
	return nil
}

// checkMessages refuses an assistant prefill and, in the steady mode, a change of effort.
// Parameters: raw is the message list, mode the thinking.type and effort the effort of the
// request. Returns: a validation error.
func (m *modelControls) checkMessages(raw json.RawMessage, mode, effort string) error {
	var messages []struct {
		Role         string          `json:"role"`
		OutputConfig json.RawMessage `json:"output_config"`
	}
	if err := json.Unmarshal(raw, &messages); err != nil {
		return errors.Wrap(err, "validation failed: invalid Claude messages")
	}
	if len(messages) > 0 && messages[len(messages)-1].Role == "assistant" {
		return errors.Errorf("validation failed: %s does not support assistant prefill", m.label)
	}
	for _, message := range messages {
		if m.steady == "" || len(message.OutputConfig) == 0 {
			continue
		}
		var output map[string]json.RawMessage
		if err := json.Unmarshal(message.OutputConfig, &output); err != nil {
			return errors.Wrap(err, "validation failed: invalid Claude messages")
		}
		raw, exists := output["effort"]
		if !exists || mode != m.steady {
			continue
		}
		var own string
		if err := json.Unmarshal(raw, &own); err != nil {
			return errors.Wrap(err, "validation failed: invalid per-message effort")
		}
		if own != effort {
			return errors.Errorf("validation failed: %s cannot change effort mid-conversation", m.steadyName)
		}
	}
	return nil
}

// isAbsentJSONValue reports whether raw is a missing or null JSON member.
// Parameters: raw is a member value. Returns: true for empty or null input.
func isAbsentJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}
