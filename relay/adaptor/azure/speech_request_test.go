package azure

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSpeechFormatMapping checks the output bytes' declared codec without
// requiring a paid upstream. Each unsupported option is rejected.
func TestSpeechFormatMapping(t *testing.T) {
	for name, want := range map[string]string{
		"":     "audio-24khz-48kbitrate-mono-mp3",
		"mp3":  "audio-24khz-48kbitrate-mono-mp3",
		"opus": "ogg-24khz-16bit-mono-opus",
		"wav":  "riff-24khz-16bit-mono-pcm",
		"pcm":  "raw-24khz-16bit-mono-pcm",
	} {
		body := []byte(`{"model":"tts-1","input":"one 字","voice":"shimmer","speed":1,"response_format":"` + name + `"}`)
		q, err := PrepareSpeech(body, SpeechOpenAIVoices)
		require.NoError(t, err)
		require.Equal(t, want, q.OutputFormat)
		require.Equal(t, 6, q.Characters)
	}
	for _, extra := range []string{
		`,"speed":1.1`,
		`,"instructions":"softly"`,
		`,"stream_format":"sse"`,
		`,"extra_body":{"voice":"onyx"}`,
		`,"response_format":"aac"`,
		`,"response_format":"flac"`,
		`,"VOICE":"unknown"`,
	} {
		_, err := PrepareSpeech([]byte(`{"model":"tts-1","input":"one 字","voice":"shimmer"`+extra+`}`), SpeechOpenAIVoices)
		require.Error(t, err)
	}
}

// TestSpeechEndpoint only accepts well-formed administrator HTTPS endpoints and
// verifies Microsoft regional and resource-specific path forms.
func TestSpeechEndpoint(t *testing.T) {
	for raw, want := range map[string]string{
		"https://eastus.tts.speech.microsoft.com":      "https://eastus.tts.speech.microsoft.com/cognitiveservices/v1",
		"https://example.cognitiveservices.azure.com/": "https://example.cognitiveservices.azure.com/tts/cognitiveservices/v1",
		// DNS names are case-insensitive, so a mixed-case resource host still
		// takes the custom-domain path.
		"https://Example.CognitiveServices.Azure.COM":                  "https://Example.CognitiveServices.Azure.COM/tts/cognitiveservices/v1",
		"https://eastus.tts.speech.microsoft.com/cognitiveservices/v1": "https://eastus.tts.speech.microsoft.com/cognitiveservices/v1",
		// A private or sovereign-cloud host is accepted only with an explicit path.
		"https://speech.contoso.internal/tts/cognitiveservices/v1": "https://speech.contoso.internal/tts/cognitiveservices/v1",
	} {
		q, err := SpeechEndpoint(raw)
		require.NoError(t, err)
		require.Equal(t, want, q)
	}
	for _, s := range []string{"", "http://eastus.tts.speech.microsoft.com", "https://user@eastus.tts.speech.microsoft.com", "https://eastus.tts.speech.microsoft.com?key=ignored", "https://eastus.tts.speech.microsoft.com#fragment", "https://eastus.tts.speech.microsoft.com/openai/deployments",
		// Bare unrecognized hosts are never completed by guessing a path.
		"https://speech.contoso.internal", "https://example.services.ai.azure.com", "https://example.cognitiveservices.azure.us"} {
		_, err := SpeechEndpoint(s)
		require.Error(t, err)
	}
}
