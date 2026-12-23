package model

import (
	"encoding/json"
	"strconv"
	"strings"
)

// ResponseEventText returns the text of a protocol field in a Responses event, such as a
// delta. Parameters: raw is the field, valid JSON or empty, and keys are the members that
// hold the text when the field is an object, most preferred first. Returns: the string, the
// member's value, or the field itself as JSON.
func ResponseEventText(raw json.RawMessage, keys ...string) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) == nil {
		for _, key := range keys {
			value, present := object[key]
			if !present {
				continue
			}
			if text, ok := value.(string); ok {
				return text
			}
			if encoded, err := json.Marshal(value); err == nil {
				return string(encoded)
			}
		}
	}
	return strings.TrimSpace(string(raw))
}

// ResponseOutputJSONDoneFields are the fields of a response.output_json.done event that can
// hold the finished JSON.
type ResponseOutputJSONDoneFields struct {
	JSON     json.RawMessage
	PartJSON json.RawMessage
	PartText string
	Output   json.RawMessage
	Text     string
	Delta    json.RawMessage
}

// ExtractResponseOutputJSONDone returns the finished JSON of a response.output_json.done
// event, for its delivery and for the count of an answer without a receipt. Parameter event
// holds the fields, which stay unchanged. Returns: the payload as the provider wrote it, nil
// when there is none.
func ExtractResponseOutputJSONDone(event ResponseOutputJSONDoneFields) json.RawMessage {
	switch {
	case len(event.JSON) > 0:
		return event.JSON
	case len(event.PartJSON) > 0:
		return event.PartJSON
	case event.PartText != "":
		return responseJSONText(event.PartText)
	case len(event.Output) > 0:
		var output any
		if json.Unmarshal(event.Output, &output) == nil {
			if payload := responseJSONPayload(output); len(payload) > 0 {
				return payload
			}
		}
		return event.Output
	case event.Text != "":
		return responseJSONText(event.Text)
	}
	return responseJSONText(ResponseEventText(event.Delta, "json", "partial_json", "text"))
}

// responseJSONPayload returns the first payload inside a decoded output: the text of a
// string, or the first json, text or content member of an object and the first element of an
// array that has one, else the value itself. Parameter node is the output. Returns: the
// payload, nil for null, numbers and booleans.
func responseJSONPayload(node any) json.RawMessage {
	var children []any
	switch value := node.(type) {
	case string:
		return responseJSONText(value)
	case map[string]any:
		children = []any{value["json"], value["text"], value["content"]}
	case []any:
		children = value
	default:
		return nil
	}
	for _, child := range children {
		if payload := responseJSONPayload(child); len(payload) > 0 {
			return payload
		}
	}
	encoded, err := json.Marshal(node)
	if err != nil {
		return nil
	}
	return encoded
}

// responseJSONText returns the JSON inside a protocol string, which can be quoted once more.
// Parameter text is the string. Returns: its trimmed content, nil for a blank text.
func responseJSONText(text string) json.RawMessage {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if text[0] != '`' {
		if unquoted, err := strconv.Unquote(text); err == nil {
			text = unquoted
		}
	}
	return json.RawMessage(text)
}
