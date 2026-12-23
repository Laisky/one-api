package controller

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestMistralReceivesRecordingsAsText relays recordings in OpenAI's form on a Mistral
// channel and reads the body the provider receives. Mistral's API reference and SDKs
// define input_audio as a base64 string and allow no other field in the part
// (https://docs.mistral.ai/openapi.yaml, AudioChunk). Every other part, and a recording
// that is a string already, arrives unchanged.
func TestMistralReceivesRecordingsAsText(t *testing.T) {
	recording := base64.StdEncoding.EncodeToString(silentWAV(t, 1))
	const receipt = `{"prompt_tokens":1000,"completion_tokens":200,"total_tokens":1200,"prompt_audio_seconds":60}`
	for name, tc := range map[string]struct{ path, body string }{
		"object":     {"/v1/chat/completions", durationChatRequest(false, `{"data":"`+recording+`","format":"wav"}`)},
		"string":     {"/v1/chat/completions", durationChatRequest(false, `"`+recording+`"`)},
		"stream":     {"/v1/chat/completions", durationChatRequest(true, `{"data":"`+recording+`","format":"wav"}`)},
		"responses":  {"/v1/responses", `{"model":"alias","max_output_tokens":200,"input":[{"role":"user","content":[{"type":"input_text","text":"listen"},{"type":"input_audio","input_audio":{"data":"` + recording + `","format":"wav"}}]}]}`},
		"two rounds": {"/v1/chat/completions", `{"model":"alias","messages":[{"role":"user","content":[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":{"data":"` + recording + `","format":"wav"}}]},{"role":"assistant","content":"ok"},{"role":"user","content":"again"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			stream := name == "stream"
			got := audioChatExchange{channel: channeltype.Mistral, path: tc.path, model: "voxtral-small-2507", group: 1, stream: stream,
				request: tc.body, response: durationChatResponse(stream, receipt)}.relay(t)
			require.Nil(t, got.err)
			require.EqualValues(t, 2000+1000*0.05+200*0.15, got.charged)
			var sent struct {
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.Unmarshal([]byte(got.sent), &sent))
			require.JSONEq(t, fmt.Sprintf(`[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":%q}]`, recording), string(sent.Messages[0].Content))
		})
	}
}

// mistralRegionalEndpoints lists one request per unit that Mistral sells.
func mistralRegionalEndpoints() []regionalEndpoint {
	const asJSON = "application/json"
	const usage = `"usage":{"prompt_tokens":100000,"completion_tokens":10000,"total_tokens":110000}`
	return []regionalEndpoint{
		{name: "chat", path: "/v1/chat/completions", model: "mistral-large-2512", contentType: asJSON,
			body:     `{"model":"alias","messages":[{"role":"user","content":"hi"}],"max_tokens":10000}`,
			response: `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ack"},"finish_reason":"stop"}],` + usage + `}`},
		{name: "recording in a chat", path: "/v1/chat/completions", model: "voxtral-small-2507", contentType: asJSON,
			body: durationChatRequest(false, `{"data":"`+silentWAVBase64+`","format":"wav"}`), response: durationChatResponse(false, `{"prompt_tokens":1000,"completion_tokens":200,"total_tokens":1200,"prompt_audio_seconds":60}`)},
		{name: "embeddings", path: "/v1/embeddings", model: "mistral-embed", contentType: asJSON, body: `{"model":"alias","input":"hi"}`,
			response: `{"object":"list","model":"m","data":[{"object":"embedding","index":0,"embedding":[0.1]}],"usage":{"prompt_tokens":100000,"total_tokens":100000}}`},
		{name: "transcription", path: "/v1/audio/transcriptions", model: "voxtral-mini-transcribe-3-1", form: true, contentType: asJSON, response: `{"text":"Hello world"}`},
		{name: "speech", path: "/v1/audio/speech", model: "voxtral-mini-tts-3-1", contentType: asJSON, response: `{"audio_data":"AAAA"}`,
			body: `{"model":"alias","voice":"alloy","input":"one hundred characters or so of text, repeated until the charge is large enough to show ten percent: hello"}`},
	}
}

// TestMistralRegionalHostsCostTenPercentMore relays each request on Mistral's global host
// and on both regional hosts, whose inference costs 1.1 times the list price
// (https://docs.mistral.ai/inference/regional-inference).
func TestMistralRegionalHostsCostTenPercentMore(t *testing.T) {
	for _, endpoint := range mistralRegionalEndpoints() {
		endpoint.channel = channeltype.Mistral
		t.Run(endpoint.name, func(t *testing.T) {
			held, charged := endpoint.chargeOn(t, endpoint.model, "api.mistral.ai")
			require.Greater(t, charged, 100.0, "the standard charge must be large enough to show 10%%")
			for _, host := range []string{"api.eu.mistral.ai", "api.us.mistral.ai"} {
				regionalHeld, regionalCharged := endpoint.chargeOn(t, endpoint.model, host)
				require.InDelta(t, charged*1.1, regionalCharged, 2, "settlement on %s", host)
				require.InDelta(t, held*1.1, regionalHeld, 2, "reservation on %s", host)
			}
		})
	}
}
