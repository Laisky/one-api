package gemini

import (
	"encoding/json"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveClientFrame is one validated client operation after the setup.
type liveClientFrame struct {
	// data is what the provider receives: the caller's bytes, unless a field name had to
	// be spelled differently.
	data []byte
	// work reports input that a turn must pay for.
	work bool
	// tools replaces the declared tools of the session; nil keeps them.
	tools json.RawMessage
}

// prepareLiveClientFrame accepts exactly one native client operation. Parameters: data is
// the caller's frame. Returns: the operation, or a refusal that names the field on setup
// mutation, server-shaped usage, or an invalid envelope.
func prepareLiveClientFrame(data []byte) (*liveClientFrame, error) {
	if err := realtime.ValidateGeminiJSON(data); err != nil {
		return nil, refuseLive("", "malformed or ambiguous JSON")
	}
	normalized, err := liveClientMessage.normalize("", data)
	if err != nil {
		return nil, err
	}
	var root map[string]map[string]json.RawMessage
	if json.Unmarshal(normalized, &root) != nil || len(root) != 1 {
		return nil, refuseLive("", "expected one Live client operation")
	}
	frame := &liveClientFrame{data: normalized}
	for kind, value := range root {
		if value == nil {
			return nil, refuseLive(kind, "must be an object")
		}
		switch kind {
		case "realtimeInput":
			frame.work = value["audio"] != nil || value["video"] != nil || value["text"] != nil || value["mediaChunks"] != nil
		case "clientContent":
			frame.work = value["turns"] != nil
		case "toolResponse":
			if value["functionResponses"] == nil {
				return nil, refuseLive("toolResponse.functionResponses", "is missing")
			}
			frame.work = true
		case "contextUpdate":
			if err := frame.readUpdate(value); err != nil {
				return nil, err
			}
		}
	}
	return frame, nil
}

// readUpdate takes the tools of a contextUpdate. Parameters: value holds its fields.
// Returns: a refusal for a malformed list. The update itself starts no turn; it joins
// the context of the next one.
func (f *liveClientFrame) readUpdate(value map[string]json.RawMessage) error {
	raw := value["tools"]
	if raw == nil || string(raw) == "null" {
		return nil
	}
	var wrapper struct {
		Tools json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(raw, &wrapper) != nil {
		return refuseLive("contextUpdate.tools", "must be an object")
	}
	f.tools = json.RawMessage(`[]`) // A wrapper without a list removes all tools.
	if len(wrapper.Tools) > 0 && string(wrapper.Tools) != "null" {
		f.tools = wrapper.Tools
	}
	return nil
}

// replaceTools writes the validated tools of a contextUpdate back into its frame.
// Parameters: tools are the validated declarations. Returns: an encoding error.
func (f *liveClientFrame) replaceTools(tools json.RawMessage) error {
	var root map[string]map[string]json.RawMessage
	if err := json.Unmarshal(f.data, &root); err != nil {
		return refuseLive("contextUpdate", "must be an object")
	}
	wrapper, err := json.Marshal(map[string]json.RawMessage{"tools": tools})
	if err != nil {
		return refuseLive("contextUpdate.tools", "cannot be encoded")
	}
	root["contextUpdate"]["tools"] = wrapper
	data, err := json.Marshal(root)
	if err != nil {
		return refuseLive("contextUpdate", "cannot be encoded")
	}
	f.data = data
	return nil
}
