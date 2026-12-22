package openai

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// decodeResult reads the output and error of an item. Both are text for MCP calls,
// while other items, such as the hosted shell's, have a structured value, which is
// kept as it is. Parameters: output and failure are the raw members, empty when the
// item has none. Returns: a wrapped error for a malformed string.
func (o *OutputItem) decodeResult(output, failure json.RawMessage) error {
	text, structured, err := decodeTextOrValue(output)
	if err != nil {
		return errors.Wrap(err, "decode response item output")
	}
	if text != nil {
		o.Output = *text
	}
	o.structuredOutput = structured
	if o.Error, o.structuredError, err = decodeTextOrValue(failure); err != nil {
		return errors.Wrap(err, "decode response item error")
	}
	return nil
}

// decodeTextOrValue splits a member that is usually text. Parameters: raw is the
// member, empty when it is absent. Returns: the text, or a copy of a value of
// another type, both nil for null; and a wrapped error for a malformed string.
func decodeTextOrValue(raw json.RawMessage) (*string, json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0 || bytes.Equal(raw, []byte("null")):
		return nil, nil, nil
	case raw[0] != '"':
		return nil, bytes.Clone(raw), nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, nil, errors.WithStack(err)
	}
	return &text, nil, nil
}

// mcpText returns what a client without MCP items reads about an MCP item, and an
// empty string for other items.
func (o *OutputItem) mcpText() string {
	item := openai_compatible.MCPOutputItem{Type: o.Type, ServerLabel: o.ServerLabel, Name: o.Name, Tools: len(o.Tools), Output: o.Output}
	if item.Output == "" {
		item.Output = string(o.structuredOutput)
	}
	if o.Error != nil {
		item.Error = *o.Error
	} else {
		item.Error = string(o.structuredError)
	}
	return item.Text()
}

// responseAnswerText is the text of Responses output items by the Chat field that
// carries it.
type responseAnswerText struct {
	content, reasoning, refusal string
}

// empty reports whether there is no text.
func (t responseAnswerText) empty() bool {
	return t.content == "" && t.reasoning == "" && t.refusal == ""
}

// fill sets the text fields of a Chat message. Parameters: message is changed.
func (t responseAnswerText) fill(message *model.Message) {
	message.Content, message.Refusal, message.Reasoning = t.content, model.RefusalText(t.refusal), nil
	if t.reasoning != "" {
		message.Reasoning = &t.reasoning
	}
}

// responseItemText returns the text of one output item. Parameters: item is the
// item. Returns: its text, empty for calls and other items without text.
func responseItemText(item *OutputItem) responseAnswerText {
	var content, reasoning, refusal strings.Builder
	switch item.Type {
	case "message":
		if item.Role != "assistant" {
			break
		}
		for _, part := range item.Content {
			switch part.Type {
			case "output_text":
				content.WriteString(part.Text)
			case "output_json":
				if len(part.JSON) > 0 {
					content.Write(part.JSON)
				} else {
					content.WriteString(part.Text)
				}
			case "refusal":
				refusal.WriteString(part.Refusal)
			case "reasoning":
				reasoning.WriteString(part.Text)
			}
		}
	case "reasoning":
		for _, part := range item.Summary {
			if part.Type == "summary_text" {
				reasoning.WriteString(part.Text)
			}
		}
		for _, part := range item.Content {
			if part.Type == "reasoning_text" {
				reasoning.WriteString(part.Text)
			}
		}
	default:
		content.WriteString(item.mcpText())
	}
	return responseAnswerText{content: content.String(), reasoning: reasoning.String(), refusal: refusal.String()}
}

// responseOutputText returns the text of several output items in their order.
// Parameters: output holds the items. Returns: their text.
func responseOutputText(output []OutputItem) responseAnswerText {
	var text responseAnswerText
	for position := range output {
		item := responseItemText(&output[position])
		text.content += item.content
		text.reasoning += item.reasoning
		text.refusal += item.refusal
	}
	return text
}
