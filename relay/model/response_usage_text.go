package model

import (
	"crypto/sha256"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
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
func (a *ResponseUsageAccumulator) consumeOutput(root map[string]json.RawMessage, snapshot bool) {
	if snapshot && (root["choices"] != nil || root["content"] != nil || root["output"] != nil) {
		a.snapshot.Reset()
		a.snapshotBytes = 0
	}
	var choices []struct {
		Text    string                     `json:"text"`
		Message map[string]json.RawMessage `json:"message"`
		Delta   map[string]json.RawMessage `json:"delta"`
	}
	if json.Unmarshal(root["choices"], &choices) == nil {
		for _, choice := range choices {
			a.appendText(choice.Text, snapshot)
			a.consumeChatContent(choice.Message, snapshot)
			a.consumeChatContent(choice.Delta, snapshot)
		}
	}
	a.consumeBlocks(root["content"], snapshot)
	var output []map[string]json.RawMessage
	if json.Unmarshal(root["output"], &output) == nil {
		for outputIndex, item := range output {
			a.consumeOutputItem(item, outputIndex, snapshot)
		}
	}
	kind := responseUsageString(root["type"])
	switch kind {
	case "content_block_delta":
		var delta map[string]json.RawMessage
		if json.Unmarshal(root["delta"], &delta) == nil {
			for _, key := range []string{"text", "thinking", "partial_json"} {
				a.appendText(responseUsageString(delta[key]), false)
			}
			a.reasoningSeen = a.reasoningSeen || responseUsageString(delta["thinking"]) != ""
		}
	case "content_block_start":
		var block map[string]json.RawMessage
		if json.Unmarshal(root["content_block"], &block) == nil {
			a.consumeBlock(block, false)
		}
	case "response.output_json.delta":
		text := responseUsageString(root["delta"])
		if text == "" {
			var delta map[string]json.RawMessage
			if json.Unmarshal(root["delta"], &delta) == nil {
				for _, key := range []string{"partial_json", "json", "text"} {
					if text = responseUsageJSONText(delta[key]); text != "" {
						break
					}
				}
			}
			if text == "" {
				text = strings.TrimSpace(string(root["delta"]))
			}
		}
		a.observeJSONText(root, text, false)
	case "response.output_json.done":
		var part struct {
			JSON json.RawMessage `json:"json"`
			Text string          `json:"text"`
		}
		if err := json.Unmarshal(root["part"], &part); err != nil {
			part.JSON, part.Text = nil, ""
		}
		fields := ResponseOutputJSONDoneFields{JSON: root["json"], PartJSON: part.JSON, PartText: part.Text, Output: root["output"], Text: responseUsageString(root["text"]), Delta: root["delta"]}
		a.observeJSONText(root, string(ExtractResponseOutputJSONDone(fields)), true)
	case "response.output_item.done":
		a.consumeFinishedItem(root)
	case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta",
		"response.mcp_call_arguments.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		a.appendText(responseUsageString(root["delta"]), false)
		a.reasoningSeen = a.reasoningSeen || kind == "response.reasoning_text.delta"
	}
}

// consumeOutputItem extracts the text of one Responses output item. Parameters: item
// is the item, outputIndex its position, and snapshot distinguishes complete output
// from deltas.
func (a *ResponseUsageAccumulator) consumeOutputItem(item map[string]json.RawMessage, outputIndex int, snapshot bool) {
	a.consumeResponseBlocks(item, outputIndex, snapshot)
	a.consumeBlocks(item["summary"], snapshot)
	switch responseUsageString(item["type"]) {
	case "function_call":
		a.appendText(responseUsageString(item["name"]), snapshot)
		a.appendText(responseUsageJSONText(item["arguments"]), snapshot)
	case "custom_tool_call":
		a.appendText(responseUsageString(item["name"]), snapshot)
		a.appendText(responseUsageString(item["input"]), snapshot)
	case "mcp_call":
		a.appendText(responseUsageString(item["name"]), snapshot)
		a.appendText(responseUsageJSONText(item["arguments"]), snapshot)
		a.consumeMCPResult(item, snapshot)
	}
}

// consumeMCPResult counts the result of a call that the provider made to an MCP
// server, which is part of the answer. Parameters: item is the call and snapshot
// distinguishes complete output from deltas.
func (a *ResponseUsageAccumulator) consumeMCPResult(item map[string]json.RawMessage, snapshot bool) {
	a.appendText(responseUsageJSONText(item["output"]), snapshot)
	a.appendText(responseUsageJSONText(item["error"]), snapshot)
}

// consumeFinishedItem counts a finished output item once, for a stream that breaks
// off before the final response repeats it. No delta carries an MCP result, so it
// adds to the deltas too. Parameters: root is the output_item.done event.
func (a *ResponseUsageAccumulator) consumeFinishedItem(root map[string]json.RawMessage) {
	var item map[string]json.RawMessage
	if json.Unmarshal(root["item"], &item) != nil {
		return
	}
	position, _ := a.counter(root, "output_index")
	name := sha256.Sum256([]byte(strconv.Itoa(position) + ":" + responseUsageString(item["id"])))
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
	if responseUsageString(item["type"]) == "mcp_call" {
		a.consumeMCPResult(item, false)
	}
}

// consumeChatContent reads OpenAI message/delta content, refusal, reasoning,
// legacy function calls, and modern tool calls into the selected text buffer.
func (a *ResponseUsageAccumulator) consumeChatContent(message map[string]json.RawMessage, snapshot bool) {
	for _, key := range []string{"content", "refusal"} {
		if text := responseUsageString(message[key]); text != "" {
			a.appendText(text, snapshot)
		} else {
			a.consumeBlocks(message[key], snapshot)
		}
	}
	// These are wire aliases for reasoning. Count identical aliases once,
	// while retaining distinct pieces rather than selecting only one field.
	seen := map[string]struct{}{}
	for _, key := range []string{"reasoning_content", "reasoning", "thinking"} {
		if text := responseUsageString(message[key]); text != "" {
			a.reasoningSeen = true
			if _, exists := seen[text]; exists {
				continue
			}
			seen[text] = struct{}{}
			a.appendText(text, snapshot)
		} else {
			a.consumeBlocks(message[key], snapshot)
		}
	}
	var calls []struct {
		Function map[string]json.RawMessage `json:"function"`
		Custom   map[string]json.RawMessage `json:"custom"`
	}
	if json.Unmarshal(message["tool_calls"], &calls) == nil {
		for _, call := range calls {
			a.appendText(responseUsageString(call.Function["name"]), snapshot)
			a.appendText(responseUsageJSONText(call.Function["arguments"]), snapshot)
			a.appendText(responseUsageString(call.Custom["name"]), snapshot)
			a.appendText(responseUsageString(call.Custom["input"]), snapshot)
		}
	}
	var function map[string]json.RawMessage
	if json.Unmarshal(message["function_call"], &function) == nil {
		a.appendText(responseUsageString(function["name"]), snapshot)
		a.appendText(responseUsageJSONText(function["arguments"]), snapshot)
	}
}

// consumeBlocks handles array-shaped text and Claude content blocks.
func (a *ResponseUsageAccumulator) consumeBlocks(raw json.RawMessage, snapshot bool) {
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return
	}
	for _, block := range blocks {
		a.consumeBlock(block, snapshot)
	}
}

// consumeBlock extracts text, thinking, or tool-use input from one content block.
func (a *ResponseUsageAccumulator) consumeBlock(block map[string]json.RawMessage, snapshot bool) {
	if responseUsageString(block["type"]) == "output_json" && len(block["json"]) > 0 {
		a.appendText(responseUsageRawJSON(block["json"]), snapshot)
	} else {
		a.appendText(responseUsageString(block["text"]), snapshot)
	}
	a.appendText(responseUsageString(block["refusal"]), snapshot)
	a.appendText(responseUsageString(block["thinking"]), snapshot)
	a.reasoningSeen = a.reasoningSeen || responseUsageString(block["thinking"]) != "" || responseUsageString(block["type"]) == "reasoning_text"
	if responseUsageString(block["type"]) == "tool_use" {
		a.appendText(responseUsageString(block["name"]), snapshot)
		if input := string(block["input"]); input != "{}" && input != "null" {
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
