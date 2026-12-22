package controller

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestAstra63LaunchScope proves that the documented GPT-6.3 Astra Responses
// controls reach the provider unchanged and that an experimental control without
// a published tariff is refused.
func TestAstra63LaunchScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, fields, refused string }{
		{"text", `"input":"Describe this image."`, ""},
		{"image", `"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/photo.png"}]}]`, ""},
		{"inline audio", `"input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/mpeg;base64,AAAA","prompt_cache_breakpoint":{"mode":"explicit"}}]}]`, ""},
		{"pcm audio", `"input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/pcm;base64,AAAA","format":{"type":"audio/pcm","sample_rate":16000}}]}]`, ""},
		{"file audio", `"input":[{"type":"message","role":"user","content":[{"type":"input_audio","file_id":"file-a1"}]}]`, ""},
		{"audio tool output", `"input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_audio","file_id":"file-a1"}]}]`, ""},
		{"persistent", `"input":"hello","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}]`, ""},
		{"persistent replay", `"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}},` +
			`{"type":"reasoning_deadline","deadline":"24h"},{"type":"current_time_reminder","current_time":"2026-12-22T00:00:00Z"},` +
			`{"type":"clock_call","call_id":"call_1","action":{"type":"sleep"}},{"type":"clock_call_output","call_id":"call_1","output":"awake"}],` +
			`"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}]`, ""},
		{"unknown experimental", `"input":"hello","reasoning":{"experimental":{"swarm":{"size":4}}}`, "experimental reasoning"},
		{"malformed reasoning", `"input":"hello","reasoning":{"experimental":7}`, "reasoning controls"},
		{"pro", `"input":"hello","reasoning":{"mode":"pro"}`, ""},
		{"standard effort", `"input":"hello","reasoning":{"effort":"high"}`, ""},
		{"standard controlled background", `"input":"hello","background":true`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(`{"model":"client-alias",` + tc.fields + `}`)
			var req openai.ResponseAPIRequest
			err := json.Unmarshal(raw, &req)
			var wire []byte
			if err == nil {
				req.Model = "gpt-6.3-astra"
				wire, _, _, err = normalizeResponseAPIRawBody(raw, &req, channeltype.OpenAI)
			}
			if tc.refused != "" {
				require.ErrorContains(t, err, tc.refused)
				require.Nil(t, wire)
				return
			}
			require.NoError(t, err)
			var client, root map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &client))
			require.NoError(t, json.Unmarshal(wire, &root))
			require.JSONEq(t, `"gpt-6.3-astra"`, string(root["model"]))
			for _, key := range []string{"input", "reasoning", "tools"} {
				require.Equal(t, client[key] != nil, root[key] != nil, key)
				if client[key] != nil {
					require.JSONEq(t, string(client[key]), string(root[key]), key)
				}
			}
			require.NotContains(t, root, "background")
		})
	}
}
