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

// buildModelSwitchErrorEvent returns a JSON `error` event payload describing a
// rejected model-switch attempt. The shape matches OpenAI's WS error event so
// downstream clients can surface it without custom parsing.
func buildModelSwitchErrorEvent(message string) []byte {
	body, err := json.Marshal(wsErrorEvent{
		Type: "error",
		Error: wsErrorEventBody{
			Type:    "invalid_request_error",
			Code:    "model_switch_denied",
			Message: message,
		},
	})
	if err != nil {
		// Should never happen for a static struct; fall back to a minimal payload.
		return []byte(`{"type":"error","error":{"type":"invalid_request_error","code":"model_switch_denied","message":"model_switch_denied"}}`)
	}
	return body
}

// enforceResponseCreateModel inspects one client-to-upstream WebSocket frame
// for the `/v1/responses` API. When the frame is a `response.create` event,
// the function enforces strict model pinning against the handshake-bound
// `boundOriginModel` (user-facing name) and `boundActualModel` (upstream name
// after model mapping).
//
// Rules:
//   - non-`response.create` frames are returned unchanged
//   - frames with no `model` field have `boundActualModel` injected
//   - frames whose `model` equals `boundActualModel` are forwarded as-is
//   - frames whose `model` equals `boundOriginModel` (when origin differs from
//     actual due to model mapping) are rewritten to `boundActualModel`
//   - frames whose `model` differs from both bound names return ErrModelSwitchDenied
//     so the caller can emit an error event and close the connection
//   - frames naming `type` or `model` more than once or in non-canonical case
//     return ErrModelSwitchDenied: the decoded map keeps only the last exact key,
//     so validating it and forwarding the raw bytes would let a provider that
//     reads another copy act on an unchecked model
//
// Parameters:
//   - frame: raw text frame bytes received from the client.
//   - boundOriginModel: user-facing model name pinned at WS handshake; may be empty.
//   - boundActualModel: upstream model name pinned at WS handshake; must be non-empty
//     when callers enable enforcement.
//
// Returns:
//   - rewritten frame bytes to forward to upstream (may equal the input).
//   - error: ErrModelSwitchDenied (wrapped) on model mismatch; nil otherwise.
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
	if rawModel, exists := raw["model"]; exists {
		if err := json.Unmarshal(rawModel, &clientModel); err != nil {
			// Preserve the existing non-string-model behavior: normalize it to
			// the handshake-bound model just like an absent or empty model.
			clientModel = ""
		}
	}

	switch {
	case clientModel == boundActualModel:
		return frame, nil
	case clientModel == "" || (boundOriginModel != "" && clientModel == boundOriginModel):
		// Empty models and user-facing aliases use the bound upstream model.
	default:
		return frame, errors.Wrapf(ErrModelSwitchDenied,
			"client model %q does not match handshake-bound model %q",
			clientModel, boundActualModel)
	}

	encodedModel, err := json.Marshal(boundActualModel)
	if err != nil {
		return nil, errors.Wrap(err, "marshal bound response model")
	}
	raw["model"] = encodedModel
	out, err := json.Marshal(raw)
	if err != nil {
		return nil, errors.Wrap(err, "marshal response.create with rewritten model")
	}
	return out, nil
}
