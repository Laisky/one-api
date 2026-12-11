package middleware

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestAzureSpeechInstanceMatchesOnlySynthesis asserts that an Azure channel
// configured for Azure Speech stays on the synthesis route with both default
// and manually edited endpoint lists.
func TestAzureSpeechInstanceMatchesOnlySynthesis(t *testing.T) {
	for _, tc := range []struct {
		config string
		speech bool
	}{
		{config: `{"azure_service":"speech"}`, speech: true},
		{config: `{"azure_service":"speech","supported_endpoints":["audio_speech","chat_completions","audio_transcription"]}`, speech: true},
		{config: `{"azure_service":"speech","supported_endpoints":["chat_completions"]}`, speech: false},
	} {
		ch := &model.Channel{Type: channeltype.Azure, Config: tc.config}
		require.Equal(t, tc.speech, channelSupportsEndpoint(ch, relaymode.AudioSpeech), tc.config)
		require.False(t, channelSupportsEndpoint(ch, relaymode.ChatCompletions), tc.config)
		require.False(t, channelSupportsEndpoint(ch, relaymode.AudioTranscription), tc.config)
		require.False(t, channelSupportsEndpoint(ch, relaymode.AudioTranslation), tc.config)
	}
}

// TestAzureLegacyInstanceEndpointsUnchanged asserts that an Azure channel
// without azure_service keeps exactly the default endpoint eligibility of the
// Azure channel type.
func TestAzureLegacyInstanceEndpointsUnchanged(t *testing.T) {
	defaults := channeltype.DefaultEndpointsForChannelType(channeltype.Azure)
	modes := []int{relaymode.ChatCompletions, relaymode.Embeddings, relaymode.AudioSpeech,
		relaymode.AudioTranscription, relaymode.AudioTranslation, relaymode.ImagesGenerations}
	for _, config := range []string{"", `{"api_version":"2025-04-01-preview"}`} {
		ch := &model.Channel{Type: channeltype.Azure, Config: config}
		for _, mode := range modes {
			want := channeltype.IsEndpointSupported(mode, defaults)
			require.Equal(t, want, channelSupportsEndpoint(ch, mode), "config %q mode %d", config, mode)
		}
	}
	require.True(t, channelSupportsEndpoint(&model.Channel{Type: channeltype.Azure}, relaymode.ChatCompletions))
}

// TestAzureUnknownServiceIsIneligible asserts that a typo in azure_service
// never falls back to the Azure OpenAI protocol.
func TestAzureUnknownServiceIsIneligible(t *testing.T) {
	for _, service := range []string{"Speech", "speach", "foundry"} {
		ch := &model.Channel{Type: channeltype.Azure, Config: `{"azure_service":"` + service + `"}`}
		require.False(t, channelSupportsEndpoint(ch, relaymode.AudioSpeech), service)
		require.False(t, channelSupportsEndpoint(ch, relaymode.ChatCompletions), service)
	}
}
