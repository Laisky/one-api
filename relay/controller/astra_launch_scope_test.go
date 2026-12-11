package controller

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestAstra63LaunchScope checks the normalized, pre-dispatch HTTP request with
// the exact documented Responses shapes and a mapped client alias.
func TestAstra63LaunchScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, fields, refused string }{
		{"text", `"input":"Describe this image."`, ""},
		{"image", `"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/photo.png"}]}]`, ""},
		{"inline audio", `"input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/mpeg;base64,AAAA"}]}]`, "input_audio"},
		{"file audio", `"input":[{"type":"message","role":"user","content":[{"type":"input_audio","file_id":"file-a1"}]}]`, "input_audio"},
		{"audio tool output", `"input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_audio","file_id":"file-a1"}]}]`, "input_audio"},
		{"persistent", `"input":"hello","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}`, "experimental reasoning"},
		{"pro", `"input":"hello","reasoning":{"mode":"pro"}`, "reasoning.mode"},
		{"standard effort", `"input":"hello","reasoning":{"effort":"high"}`, ""},
		{"video", `"input":"hello","tools":[{"type":"video_read"}]`, "video_read"},
		{"standard controlled background", `"input":"hello","background":true`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"model":"client-alias",` + tc.fields + `}`)
			var req openai.ResponseAPIRequest
			require.NoError(t, json.Unmarshal(raw, &req))
			req.Model = "gpt-6.3-astra"
			wire, _, _, err := normalizeResponseAPIRawBody(raw, &req, channeltype.OpenAI)
			if tc.refused != "" {
				require.ErrorContains(t, err, tc.refused)
				require.Nil(t, wire)
				return
			}
			require.NoError(t, err)
			var root map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(wire, &root))
			require.JSONEq(t, `"gpt-6.3-astra"`, string(root["model"]))
			require.JSONEq(t, `"default"`, string(root["service_tier"]))
			require.NotContains(t, root, "background")
		})
	}
}
