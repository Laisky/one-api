package controller

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// audioRelayModel bills recordings as input tokens: $8 input, $0.40 cached and
// $40 output per million.
const audioRelayModel = "gpt-6.3-astra"

// TestAudioUnderstandingRelay relays recordings to a model that bills them as
// input tokens. It checks the exact forwarded request, a reservation of 20 tokens
// per second before dispatch and settlement from the provider's receipt.
func TestAudioUnderstandingRelay(t *testing.T) {
	minute := base64.StdEncoding.EncodeToString(silentWAV(t, 60))
	dataURL := `"data:audio/wav;base64,` + minute + `"`
	responses := func(part, extra string) string {
		return `{"model":"alias","max_output_tokens":100,"input":[{"role":"user","content":[{"type":"input_text","text":"Who speaks?"},` + part + `]}]` + extra + `}`
	}
	inline := `{"type":"input_audio","audio_url":` + dataURL + `,"prompt_cache_breakpoint":{"mode":"explicit"}}`
	upload := `{"type":"input_audio","file_id":"file-1"}`
	chat := `{"model":"alias","max_tokens":100,"messages":[{"role":"user","content":[{"type":"text","text":"Who speaks?"},{"type":"input_audio","input_audio":{"data":"` + minute + `","format":"wav"}}]}]}`
	// 1,210 input at 4 quota and 100 output at 20 quota per token.
	const usage, charge = `{"input_tokens":1210,"output_tokens":100,"total_tokens":1310}`, int64(1210*4 + 100*20)
	for _, tc := range []struct {
		name, protocol, body string
		balance              int64
		stream, refused      bool
	}{
		{"inline", "responses", responses(inline, ""), 1_000_000, false, false},
		{"inline stream", "responses", responses(inline, `,"stream":true`), 1_000_000, true, false},
		{"uploaded file", "responses", responses(upload, ""), 1_000_000, false, false},
		{"chat", "chat", chat, 1_000_000, false, false},
		// One minute reserves 1,200 tokens (4,800 quota) and its output 2,000.
		{"inline unfunded", "responses", responses(inline, ""), 6_500, false, true},
		{"chat unfunded", "chat", chat, 6_500, false, true},
		// An uploaded file reserves the 20-minute maximum, 96,000 quota.
		{"uploaded file unfunded", "responses", responses(upload, ""), 90_000, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runServiceTierRelay(t, serviceTierRelay{protocol: tc.protocol, model: audioRelayModel, body: tc.body, reported: "default",
				usage: usage, stream: tc.stream, channel: channeltype.OpenAI, balance: tc.balance})
			if tc.refused {
				require.NotNil(t, got.apiErr)
				require.Equal(t, http.StatusForbidden, got.apiErr.StatusCode, got.apiErr.Message)
				require.Zero(t, got.calls)
				require.Zero(t, got.charge)
				return
			}
			require.Nil(t, got.apiErr)
			require.Equal(t, charge, got.charge)
			require.Equal(t, charge, got.logged)
			require.Equal(t, "/v1/responses", got.path)
			var sent []struct {
				Content []json.RawMessage `json:"content"`
			}
			require.NoError(t, json.Unmarshal(got.sent["input"], &sent))
			require.Len(t, sent[0].Content, 2)
			want := inline
			switch {
			case tc.protocol == "chat":
				want = `{"type":"input_audio","audio_url":` + dataURL + `}`
			case tc.name == "uploaded file":
				want = upload
			}
			require.JSONEq(t, want, string(sent[0].Content[1]))
		})
	}
	t.Run("chat format that Responses cannot express", func(t *testing.T) {
		got := runServiceTierRelay(t, serviceTierRelay{protocol: "chat", model: audioRelayModel, channel: channeltype.OpenAI,
			body: `{"model":"alias","max_tokens":100,"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"pcm16"}}]}]}`})
		require.NotNil(t, got.apiErr)
		require.Equal(t, http.StatusBadRequest, got.apiErr.StatusCode, got.apiErr.Message)
		require.Contains(t, got.apiErr.Message, "input_audio format")
		require.Zero(t, got.calls)
		require.Zero(t, got.charge)
	})
}

// TestReasoningModesRelay proves that persistent reasoning and pro mode reach the
// provider unchanged over HTTP and are billed from the receipt at ordinary rates.
func TestReasoningModesRelay(t *testing.T) {
	const persistent = `"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}]`
	for _, tc := range []struct {
		name, model, fields string
		stream              bool
		charge              int64
	}{
		{"persistent", audioRelayModel, persistent, false, 1000*4 + 100*20},
		{"persistent stream", audioRelayModel, persistent, true, 1000*4 + 100*20},
		{"pro", "gpt-6.2-sol", `"reasoning":{"mode":"pro","effort":"high"}`, false, 1_500},
		{"pro and fast", "gpt-6.2-sol", `"reasoning":{"mode":"pro"},"service_tier":"fast"`, false, 1_500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runServiceTierRelay(t, serviceTierRelay{protocol: "responses", model: tc.model, extra: tc.fields, reported: "default",
				stream: tc.stream, channel: channeltype.OpenAI})
			require.Nil(t, got.apiErr)
			require.Equal(t, tc.charge, got.charge)
			var client map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte("{"+tc.fields+"}"), &client))
			for key, value := range client {
				require.JSONEq(t, string(value), string(got.sent[key]), key)
			}
		})
	}
}
