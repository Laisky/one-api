package reasoningreplay

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// members are the message members that can carry reasoning, by precedence when a
// message has more than one of them.
var members = []Field{FieldReasoningContent, FieldReasoning, "thinking"}

// Text returns the replayed reasoning of a message. Parameters: message is one
// history message. Returns: the first non-empty reasoning member, or "".
func Text(message *model.Message) string {
	for _, value := range []*string{message.ReasoningContent, message.Reasoning, message.Thinking} {
		if value != nil && *value != "" {
			return *value
		}
	}
	return ""
}

// ScopeMessages gives the reasoning of every message the one member that field
// names. Parameters: messages is the history and field the destination's member.
// Returns: messages itself when nothing changes, else a copy, and whether it changed.
func ScopeMessages(messages []model.Message, field Field) ([]model.Message, bool) {
	changed := false
	for i := range messages {
		message := &messages[i]
		target := field.target(message.ReasoningContent != nil, message.Reasoning != nil, message.Thinking != nil)
		if target == FieldUnknown {
			continue
		}
		text := Text(message)
		if !changed {
			messages, changed = append([]model.Message(nil), messages...), true
			message = &messages[i]
		}
		message.ReasoningContent, message.Reasoning, message.Thinking = nil, nil, nil
		switch {
		case text == "" || target == FieldNone:
		case target == FieldReasoning:
			message.Reasoning = &text
		default:
			message.ReasoningContent = &text
		}
	}
	return messages, changed
}

// target returns the member one message has to use instead of its present ones.
// Parameters: content, reasoning and thinking report which members it has. Returns:
// FieldUnknown when the message is right as it is.
func (field Field) target(content, reasoning, thinking bool) Field {
	switch {
	case !content && !reasoning && !thinking:
		return FieldUnknown
	case field == FieldUnknown:
		if !thinking {
			return FieldUnknown
		}
		return FieldReasoningContent // no provider documents "thinking"
	case field == FieldReasoning && reasoning && !content && !thinking,
		field == FieldReasoningContent && content && !reasoning && !thinking:
		return FieldUnknown
	default:
		return field
	}
}

// ScopeBody applies ScopeMessages to a serialized Chat body and keeps every other
// member as it is. Parameters: body is the JSON request and field the
// destination's member. Returns: body itself when nothing changes, whether it
// changed, and a wrapped error when a rewritten part cannot be encoded.
func ScopeBody(body []byte, field Field) ([]byte, bool, error) {
	if !bytes.Contains(body, []byte("reasoning")) && !bytes.Contains(body, []byte("thinking")) && !bytes.Contains(body, []byte(`\u00`)) {
		return body, false, nil
	}
	var root map[string]json.RawMessage
	var messages []json.RawMessage
	if json.Unmarshal(body, &root) != nil || json.Unmarshal(root["messages"], &messages) != nil {
		return body, false, nil // not a Chat body; the destination validates it
	}
	changed := false
	for i, raw := range messages {
		var message map[string]json.RawMessage
		if json.Unmarshal(raw, &message) != nil {
			continue
		}
		has := func(member Field) bool { _, ok := message[string(member)]; return ok }
		target := field.target(has(FieldReasoningContent), has(FieldReasoning), has("thinking"))
		if target == FieldUnknown {
			continue
		}
		var value json.RawMessage
		for _, member := range members {
			var text string
			if value == nil && json.Unmarshal(message[string(member)], &text) == nil && text != "" {
				value = message[string(member)]
			}
			delete(message, string(member))
		}
		if value != nil && target != FieldNone {
			message[string(target)] = value
		}
		encoded, err := json.Marshal(message)
		if err != nil {
			return nil, false, errors.Wrap(err, "encode replayed message")
		}
		messages[i], changed = encoded, true
	}
	if !changed {
		return body, false, nil
	}
	encoded, err := json.Marshal(messages)
	if err != nil {
		return nil, false, errors.Wrap(err, "encode replayed messages")
	}
	root["messages"] = encoded
	scoped, err := json.Marshal(root)
	if err != nil {
		return nil, false, errors.Wrap(err, "encode chat body")
	}
	return scoped, true, nil
}
