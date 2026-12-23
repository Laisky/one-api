package model

import (
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/one-api/common"
)

// appendText retains a bounded prefix for tokenization while counting all text
// bytes. snapshot distinguishes complete output from incremental deltas.
func (a *ResponseUsageAccumulator) appendText(text string, snapshot bool) {
	builder, size := &a.text, &a.textBytes
	if snapshot {
		builder, size = &a.snapshot, &a.snapshotBytes
	}
	*size += len(text)
	remaining := responseUsageTextLimit - builder.Len()
	if len(text) > remaining {
		text = text[:remaining]
		for len(text) > 0 && !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
	}
	builder.WriteString(text)
}

// consumeOutput extracts billable text, reasoning, and tool arguments without
// adding terminal response snapshots to their already observed streamed deltas.
func (a *ResponseUsageAccumulator) consumeOutput(root common.JSONObject, snapshot bool) {
	if snapshot && (root.Get("choices") != nil || root.Get("content") != nil || root.Get("output") != nil) {
		a.snapshot.Reset()
		a.snapshotBytes = 0
	}
	a.consumeChoices(root.Get("choices"), snapshot)
	a.consumeBlocks(root.Get("content"), snapshot)
	eachJSONObject(root.Get("output"), nil, func(outputIndex int, item common.JSONObject) {
		a.consumeOutputItem(item, outputIndex, snapshot)
	})
	kind := responseUsageString(root.Get("type"))
	switch kind {
	case "content_block_delta":
		if delta, ok := common.ParseJSONObject(nil, root.Get("delta")); ok {
			for _, key := range []string{"text", "thinking", "partial_json"} {
				a.appendText(responseUsageString(delta.Get(key)), false)
			}
			a.reasoningSeen = a.reasoningSeen || responseUsageString(delta.Get("thinking")) != ""
		}
	case "content_block_start":
		if block, ok := common.ParseJSONObject(nil, root.Get("content_block")); ok {
			a.consumeBlock(block, false)
		}
	case "response.output_json.delta":
		text := responseUsageString(root.Get("delta"))
		if text == "" {
			if delta, ok := common.ParseJSONObject(nil, root.Get("delta")); ok {
				for _, key := range []string{"partial_json", "json", "text"} {
					if text = responseUsageJSONText(delta.Get(key)); text != "" {
						break
					}
				}
			}
			if text == "" {
				text = strings.TrimSpace(string(root.Get("delta")))
			}
		}
		a.observeJSONText(root, text, false)
	case "response.output_json.done":
		var part struct {
			JSON json.RawMessage `json:"json"`
			Text string          `json:"text"`
		}
		if err := json.Unmarshal(root.Get("part"), &part); err != nil {
			part.JSON, part.Text = nil, ""
		}
		fields := ResponseOutputJSONDoneFields{JSON: root.Get("json"), PartJSON: part.JSON, PartText: part.Text, Output: root.Get("output"), Text: responseUsageString(root.Get("text")), Delta: root.Get("delta")}
		a.observeJSONText(root, string(ExtractResponseOutputJSONDone(fields)), true)
	case "response.output_item.done":
		a.consumeFinishedItem(root)
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta",
		"response.mcp_call_arguments.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		a.appendText(responseUsageString(root.Get("delta")), false)
		a.reasoningSeen = a.reasoningSeen || kind == "response.reasoning_text.delta"
	}
}

// consumeChoices reads the choices of a Chat answer or chunk. Parameters: raw is the choices
// member and snapshot distinguishes complete output from deltas. It ignores choices of
// another shape.
func (a *ResponseUsageAccumulator) consumeChoices(raw json.RawMessage, snapshot bool) {
	eachJSONObject(raw, chatChoiceShape, func(_ int, choice common.JSONObject) {
		var buf jsonObjectBuffer
		a.appendText(responseUsageString(choice.Field("text")), snapshot)
		for _, name := range []string{"message", "delta"} {
			if content, ok := common.ParseJSONObject(buf[:0], choice.Field(name)); ok {
				a.consumeChatContent(content, snapshot)
			}
		}
	})
}

// consumeOutputItem extracts the text of one Responses output item. Parameters: item
// is the item, outputIndex its position, and snapshot distinguishes complete output
// from deltas.
func (a *ResponseUsageAccumulator) consumeOutputItem(item common.JSONObject, outputIndex int, snapshot bool) {
	a.consumeResponseBlocks(item, outputIndex, snapshot)
	a.consumeBlocks(item.Get("summary"), snapshot)
	switch responseUsageString(item.Get("type")) {
	case "function_call":
		a.appendText(responseUsageString(item.Get("name")), snapshot)
		a.appendText(responseUsageJSONText(item.Get("arguments")), snapshot)
	case "custom_tool_call":
		a.appendText(responseUsageString(item.Get("name")), snapshot)
		a.appendText(responseUsageString(item.Get("input")), snapshot)
	case "mcp_call":
		a.appendText(responseUsageString(item.Get("name")), snapshot)
		a.appendText(responseUsageJSONText(item.Get("arguments")), snapshot)
		a.consumeMCPResult(item, snapshot)
	}
}

// consumeMCPResult counts the result of a call that the provider made to an MCP
// server, which is part of the answer. Parameters: item is the call and snapshot
// distinguishes complete output from deltas.
func (a *ResponseUsageAccumulator) consumeMCPResult(item common.JSONObject, snapshot bool) {
	a.appendText(responseUsageJSONText(item.Get("output")), snapshot)
	a.appendText(responseUsageJSONText(item.Get("error")), snapshot)
}

// consumeFinishedItem counts a finished output item once, for a stream that breaks
// off before the final response repeats it. No delta carries an MCP result, so it
// adds to the deltas too. Parameters: root is the output_item.done event.
func (a *ResponseUsageAccumulator) consumeFinishedItem(root common.JSONObject) {
	item, ok := common.ParseJSONObject(nil, root.Get("item"))
	if !ok {
		return
	}
	position, _ := a.counter(root, "output_index")
	name := sha256.Sum256([]byte(strconv.Itoa(position) + ":" + responseUsageString(item.Get("id"))))
	if _, repeated := a.finishedItems[name]; repeated {
		return
	}
	if len(a.finishedItems) < responseUsageJSONPartLimit {
		if a.finishedItems == nil {
			a.finishedItems = map[[sha256.Size]byte]struct{}{}
		}
		a.finishedItems[name] = struct{}{}
	}
	a.consumeOutputItem(item, position, true)
	if responseUsageString(item.Get("type")) == "mcp_call" {
		a.consumeMCPResult(item, false)
	}
}

// consumeChatContent reads OpenAI message/delta content, refusal, reasoning,
// legacy function calls, and modern tool calls into the selected text buffer.
func (a *ResponseUsageAccumulator) consumeChatContent(message common.JSONObject, snapshot bool) {
	for _, key := range []string{"content", "refusal"} {
		if text := responseUsageString(message.Get(key)); text != "" {
			a.appendText(text, snapshot)
		} else {
			a.consumeBlocks(message.Get(key), snapshot)
		}
	}
	// These are wire aliases for reasoning. Count identical aliases once,
	// while retaining distinct pieces rather than selecting only one field.
	seen := map[string]struct{}{}
	for _, key := range []string{"reasoning_content", "reasoning", "thinking"} {
		if text := responseUsageString(message.Get(key)); text != "" {
			a.reasoningSeen = true
			if _, exists := seen[text]; exists {
				continue
			}
			seen[text] = struct{}{}
			a.appendText(text, snapshot)
		} else {
			a.consumeBlocks(message.Get(key), snapshot)
		}
	}
	eachJSONObject(message.Get("tool_calls"), chatToolCallShape, func(_ int, call common.JSONObject) {
		var buf jsonObjectBuffer
		if function, ok := common.ParseJSONObject(buf[:0], call.Field("function")); ok {
			a.appendText(responseUsageString(function.Get("name")), snapshot)
			a.appendText(responseUsageJSONText(function.Get("arguments")), snapshot)
		}
		if custom, ok := common.ParseJSONObject(buf[:0], call.Field("custom")); ok {
			a.appendText(responseUsageString(custom.Get("name")), snapshot)
			a.appendText(responseUsageString(custom.Get("input")), snapshot)
		}
	})
	if function, ok := common.ParseJSONObject(nil, message.Get("function_call")); ok {
		a.appendText(responseUsageString(function.Get("name")), snapshot)
		a.appendText(responseUsageJSONText(function.Get("arguments")), snapshot)
	}
}

// consumeBlocks handles array-shaped text and Claude content blocks.
func (a *ResponseUsageAccumulator) consumeBlocks(raw json.RawMessage, snapshot bool) {
	eachJSONObject(raw, nil, func(_ int, block common.JSONObject) { a.consumeBlock(block, snapshot) })
}

// chatChoiceShape and chatToolCallShape state the first byte of the members that their
// objects must have, unless a member is missing or null.
var (
	chatChoiceShape   = map[string]byte{"text": '"', "message": '{', "delta": '{'}
	chatToolCallShape = map[string]byte{"function": '{', "custom": '{'}
)

// eachJSONObject calls visit for every element of a JSON array of objects. An array with an
// element of another shape is skipped as a whole, like one that does not decode into its Go
// type. Parameters: raw is valid JSON or empty and shape describes the elements, nil for any
// object.
func eachJSONObject(raw json.RawMessage, shape map[string]byte, visit func(index int, object common.JSONObject)) {
	if len(raw) == 0 || raw[0] != '[' {
		return
	}
	var buf jsonObjectBuffer
	for _, element := range common.JSONElements(raw) {
		if element[0] == 'n' {
			continue
		}
		if element[0] != '{' {
			return
		}
		if shape == nil {
			continue
		}
		object, _ := common.ParseJSONObject(buf[:0], element)
		for name, first := range shape {
			if value := object.Field(name); value != nil && value[0] != first && value[0] != 'n' {
				return
			}
		}
	}
	for index, element := range common.JSONElements(raw) {
		object, _ := common.ParseJSONObject(buf[:0], element)
		visit(index, object)
	}
}

// consumeBlock extracts text, thinking, or tool-use input from one content block.
func (a *ResponseUsageAccumulator) consumeBlock(block common.JSONObject, snapshot bool) {
	if responseUsageString(block.Get("type")) == "output_json" && len(block.Get("json")) > 0 {
		a.appendText(responseUsageRawJSON(block.Get("json")), snapshot)
	} else {
		a.appendText(responseUsageString(block.Get("text")), snapshot)
	}
	a.appendText(responseUsageString(block.Get("refusal")), snapshot)
	a.appendText(responseUsageString(block.Get("thinking")), snapshot)
	a.reasoningSeen = a.reasoningSeen || responseUsageString(block.Get("thinking")) != "" || responseUsageString(block.Get("type")) == "reasoning_text"
	if responseUsageString(block.Get("type")) == "tool_use" {
		a.appendText(responseUsageString(block.Get("name")), snapshot)
		if input := string(block.Get("input")); input != "{}" && input != "null" {
			a.appendText(input, snapshot)
		}
	}
}

// responseUsageRawJSON preserves application JSON syntax at explicit JSON leaf fields.
// Unlike protocol strings and tool arguments, quotes, null, and numeric lexemes are output text.
func responseUsageRawJSON(raw json.RawMessage) string {
	return strings.TrimSpace(string(raw))
}

// responseUsageJSONText returns string content or compact structured JSON, matching
// the converter's object argument serialization. Absent and null values add no text.
func responseUsageJSONText(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}
