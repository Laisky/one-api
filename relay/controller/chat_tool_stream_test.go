package controller

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Output items of the converted answers in this file.
const (
	streamedWeatherCall = `{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Zürich\",\"unit\":\"c\"}"}`
	streamedTimeCall    = `{"id":"fc_2","type":"function_call","status":"completed","call_id":"call_2","name":"get_time","arguments":"{\"zone\":\"Europe/Zurich\"}"}`
	streamedPingCall    = `{"id":"fc_3","type":"function_call","status":"completed","call_id":"call_3","name":"ping","arguments":"{}"}`
	streamedBareCall    = `{"id":"fc_4","type":"function_call","status":"completed","call_id":"call_4","name":"bare","arguments":""}`
	streamedPatchCall   = `{"id":"ctc_1","type":"custom_tool_call","status":"completed","call_id":"call_p","name":"apply_patch","input":"*** Begin Patch\n+say \"hi\" {\n*** End Patch"}`
	streamedEmptyPatch  = `{"id":"ctc_2","type":"custom_tool_call","status":"completed","call_id":"call_e","name":"apply_patch","input":""}`
	streamedReasoning   = `{"id":"rs_1","type":"reasoning","status":"completed","summary":[{"type":"summary_text","text":"Look up the weather."}]}`
	streamedMessage     = `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"One moment, please."}]}`
	streamedCutCall     = `{"id":"fc_5","type":"function_call","status":"incomplete","call_id":"call_5","name":"get_weather","arguments":"{\"city\":\"Zü"}`
	streamedCutMessage  = `{"id":"msg_2","type":"message","role":"assistant","status":"incomplete","content":[{"type":"output_text","text":"One mom"}]}`
	streamedRefusal     = `{"id":"msg_3","type":"message","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":"I cannot help with that."}]}`
	streamedTextRefusal = `{"id":"msg_4","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Well, no: "},{"type":"refusal","refusal":"I cannot help."}]}`
	streamedCutRefusal  = `{"id":"msg_5","type":"message","role":"assistant","status":"incomplete","content":[{"type":"refusal","refusal":"I cannot"}]}`
	streamedRawThought  = `{"id":"rs_2","type":"reasoning","status":"completed","summary":[],"content":[{"type":"reasoning_text","text":"The user wants a poem."}]}`
	streamedMCPTools    = `{"id":"mcpl_1","type":"mcp_list_tools","server_label":"docs","tools":[{"name":"search","input_schema":{"type":"object"}}]}`
	streamedMCPCall     = `{"id":"mcp_1","type":"mcp_call","status":"completed","server_label":"docs","name":"search","arguments":"{\"q\":\"go\"}","output":"Three results."}`
	streamedMCPFailure  = `{"id":"mcp_2","type":"mcp_call","status":"failed","server_label":"docs","name":"read","arguments":"{}","error":"no such page"}`
	streamedMCPApproval = `{"id":"mcpr_1","type":"mcp_approval_request","server_label":"docs","name":"drop","arguments":"{}"}`
)

// streamedItem is one output item of a test answer with its text cut into deltas.
type streamedItem struct {
	raw    map[string]any
	index  int
	deltas []string // complete delta events
	done   []string // events between the last delta and output_item.done
}

// newStreamedItem renders the events of one output item. Parameters: t fails on an
// invalid item, index is its position and item its JSON. Returns: the item.
func newStreamedItem(t *testing.T, index int, item string) streamedItem {
	t.Helper()
	streamed := streamedItem{index: index}
	require.NoError(t, json.Unmarshal([]byte(item), &streamed.raw))
	event := func(kind string, fields map[string]any) string {
		payload := map[string]any{"type": kind, "output_index": index, "item_id": streamed.raw["id"]}
		maps.Copy(payload, fields)
		encoded, err := json.Marshal(payload)
		require.NoError(t, err)
		return string(encoded)
	}
	add := func(kind, field, text string, position map[string]any) {
		for word, part := range strings.Split(text, " ") {
			if word > 0 {
				part = " " + part
			}
			delta := map[string]any{"delta": part}
			maps.Copy(delta, position)
			streamed.deltas = append(streamed.deltas, event(kind+".delta", delta))
		}
		done := map[string]any{field: text}
		maps.Copy(done, position)
		streamed.done = append(streamed.done, event(kind+".done", done))
	}
	text := func(field string) string {
		value, _ := streamed.raw[field].(string)
		return value
	}
	// addParts streams the text parts of an item. Parameters: field holds the parts,
	// index names their position and closed, unless empty, the event after each part.
	addParts := func(field, index, closed string) {
		parts, _ := streamed.raw[field].([]any)
		for position, raw := range parts {
			part := raw.(map[string]any)
			at := map[string]any{index: position}
			switch part["type"] {
			case "summary_text":
				add("response.reasoning_summary_text", "text", part["text"].(string), at)
			case "reasoning_text":
				add("response.reasoning_text", "text", part["text"].(string), at)
			case "refusal":
				add("response.refusal", "refusal", part["refusal"].(string), at)
			default:
				add("response.output_text", "text", part["text"].(string), at)
			}
			if closed != "" {
				streamed.done = append(streamed.done, event(closed, map[string]any{index: position, "part": part}))
			}
		}
	}
	switch streamed.raw["type"] {
	case "function_call":
		add("response.function_call_arguments", "arguments", text("arguments"), nil)
	case "custom_tool_call":
		add("response.custom_tool_call_input", "input", text("input"), nil)
	case "reasoning":
		addParts("summary", "summary_index", "response.reasoning_summary_part.done")
		addParts("content", "content_index", "")
	case "message":
		addParts("content", "content_index", "response.content_part.done")
	case "mcp_call":
		add("response.mcp_call_arguments", "arguments", text("arguments"), nil)
		streamed.done = append(streamed.done, event("response.mcp_call.completed", nil))
	case "mcp_list_tools":
		streamed.done = append(streamed.done, event("response.mcp_list_tools.completed", nil))
	}
	return streamed
}

// envelope renders an output_item event. Parameters: kind is added or done and
// change edits the item it carries. Returns: the event.
func (s streamedItem) envelope(t *testing.T, kind string, change func(item map[string]any)) string {
	t.Helper()
	item := maps.Clone(s.raw)
	if change != nil {
		change(item)
	}
	encoded, err := json.Marshal(map[string]any{"type": "response.output_item." + kind, "output_index": s.index, "item": item})
	require.NoError(t, err)
	return string(encoded)
}

// started clears what an item does not have yet when it is added.
func started(item map[string]any) {
	item["status"] = "in_progress"
	for _, field := range []string{"arguments", "input"} {
		if _, ok := item[field]; ok {
			item[field] = ""
		}
	}
	for _, field := range []string{"summary", "content", "tools"} {
		if _, ok := item[field]; ok {
			item[field] = []any{}
		}
	}
	delete(item, "output")
	delete(item, "error")
}

// streamedStyles are the ways providers and proxies stream the same answer.
var streamedStyles = map[string]func(t *testing.T, items []streamedItem) []string{
	"as_documented": func(t *testing.T, items []streamedItem) (events []string) {
		for _, item := range items {
			events = append(append(append(append(events, item.envelope(t, "added", started)), item.deltas...), item.done...), item.envelope(t, "done", nil))
		}
		return events
	},
	"interleaved": func(t *testing.T, items []streamedItem) (events []string) {
		longest := 0
		for _, item := range items {
			events = append(events, item.envelope(t, "added", started))
			longest = max(longest, len(item.deltas))
		}
		for position := range longest {
			for _, item := range items {
				if position < len(item.deltas) {
					events = append(events, item.deltas[position])
				}
			}
		}
		for _, item := range items {
			events = append(append(events, item.done...), item.envelope(t, "done", nil))
		}
		return events
	},
	"text_only_in_item_done": func(t *testing.T, items []streamedItem) (events []string) {
		for _, item := range items {
			events = append(events, item.envelope(t, "added", started), item.envelope(t, "done", nil))
		}
		return events
	},
	"text_only_in_text_done": func(t *testing.T, items []streamedItem) (events []string) {
		for _, item := range items {
			events = append(append(events, item.envelope(t, "added", started)), item.done...)
		}
		return events
	},
	"text_complete_when_added": func(t *testing.T, items []streamedItem) (events []string) {
		for _, item := range items {
			events = append(events, item.envelope(t, "added", nil), item.envelope(t, "done", nil), item.envelope(t, "done", nil))
		}
		return events
	},
	"only_completed": func(*testing.T, []streamedItem) []string { return nil },
	"call_id_only_in_item_done": func(t *testing.T, items []streamedItem) (events []string) {
		for _, item := range items {
			events = append(append(append(events, item.envelope(t, "added", func(item map[string]any) {
				started(item)
				delete(item, "call_id")
			})), item.deltas...), item.envelope(t, "done", nil))
		}
		return events
	},
	"item_ids_change": func(t *testing.T, items []streamedItem) (events []string) {
		for _, item := range items {
			events = append(events, item.envelope(t, "added", func(raw map[string]any) {
				started(raw)
				raw["id"] = "other_" + raw["id"].(string)
			}))
			events = append(append(append(events, item.deltas...), item.done...), item.envelope(t, "done", nil))
		}
		return events
	},
}

// accumulateSDKDelta merges one stream delta the way openai-python's
// accumulate_delta does (src/openai/lib/streaming/_deltas.py): strings and numbers
// add up, index and type are replaced, and list entries merge by index, where an
// index past the end is inserted at the end. Parameters: t fails where the SDK
// raises, and acc is changed by delta. Returns: acc.
func accumulateSDKDelta(t *testing.T, acc, delta map[string]any) map[string]any {
	t.Helper()
	for key, value := range delta {
		entries, isList := value.([]any)
		if acc[key] == nil {
			if !isList {
				acc[key] = value
				continue
			}
			acc[key] = []any{}
		}
		if key == "index" || key == "type" {
			acc[key] = value
			continue
		}
		switch current := acc[key].(type) {
		case string:
			text, ok := value.(string)
			require.True(t, ok, "field %q changes its type", key)
			acc[key] = current + text
		case float64:
			number, ok := value.(float64)
			require.True(t, ok, "field %q changes its type", key)
			acc[key] = current + number
		case map[string]any:
			fields, ok := value.(map[string]any)
			require.True(t, ok, "field %q changes its type", key)
			acc[key] = accumulateSDKDelta(t, current, fields)
		case []any:
			require.True(t, isList, "field %q changes its type", key)
			for _, raw := range entries {
				entry, ok := raw.(map[string]any)
				require.True(t, ok, "a list delta entry must be an object")
				position, ok := entry["index"].(float64)
				require.True(t, ok, "a list delta entry must have an index")
				if index := int(position); index < len(current) {
					current[index] = accumulateSDKDelta(t, current[index].(map[string]any), entry)
				} else {
					current = append(current, entry)
				}
			}
			acc[key] = current
		}
	}
	return acc
}

// assembledAnswer is one Chat answer, buffered or assembled from a stream.
type assembledAnswer struct {
	Message map[string]any
	Finish  string
	Usage   map[string]any
}

// assembleSDKStream reads a Chat stream as openai-python does. Parameters: t fails
// on an invalid stream and reply is the body. Returns: the assembled answer, whose
// tool calls keep the positions the SDK gives them.
func assembleSDKStream(t *testing.T, reply string) assembledAnswer {
	t.Helper()
	answer := assembledAnswer{Message: map[string]any{}}
	finished := false
	for line := range strings.SplitSeq(reply, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			require.False(t, finished, "one terminator")
			finished = true
			continue
		}
		require.False(t, finished, "no chunk after the terminator")
		var chunk struct {
			Object  string `json:"object"`
			Choices []struct {
				Delta  map[string]any `json:"delta"`
				Finish string         `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &chunk), data)
		require.Equal(t, "chat.completion.chunk", chunk.Object, data)
		for _, choice := range chunk.Choices {
			require.Empty(t, answer.Finish, "no delta after the finish reason: %s", data)
			answer.Message = accumulateSDKDelta(t, answer.Message, choice.Delta)
			answer.Finish = choice.Finish
		}
		if chunk.Usage != nil {
			require.Nil(t, answer.Usage, "one usage")
			answer.Usage = chunk.Usage
		}
	}
	require.True(t, finished, "the stream must end with [DONE]: %s", reply)
	calls, _ := answer.Message["tool_calls"].([]any)
	for position, call := range calls {
		fields := call.(map[string]any)
		require.EqualValues(t, position, fields["index"], "the SDK appends calls by index: %s", reply)
		delete(fields, "index")
	}
	return answer
}

// readBufferedAnswer decodes a buffered Chat answer. Parameters: t fails on an
// invalid body and reply is the body. Returns: the answer.
func readBufferedAnswer(t *testing.T, reply string) assembledAnswer {
	t.Helper()
	var body struct {
		Choices []struct {
			Message map[string]any `json:"message"`
			Finish  string         `json:"finish_reason"`
		} `json:"choices"`
		Usage map[string]any `json:"usage"`
	}
	require.NoError(t, json.Unmarshal([]byte(reply), &body), reply)
	require.Len(t, body.Choices, 1)
	return assembledAnswer{Message: body.Choices[0].Message, Finish: body.Choices[0].Finish, Usage: body.Usage}
}

// requireValidCalls checks the tool calls of an answer against the output items of
// the provider. Parameters: t fails on a difference, message is the Chat message,
// and items are the provider's items. Returns: nothing.
func requireValidCalls(t *testing.T, message map[string]any, items []streamedItem) {
	t.Helper()
	want := []any{}
	for _, item := range items {
		switch item.raw["type"] {
		case "function_call":
			arguments := item.raw["arguments"].(string)
			if item.raw["status"] == "completed" && arguments != "" {
				require.True(t, json.Valid([]byte(arguments)))
			}
			want = append(want, map[string]any{"id": item.raw["call_id"], "type": "function",
				"function": map[string]any{"name": item.raw["name"], "arguments": arguments}})
		case "custom_tool_call":
			want = append(want, map[string]any{"id": item.raw["call_id"], "type": "custom",
				"custom": map[string]any{"name": item.raw["name"], "input": item.raw["input"]}})
		}
	}
	got, _ := message["tool_calls"].([]any)
	if len(want) == 0 {
		require.Empty(t, got)
		return
	}
	require.Equal(t, want, got)
}

// TestStreamedChatAnswerMatchesBuffered proves that a Chat client gets the same
// answer from a Responses upstream whether it streams or not: the official SDK
// assembles the same text, refusal, tool calls, finish reason and usage from the
// chunks, no matter which events carry them, and pays the same.
func TestStreamedChatAnswerMatchesBuffered(t *testing.T) {
	const tools = `[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{}}}},{"type":"custom","custom":{"name":"apply_patch"}}]`
	cut := func(reason string) string {
		return fmt.Sprintf(`,"incomplete_details":{"reason":%q}`, reason)
	}
	for name, tc := range map[string]struct {
		items   []string
		reason  string // of an incomplete response
		finish  string
		content string // the text of the answer, checked when it is set
		thought string // the reasoning, checked when it is set
		refusal string
		// ordered marks items the provider cannot generate at the same time.
		ordered bool
	}{
		"refusal":              {items: []string{streamedRefusal}, finish: "stop", refusal: "I cannot help with that."},
		"refusal_after_text":   {items: []string{streamedReasoning, streamedTextRefusal}, finish: "stop", content: "Well, no: ", refusal: "I cannot help."},
		"refusal_and_call":     {items: []string{streamedRefusal, streamedWeatherCall}, finish: "tool_calls", refusal: "I cannot help with that."},
		"cut_refusal":          {items: []string{streamedCutRefusal}, reason: "max_output_tokens", finish: "length", refusal: "I cannot"},
		"raw_reasoning":        {items: []string{streamedRawThought, streamedMessage}, finish: "stop", content: "One moment, please.", thought: "The user wants a poem."},
		"mcp_result":           {items: []string{streamedMCPTools, streamedMCPCall, streamedMessage}, finish: "stop", ordered: true, content: "\nMCP Server 'docs' tools imported: 1 tools available\nMCP Tool 'search' result: Three results.One moment, please."},
		"mcp_after_text":       {items: []string{streamedMessage, streamedMCPCall, streamedMCPFailure, streamedCutMessage}, finish: "stop", ordered: true, content: "One moment, please.\nMCP Tool 'search' result: Three results.\nMCP Tool 'read' error: no such pageOne mom"},
		"mcp_approval":         {items: []string{streamedMessage, streamedMCPApproval}, finish: "stop", ordered: true, content: "One moment, please.\nMCP Approval Required: Server 'docs' requests approval to call 'drop'"},
		"one_function":         {items: []string{streamedWeatherCall}, finish: "tool_calls"},
		"one_custom":           {items: []string{streamedPatchCall}, finish: "tool_calls"},
		"parallel_functions":   {items: []string{streamedWeatherCall, streamedTimeCall}, finish: "tool_calls"},
		"parallel_mixed":       {items: []string{streamedWeatherCall, streamedPatchCall, streamedTimeCall}, finish: "tool_calls"},
		"reasoning_first":      {items: []string{streamedReasoning, streamedWeatherCall}, finish: "tool_calls"},
		"message_first":        {items: []string{streamedMessage, streamedPatchCall}, finish: "tool_calls"},
		"everything_first":     {items: []string{streamedReasoning, streamedMessage, streamedTimeCall, streamedPatchCall}, finish: "tool_calls"},
		"no_arguments":         {items: []string{streamedPingCall, streamedBareCall, streamedEmptyPatch}, finish: "tool_calls"},
		"no_call":              {items: []string{streamedReasoning, streamedMessage}, finish: "stop"},
		"cut_message":          {items: []string{streamedCutMessage}, reason: "max_output_tokens", finish: "length"},
		"filtered_message":     {items: []string{streamedCutMessage}, reason: "content_filter", finish: "content_filter"},
		"cut_call":             {items: []string{streamedWeatherCall, streamedCutCall}, reason: "max_output_tokens", finish: "length"},
		"call_before_the_cut":  {items: []string{streamedWeatherCall, streamedCutMessage}, reason: "max_output_tokens", finish: "tool_calls"},
		"nothing_before_limit": {items: nil, reason: "max_output_tokens", finish: "length"},
	} {
		items := make([]streamedItem, 0, len(tc.items))
		for index, item := range tc.items {
			items = append(items, newStreamedItem(t, index, item))
		}
		response, terminal := hostedCompleted("resp_stream", strings.Join(tc.items, ","), ""), "response.completed"
		if tc.reason != "" {
			response = strings.Replace(hostedCompleted("resp_stream", strings.Join(tc.items, ","), cut(tc.reason)), `"status":"completed"`, `"status":"incomplete"`, 1)
			terminal = "response.incomplete"
		}
		var buffered assembledAnswer
		t.Run(name+"/buffered", func(t *testing.T) {
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Body: hostedHTTPBody("/v1/chat/completions", tools, false), Response: response})
			require.Nil(t, run.Err)
			require.Equal(t, hostedTokenCost, run.Charge)
			buffered = readBufferedAnswer(t, run.Reply)
			requireValidCalls(t, buffered.Message, items)
			if tc.content != "" {
				require.Equal(t, tc.content, buffered.Message["content"])
			}
			if tc.thought != "" {
				require.Equal(t, tc.thought, buffered.Message["reasoning"])
			}
			refusal, _ := buffered.Message["refusal"].(string)
			require.Equal(t, tc.refusal, refusal, run.Reply)
			require.Equal(t, tc.finish, buffered.Finish)
		})
		for style, render := range streamedStyles {
			if style == "interleaved" && tc.ordered {
				continue
			}
			t.Run(name+"/"+style, func(t *testing.T) {
				events := []string{`{"type":"response.created","response":{"id":"resp_stream","object":"response","status":"in_progress","output":[]}}`}
				events = append(events, render(t, items)...)
				events = append(events, fmt.Sprintf(`{"type":%q,"response":%s}`, terminal, response))
				run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Body: hostedHTTPBody("/v1/chat/completions", tools, true),
					Stream: true, Events: events})
				require.Nil(t, run.Err)
				require.Equal(t, hostedTokenCost, run.Charge)
				streamed := assembleSDKStream(t, run.Reply)
				requireValidCalls(t, streamed.Message, items)
				for _, field := range []string{"role", "content", "reasoning", "refusal"} {
					want, _ := buffered.Message[field].(string)
					got, _ := streamed.Message[field].(string)
					require.Equal(t, want, got, "%s: %s", field, run.Reply)
				}
				refusal, _ := streamed.Message["refusal"].(string)
				require.Equal(t, tc.refusal, refusal, run.Reply)
				require.Equal(t, buffered.Finish, streamed.Finish, run.Reply)
				require.Equal(t, buffered.Usage, streamed.Usage)
			})
		}
	}
}
