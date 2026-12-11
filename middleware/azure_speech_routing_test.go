package middleware

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestAzureSpeechChannelMatchesOnlySynthesis asserts that both default and
// explicitly configured endpoint lists keep the provider on the TTS route.
func TestAzureSpeechChannelMatchesOnlySynthesis(t *testing.T) {
	for _, tc := range []struct {
		config string
		speech bool
	}{
		{speech: true},
		{config: `{"supported_endpoints":["audio_speech","chat_completions","audio_transcription"]}`, speech: true},
		{config: `{"supported_endpoints":["chat_completions"]}`, speech: false},
	} {
		ch := &model.Channel{Type: channeltype.AzureSpeech, Config: tc.config}
		require.Equal(t, tc.speech, channelSupportsEndpoint(ch, relaymode.AudioSpeech))
		require.False(t, channelSupportsEndpoint(ch, relaymode.ChatCompletions))
		require.False(t, channelSupportsEndpoint(ch, relaymode.AudioTranscription))
		require.False(t, channelSupportsEndpoint(ch, relaymode.AudioTranslation))
	}
}
