package mistral

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// audioChunk is a recording in a message. Mistral defines input_audio as the base64 text
// of the file, whose format it detects, and allows no other field:
// https://docs.mistral.ai/openapi.yaml (AudioChunk) and
// https://github.com/mistralai/client-python (models/audiochunk.py), read 2026-12-22.
type audioChunk struct {
	Type       string `json:"type"`
	InputAudio string `json:"input_audio"`
}

// flattenRecordings replaces every input_audio object of OpenAI's form, which holds the
// recording in data, by Mistral's text form. Parameter wire is the encoded request, whose
// messages are rewritten in place. Returns: an error for messages that cannot be decoded.
// A recording in any other form is forwarded unchanged, so the provider judges it.
func flattenRecordings(wire map[string]json.RawMessage) error {
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(wire["messages"], &messages); err != nil {
		return errors.Wrap(err, "decode Mistral messages with recordings")
	}
	for _, message := range messages {
		content := bytes.TrimSpace(message["content"])
		if len(content) == 0 || content[0] != '[' {
			continue
		}
		var parts []json.RawMessage
		if err := json.Unmarshal(content, &parts); err != nil {
			return errors.Wrap(err, "decode Mistral message parts with recordings")
		}
		for i, part := range parts {
			var recording struct {
				Type       string `json:"type"`
				InputAudio struct {
					Data string `json:"data"`
				} `json:"input_audio"`
			}
			if json.Unmarshal(part, &recording) != nil || recording.Type != model.ContentTypeInputAudio || recording.InputAudio.Data == "" {
				continue
			}
			flat, err := json.Marshal(audioChunk{Type: recording.Type, InputAudio: recording.InputAudio.Data})
			if err != nil {
				return errors.Wrap(err, "encode Mistral recording")
			}
			parts[i] = flat
		}
		encoded, err := json.Marshal(parts)
		if err != nil {
			return errors.Wrap(err, "encode Mistral message parts with recordings")
		}
		message["content"] = encoded
	}
	encoded, err := json.Marshal(messages)
	if err != nil {
		return errors.Wrap(err, "encode Mistral messages with recordings")
	}
	wire["messages"] = encoded
	return nil
}
