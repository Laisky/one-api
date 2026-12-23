package controller

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
)

// The rounds of a gateway tool loop are buffered, because only a finished answer shows
// whether the gateway has to run a tool. A client that asked for a stream still gets one:
// the functions below send the final answer as the events of its format.

// streamChatLoopAnswer sends the final answer of a gateway tool loop as Chat chunks: the
// message of each choice, its finish reason, the usage when the client asked for it, and
// [DONE]. Parameters: c owns the client response and response is the answer, whose usage
// covers every round. Returns: an encoding or delivery error.
func streamChatLoopAnswer(c *gin.Context, response *openai.TextResponse) error {
	common.SetEventStreamHeaders(c)
	send := func(choice openai.ChatCompletionsStreamResponseChoice) error {
		return errors.Wrap(openai_compatible.RenderStreamChunkWithBridge(c, &openai.ChatCompletionsStreamResponse{
			Id: response.Id, Object: "chat.completion.chunk", Created: response.Created, Model: response.Model,
			Choices: []openai.ChatCompletionsStreamResponseChoice{choice}}), "write chat answer chunk")
	}
	for _, choice := range response.Choices {
		delta := choice.Message
		delta.Role = cmp.Or(delta.Role, "assistant")
		delta.ToolCalls = slices.Clone(delta.ToolCalls)
		for position := range delta.ToolCalls {
			delta.ToolCalls[position].Index = &position
		}
		if err := send(openai.ChatCompletionsStreamResponseChoice{Index: choice.Index, Delta: delta}); err != nil {
			return err
		}
		reason := cmp.Or(choice.FinishReason, "stop")
		if err := send(openai.ChatCompletionsStreamResponseChoice{Index: choice.Index, FinishReason: &reason}); err != nil {
			return err
		}
	}
	return errors.Wrap(openai_compatible.FinalizeStreamWithBridgeChecked(c, &response.Usage), "finish chat answer stream")
}

// writeClaudeMessage sends one complete Messages reply to the client. Parameters: c owns
// the client response, body is the message, and stream sends it as the events of a
// Messages stream. Returns: a decoding or delivery error.
func writeClaudeMessage(c *gin.Context, body []byte, stream bool) error {
	if !stream {
		c.Writer.Header().Set("Content-Type", "application/json")
		c.Writer.WriteHeader(http.StatusOK)
		_, err := c.Writer.Write(body)
		return errors.Wrap(err, "write claude response body")
	}
	events, err := claudeMessageEvents(body)
	if err != nil {
		return err
	}
	common.SetEventStreamHeaders(c)
	if _, err := c.Writer.Write(events); err != nil {
		return errors.Wrap(err, "write claude response events")
	}
	c.Writer.Flush()
	return nil
}

// claudeStreamedMembers maps the members of a content block that a stream sends as deltas
// to their delta type, for each block type that has any. Input goes as its JSON text.
var claudeStreamedMembers = map[string][]struct {
	member, delta, field string
	empty                json.RawMessage
}{
	"text":            {{"text", "text_delta", "text", json.RawMessage(`""`)}},
	"thinking":        {{"thinking", "thinking_delta", "thinking", json.RawMessage(`""`)}, {"signature", "signature_delta", "signature", json.RawMessage(`""`)}},
	"tool_use":        {{"input", "input_json_delta", "partial_json", json.RawMessage(`{}`)}},
	"server_tool_use": {{"input", "input_json_delta", "partial_json", json.RawMessage(`{}`)}},
	"mcp_tool_use":    {{"input", "input_json_delta", "partial_json", json.RawMessage(`{}`)}},
}

// claudeMessageEvents renders a complete Messages reply as the events of a stream with
// the same content. Members that the gateway does not know, of the message and of its
// blocks, stay in the event that opens them. Parameters: body is the message. Returns:
// the server-sent events, or an error for a body that is not a message.
func claudeMessageEvents(body []byte) ([]byte, error) {
	var message map[string]json.RawMessage
	if err := json.Unmarshal(body, &message); err != nil {
		return nil, errors.Wrap(err, "decode claude message")
	}
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(message["content"], &blocks); err != nil {
		return nil, errors.Wrap(err, "decode claude message content")
	}
	var events bytes.Buffer
	var failure error
	send := func(name string, members map[string]any) {
		members["type"] = name
		encoder := &bytes.Buffer{}
		writer := json.NewEncoder(encoder)
		writer.SetEscapeHTML(false)
		if err := writer.Encode(members); err != nil && failure == nil {
			failure = errors.Wrapf(err, "encode %s", name)
			return
		}
		fmt.Fprintf(&events, "event: %s\ndata: %s\n", name, encoder) // Encode ended the data line
	}

	// The outcome arrives with message_delta, so the opening message has none yet.
	outcome, end := map[string]any{}, map[string]any{}
	for _, member := range []string{"stop_reason", "stop_sequence", "stop_details", "container"} {
		if value, stated := message[member]; stated {
			outcome[member] = value
			message[member] = json.RawMessage("null")
		} else if member == "stop_reason" || member == "stop_sequence" {
			outcome[member] = nil
		}
	}
	for _, member := range []string{"usage", "context_management"} {
		if value, stated := message[member]; stated {
			end[member] = value
		}
	}
	delete(message, "context_management")
	message["stop_reason"], message["stop_sequence"] = json.RawMessage("null"), json.RawMessage("null")
	message["content"] = json.RawMessage("[]")
	var err error
	if message["usage"], err = claudeOpeningUsage(message["usage"]); err != nil {
		return nil, err
	}
	send("message_start", map[string]any{"message": message})
	for index, block := range blocks {
		if err := streamClaudeBlock(index, block, send); err != nil {
			return nil, err
		}
	}
	end["delta"] = outcome
	send("message_delta", end)
	send("message_stop", map[string]any{})
	return events.Bytes(), failure
}

// claudeOpeningUsage returns the usage of message_start: the input is known by then, and
// no output has been generated. Parameters: raw is the usage of the finished message.
// Returns: the encoded usage, or an error when raw is not an object.
func claudeOpeningUsage(raw json.RawMessage) (json.RawMessage, error) {
	usage := map[string]json.RawMessage{}
	if hasJSONValue(raw) {
		if err := json.Unmarshal(raw, &usage); err != nil {
			return nil, errors.Wrap(err, "decode claude message usage")
		}
	}
	usage["output_tokens"] = json.RawMessage("0")
	opening, err := json.Marshal(usage)
	return opening, errors.Wrap(err, "encode claude opening usage")
}

// streamClaudeBlock sends the events of one content block. Parameters: index is its
// position, block its members, which the function changes, and send adds an event.
// Returns: an error for a block that is not what its type says.
func streamClaudeBlock(index int, block map[string]json.RawMessage, send func(string, map[string]any)) error {
	var kind string
	if err := json.Unmarshal(block["type"], &kind); err != nil {
		return errors.Wrapf(err, "decode the type of claude content block %d", index)
	}
	var deltas []map[string]any
	for _, streamed := range claudeStreamedMembers[kind] {
		value := block[streamed.member]
		block[streamed.member] = streamed.empty
		if !hasJSONValue(value) || bytes.Equal(bytes.TrimSpace(value), streamed.empty) {
			continue
		}
		var text any = value
		if streamed.member == "input" {
			text = string(value)
		}
		deltas = append(deltas, map[string]any{"type": streamed.delta, streamed.field: text})
	}
	if raw := block["citations"]; kind == "text" && hasJSONValue(raw) {
		var citations []json.RawMessage
		if err := json.Unmarshal(raw, &citations); err != nil {
			return errors.Wrapf(err, "decode the citations of claude content block %d", index)
		}
		block["citations"] = json.RawMessage("[]")
		for _, citation := range citations {
			deltas = append(deltas, map[string]any{"type": "citations_delta", "citation": citation})
		}
	}
	send("content_block_start", map[string]any{"index": index, "content_block": block})
	for _, delta := range deltas {
		send("content_block_delta", map[string]any{"index": index, "delta": delta})
	}
	send("content_block_stop", map[string]any{"index": index})
	return nil
}
