package controller

import (
	"bytes"
	"encoding/json"
	"maps"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// maxClaudeMCPLoopBody bounds the requests and answers of a native loop, whose raw bytes
// the gateway retains.
const maxClaudeMCPLoopBody = 32 << 20

// claudeNativeLoopWire renders the rounds of a native loop from the client's own bytes, so
// Claude sees every member, number and cache breakpoint as the client wrote it. The typed
// request only tells what the gateway changed since the loop started.
type claudeNativeLoopWire struct {
	root  map[string]json.RawMessage // the client's request
	typed map[string]json.RawMessage // typed view of root without messages and tools
	tools []claudeWireTool           // declared tools; discovered ones follow them
	turns int                        // messages of the client's request in the typed view
}

// claudeWireTool is a declared tool as the provider receives it and its typed view.
type claudeWireTool struct {
	raw, typed json.RawMessage
}

// newClaudeNativeLoopWire returns the wire of a loop that starts with request. Parameters:
// c holds the client's body and registry marks by index the tools of request that the
// gateway runs, which are declared as functions. Such a function keeps the cache
// breakpoint of the client's tool. Returns: an error for a body that is too large or does
// not match request.
func newClaudeNativeLoopWire(c *gin.Context, request *ClaudeMessagesRequest, registry *mcpToolRegistry) (*claudeNativeLoopWire, error) {
	raw, err := common.GetRequestBody(c)
	if err != nil {
		return nil, errors.Wrap(err, "read native Claude MCP body")
	}
	if len(raw) > maxClaudeMCPLoopBody {
		return nil, errors.New("native Claude MCP body exceeds 32 MiB limit")
	}
	// The gateway may have folded messages into the typed view. The client's own bytes
	// stand for all of them, because the loop only appends turns.
	wire := &claudeNativeLoopWire{turns: len(request.Messages)}
	if err := json.Unmarshal(raw, &wire.root); err != nil {
		return nil, errors.Wrap(err, "decode native Claude MCP body")
	}
	var original ClaudeMessagesRequest
	if err := json.Unmarshal(raw, &original); err != nil {
		return nil, errors.Wrap(err, "decode native Claude MCP snapshot")
	}
	tools, err := decodeRawJSONArray(wire.root["tools"])
	if err != nil {
		return nil, errors.Wrap(err, "decode original Claude MCP tools")
	}
	for index := range registry.toolNameByIndex {
		if index >= len(tools) || index >= len(original.Tools) || index >= len(request.Tools) {
			return nil, errors.Errorf("MCP tool %d is not declared by the request", index)
		}
		original.Tools[index] = request.Tools[index]
		if tools[index], err = servedClaudeTool(tools[index], request.Tools[index]); err != nil {
			return nil, errors.Wrapf(err, "declare Claude MCP tool %d", index)
		}
	}
	for index := range min(len(tools), len(original.Tools)) {
		typed, err := json.Marshal(original.Tools[index])
		if err != nil {
			return nil, errors.Wrap(err, "encode Claude MCP tool snapshot")
		}
		wire.tools = append(wire.tools, claudeWireTool{raw: tools[index], typed: typed})
	}
	wire.typed, err = claudeRootFields(&original)
	return wire, err
}

// decodeRawJSONArray splits a JSON array into its raw elements. raw may be empty or null.
func decodeRawJSONArray(raw json.RawMessage) ([]json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var items []json.RawMessage
	return items, errors.WithStack(json.Unmarshal(raw, &items))
}

// servedClaudeTool returns the raw declaration of function, which replaces the client's
// tool declared and keeps its cache breakpoint.
func servedClaudeTool(declared json.RawMessage, function relaymodel.ClaudeTool) (json.RawMessage, error) {
	var client, fields map[string]json.RawMessage
	if err := json.Unmarshal(declared, &client); err != nil {
		return nil, errors.Wrap(err, "decode Claude MCP tool")
	}
	encoded, err := json.Marshal(function)
	if err == nil {
		err = json.Unmarshal(encoded, &fields)
	}
	if err != nil {
		return nil, errors.Wrap(err, "encode Claude MCP function")
	}
	if control, ok := client["cache_control"]; ok {
		fields["cache_control"] = control
	}
	return encodeClaudeRawJSONObject(fields)
}

// claudeRootFields returns the encoded members of request apart from its messages and
// tools, which the loop renders one by one.
func claudeRootFields(request *ClaudeMessagesRequest) (map[string]json.RawMessage, error) {
	root := *request
	root.Messages, root.Tools = nil, nil
	encoded, err := json.Marshal(&root)
	if err != nil {
		return nil, errors.Wrap(err, "encode native Claude MCP turn")
	}
	var fields map[string]json.RawMessage
	return fields, errors.Wrap(json.Unmarshal(encoded, &fields), "decode native Claude MCP turn")
}

// prepare returns the bytes of the next round, to quote and to send. Parameter request is
// the typed request with the changes and turns that the loop has made so far.
func (w *claudeNativeLoopWire) prepare(request *ClaudeMessagesRequest) ([]byte, error) {
	current, err := claudeRootFields(request)
	if err != nil {
		return nil, err
	}
	fields := mergeClaudeLoopFields(w.root, w.typed, current)
	if fields["messages"], err = w.messages(request.Messages[w.turns:]); err != nil {
		return nil, err
	}
	if fields["tools"], err = w.declarations(request.Tools); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, errors.Wrap(err, "encode lossless native Claude MCP turn")
	}
	// The mapped model, sampling, thinking and extra_body follow the direct route.
	raw, _, err = rewriteAndSanitizeClaudeRequestBody(raw, request)
	if err != nil {
		return nil, errors.Wrap(err, "sanitize native Claude MCP turn")
	}
	if len(raw) > maxClaudeMCPLoopBody {
		return nil, errors.New("native Claude MCP turn exceeds 32 MiB limit")
	}
	return raw, nil
}

// messages returns the client's messages followed by the turns that the loop added.
func (w *claudeNativeLoopWire) messages(added []relaymodel.ClaudeMessage) (json.RawMessage, error) {
	if len(added) == 0 {
		return w.root["messages"], nil
	}
	turns, err := decodeRawJSONArray(w.root["messages"])
	if err != nil {
		return nil, errors.Wrap(err, "decode original Claude MCP messages")
	}
	for _, message := range added {
		encoded, err := json.Marshal(message)
		if err != nil {
			return nil, errors.Wrap(err, "encode Claude MCP message")
		}
		turns = append(turns, encoded)
	}
	return encodeClaudeRawJSONArray(turns), nil
}

// declarations returns the tools of a round. A declared tool that did not change keeps the
// client's bytes, and a changed one its members that the typed view does not know.
func (w *claudeNativeLoopWire) declarations(tools []relaymodel.ClaudeTool) (json.RawMessage, error) {
	declared := make([]json.RawMessage, len(tools))
	for index, tool := range tools {
		typed, err := json.Marshal(tool)
		if err != nil {
			return nil, errors.Wrap(err, "encode Claude MCP tool")
		}
		declared[index] = typed
		if index >= len(w.tools) {
			continue
		}
		before := w.tools[index]
		if declared[index] = before.raw; bytes.Equal(before.typed, typed) {
			continue
		}
		var parts [3]map[string]json.RawMessage
		for part, data := range []json.RawMessage{before.raw, before.typed, typed} {
			if err := json.Unmarshal(data, &parts[part]); err != nil {
				return nil, errors.Wrap(err, "decode Claude MCP field snapshot")
			}
		}
		if declared[index], err = json.Marshal(mergeClaudeLoopFields(parts[0], parts[1], parts[2])); err != nil {
			return nil, errors.Wrap(err, "encode changed Claude MCP object")
		}
	}
	return encodeClaudeRawJSONArray(declared), nil
}

// mergeClaudeLoopFields returns raw with the members that differ between its typed views
// previous and current, so members that the typed view does not know are kept.
func mergeClaudeLoopFields(raw, previous, current map[string]json.RawMessage) map[string]json.RawMessage {
	merged := maps.Clone(raw)
	if merged == nil {
		merged = make(map[string]json.RawMessage, len(current))
	}
	for name := range previous {
		if _, kept := current[name]; !kept {
			delete(merged, name)
		}
	}
	for name, value := range current {
		if before, known := previous[name]; !known || !bytes.Equal(before, value) {
			merged[name] = value
		}
	}
	return merged
}
