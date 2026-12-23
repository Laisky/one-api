package openai

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
)

// ErrModelSwitchDenied is returned when a client WebSocket frame attempts to
// use a model that does not match the model bound at WS handshake. Surfacing
// it as a sentinel lets the proxy distinguish billing-relevant rejections
// from generic I/O errors.
var ErrModelSwitchDenied = errors.New("ws_model_switch_denied")

// modelSwitchDeniedCode is the caller-facing code and close reason of ErrModelSwitchDenied.
const modelSwitchDeniedCode = "model_switch_denied"

// wsErrorEvent is the JSON shape both OpenAI Realtime and Response WS APIs use
// for server-emitted error events. The proxy emits the same shape so that
// existing client SDKs (OpenAI Realtime / Responses) can parse it normally.
type wsErrorEvent struct {
	Type  string           `json:"type"`
	Error wsErrorEventBody `json:"error"`
}

type wsErrorEventBody struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// wsErrorFrame renders an error event of the gateway. Parameters: code and message describe
// the refusal. Returns: the event; texts always encode, so there is no error.
func wsErrorFrame(code, message string) []byte {
	event, _ := json.Marshal(wsErrorEvent{Type: "error", Error: wsErrorEventBody{
		Type: "invalid_request_error", Code: code, Message: message}})
	return event
}

// enforceResponseCreateModel pins the model of a `response.create` frame to the model that
// the WebSocket handshake was authorized for. A missing model and the user-facing alias
// become the upstream name. Every other event passes unchanged.
//
// A frame that names `type` or `model` more than once or in non-canonical case is denied:
// the decoded map keeps only the last exact key, so a provider that reads another copy
// could act on an unchecked model.
//
// Parameters:
//   - frame: raw text frame bytes received from the client.
//   - boundOriginModel: user-facing model name pinned at WS handshake; may be empty.
//   - boundActualModel: upstream model name pinned at WS handshake; empty disables the
//     guard.
//
// Returns:
//   - the frame to forward, which may equal the input.
//   - error: ErrModelSwitchDenied (wrapped) for another or an ambiguous model.
func enforceResponseCreateModel(frame []byte, boundOriginModel, boundActualModel string) ([]byte, error) {
	if len(frame) == 0 || boundActualModel == "" {
		return frame, nil
	}

	// Keep unowned fields raw: decoding schema, argument, or extension numbers
	// through float64 would round them when the bound model is injected.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(frame, &raw); err != nil {
		// Non-JSON or malformed payload; forward unchanged. OpenAI will reject
		// malformed frames on its side and a malformed frame cannot itself
		// switch the model.
		return frame, nil
	}
	if err := validateWSFrameGuardedKeys(frame, "type", "model"); err != nil {
		return frame, errors.Wrapf(ErrModelSwitchDenied, "ambiguous response.create frame: %v", err)
	}

	var eventType string
	if err := json.Unmarshal(raw["type"], &eventType); err != nil || eventType != "response.create" {
		return frame, nil
	}

	var clientModel string
	if err := json.Unmarshal(raw["model"], &clientModel); err != nil {
		// A model that is absent or no string is replaced like an empty one.
		clientModel = ""
	}
	switch clientModel {
	case boundActualModel:
		return frame, nil
	case "", boundOriginModel:
	default:
		return frame, errors.Wrapf(ErrModelSwitchDenied,
			"client model %q does not match handshake-bound model %q",
			clientModel, boundActualModel)
	}
	if err := setLiveMember(raw, "model", boundActualModel); err != nil {
		return nil, err
	}
	out, err := json.Marshal(raw)
	return out, errors.Wrap(err, "marshal response.create with rewritten model")
}
