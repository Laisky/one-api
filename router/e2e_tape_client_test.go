package router

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/stretchr/testify/require"
)

// tapeTool is the function that the tool cases declare.
const tapeTool = `{"name":"get_weather","description":"Returns the weather of a city","%s":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}`

// tapeTools returns the tool member of a request. Parameters: protocol selects its shape.
func tapeTools(protocol string) string {
	switch protocol {
	case e2eResponses:
		return `,"tools":[{"type":"function",` + fmt.Sprintf(tapeTool, "parameters")[1:] + `]`
	case e2eMessages:
		return `,"tools":[` + fmt.Sprintf(tapeTool, "input_schema") + `]`
	}
	return `,"tools":[{"type":"function","function":` + fmt.Sprintf(tapeTool, "parameters") + `}]`
}

// tapeToolLoop asks for the weather, answers the model's tool call as a client does, with
// everything the first answer held, and expects the result in the second answer.
// Parameters: r runs the case, protocol and stream select the requests.
func tapeToolLoop(r *tapeRun, protocol string, stream bool) {
	path, body := tapeRequestBody(protocol, r.provider.model, stream, "What is the weather in Paris? Use the tool, then answer in one short sentence.", tapeTools(protocol))
	history, results := tapeTurn(r, protocol, stream, r.send(path, body))
	require.NotEmpty(r.t, results, "the model must call the tool")
	var request map[string]any
	require.NoError(r.t, json.Unmarshal([]byte(body), &request))
	member := "messages"
	if protocol == e2eResponses {
		member = "input"
	}
	request[member] = append(append(request[member].([]any), history...), results...)
	second, err := json.Marshal(request)
	require.NoError(r.t, err)
	require.Contains(r.t, tapeText(r.send(path, string(second)), protocol, stream), "21")
}

// tapeText returns the text of an answer. Parameters: body is the answer, protocol and
// stream describe it.
func tapeText(body, protocol string, stream bool) string {
	var text strings.Builder
	for _, block := range tapeMessage(body, protocol, stream) {
		switch protocol {
		case e2eResponses:
			for _, part := range tapeList(block["content"]) {
				if part["type"] == "output_text" {
					fmt.Fprint(&text, part["text"])
				}
			}
		case e2eMessages:
			if block["type"] == "text" {
				fmt.Fprint(&text, block["text"])
			}
		default:
			if content, ok := block["content"].(string); ok {
				text.WriteString(content)
			}
		}
	}
	return text.String()
}

// tapeTurn returns what a client adds to its history after an answer. Parameters: r runs
// the case, protocol and stream describe body. Returns: the model's turn and the results of
// its tool calls.
func tapeTurn(r *tapeRun, protocol string, stream bool, body string) (history, results []any) {
	const weather = `{"celsius":21,"sky":"clear"}`
	message := tapeMessage(body, protocol, stream)
	var toolResults []any
	for _, block := range message {
		switch protocol {
		case e2eResponses:
			history = append(history, block)
			if block["type"] == "function_call" {
				results = append(results, map[string]any{"type": "function_call_output", "call_id": block["call_id"], "output": weather})
			}
		case e2eMessages:
			if block["type"] == "tool_use" {
				toolResults = append(toolResults, map[string]any{"type": "tool_result", "tool_use_id": block["id"], "content": weather})
			}
		default:
			history = append(history, block)
			for _, call := range tapeList(block["tool_calls"]) {
				results = append(results, map[string]any{"role": "tool", "tool_call_id": call["id"], "content": weather})
			}
		}
	}
	if protocol == e2eMessages && len(toolResults) > 0 {
		return []any{map[string]any{"role": "assistant", "content": message}}, []any{map[string]any{"role": "user", "content": toolResults}}
	}
	return history, results
}

// tapeList returns the objects of a JSON array. Parameters: value is any decoded value.
func tapeList(value any) []map[string]any {
	items, _ := value.([]any)
	var out []map[string]any
	for _, item := range items {
		if object, ok := item.(map[string]any); ok {
			out = append(out, object)
		}
	}
	return out
}

// tapeMessage assembles an answer as the SDK of its protocol does. Parameters: body is the
// answer, protocol and stream describe it. Returns: the output items of a response, the
// content blocks of a Claude message, or the one message of a chat completion.
func tapeMessage(body, protocol string, stream bool) []map[string]any {
	if !stream {
		var root map[string]any
		_ = json.Unmarshal([]byte(body), &root)
		switch protocol {
		case e2eResponses:
			return tapeList(root["output"])
		case e2eMessages:
			return tapeList(root["content"])
		}
		for _, choice := range tapeList(root["choices"]) {
			message, _ := choice["message"].(map[string]any)
			return []map[string]any{message}
		}
		return nil
	}
	var blocks []map[string]any
	partial := map[int]string{}
	for _, event := range tapeEvents(body) {
		switch event["type"] {
		case "response.completed":
			response, _ := event["response"].(map[string]any)
			return tapeList(response["output"])
		case "content_block_start":
			block, _ := event["content_block"].(map[string]any)
			blocks = append(blocks, block)
		case "content_block_delta":
			delta, _ := event["delta"].(map[string]any)
			block := blocks[len(blocks)-1]
			for name, value := range delta {
				if text, ok := value.(string); ok && name == "partial_json" {
					partial[len(blocks)-1] += text
				} else if ok && name != "type" {
					before, _ := block[name].(string)
					block[name] = before + text
				}
			}
		}
		for _, choice := range tapeList(event["choices"]) {
			if len(blocks) == 0 {
				blocks = append(blocks, map[string]any{})
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				tapeMerge(blocks[0], delta)
			}
		}
	}
	for i, text := range partial {
		var input any
		if json.Unmarshal([]byte(text), &input) == nil {
			blocks[i]["input"] = input
		}
	}
	return blocks
}

// tapeMerge adds a streamed delta to a chat message. Parameters: message is the message so
// far and delta its next part. Text is appended, except names that a provider repeats, and
// list items are merged by their index.
func tapeMerge(message, delta map[string]any) {
	for name, value := range delta {
		switch value := value.(type) {
		case string:
			before, _ := message[name].(string)
			if name == "role" || name == "id" || name == "type" || name == "name" {
				if value != "" {
					message[name] = value
				}
				continue
			}
			message[name] = before + value
		case []any:
			have, _ := message[name].([]any)
			for _, item := range tapeList(value) {
				index, indexed := item["index"].(float64)
				if indexed && int(index) < len(have) {
					tapeMerge(have[int(index)].(map[string]any), item)
					continue
				}
				have = append(have, item)
			}
			message[name] = have
		case map[string]any:
			have, ok := message[name].(map[string]any)
			if !ok {
				have = map[string]any{}
				message[name] = have
			}
			tapeMerge(have, value)
		case nil:
			if _, ok := message[name]; !ok {
				message[name] = nil
			}
		default:
			message[name] = value
		}
	}
}
