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
	for _, config := range []string{"", `{"supported_endpoints":["chat_completions","audio_transcription"]}`} {
		ch := &model.Channel{Type: channeltype.AzureSpeech, Config: config}
		require.True(t, channelSupportsEndpoint(ch, relaymode.AudioSpeech))
		require.False(t, channelSupportsEndpoint(ch, relaymode.ChatCompletions))
		require.False(t, channelSupportsEndpoint(ch, relaymode.AudioTranscription))
		require.False(t, channelSupportsEndpoint(ch, relaymode.AudioTranslation))
	}
}
