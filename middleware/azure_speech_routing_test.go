package middleware

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// azureRoutingContext returns a request context that names requested as the
// requested model, as the distributor sees it.
func azureRoutingContext(requested string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/audio/speech", nil)
	c.Set(ctxkey.RequestModel, requested)
	return c
}

// TestAzureSpeechRouteMatchesOnlySynthesis asserts that on a Speech-enabled
// Azure channel a model mapped to a Speech target is eligible only for
// audio/speech, while the channel's other models keep every default endpoint.
func TestAzureSpeechRouteMatchesOnlySynthesis(t *testing.T) {
	mapping := `{"voice":"azure-speech-openai"}`
	ch := &model.Channel{Type: channeltype.Azure, ModelMapping: &mapping,
		Config: `{"azure_speech_endpoint":"https://eastus.tts.speech.microsoft.com"}`}
	voice := azureRoutingContext("voice")
	require.True(t, channelSupportsEndpointWithContext(voice, ch, relaymode.AudioSpeech))
	for _, mode := range []int{relaymode.ChatCompletions, relaymode.AudioTranscription, relaymode.AudioTranslation, relaymode.Embeddings} {
		require.False(t, channelSupportsEndpointWithContext(voice, ch, mode), "mode %d", mode)
	}
	direct := azureRoutingContext("azure-speech-openai-hd")
	require.False(t, channelSupportsEndpointWithContext(direct, ch, relaymode.ChatCompletions))
	chat := azureRoutingContext("gpt-4o")
	require.True(t, channelSupportsEndpointWithContext(chat, ch, relaymode.ChatCompletions), "a unified channel keeps serving chat")
	require.True(t, channelSupportsEndpointWithContext(chat, ch, relaymode.Embeddings))
}

// TestAzureLegacyEndpointsUnchanged asserts that an Azure channel without
// azure_speech_endpoint keeps exactly the default endpoint eligibility of the
// Azure channel type, even for a model mapped to a name like a Speech target.
func TestAzureLegacyEndpointsUnchanged(t *testing.T) {
	defaults := channeltype.DefaultEndpointsForChannelType(channeltype.Azure)
	modes := []int{relaymode.ChatCompletions, relaymode.Embeddings, relaymode.AudioSpeech,
		relaymode.AudioTranscription, relaymode.AudioTranslation, relaymode.ImagesGenerations}
	mapping := `{"voice":"azure-speech-openai"}`
	for _, config := range []string{"", `{"api_version":"2025-04-01-preview"}`, `{"azure_speech_endpoint":"  "}`} {
		ch := &model.Channel{Type: channeltype.Azure, Config: config, ModelMapping: &mapping}
		for _, mode := range modes {
			want := channeltype.IsEndpointSupported(mode, defaults)
			require.Equal(t, want, channelSupportsEndpointWithContext(nil, ch, mode), "config %q mode %d", config, mode)
			require.Equal(t, want, channelSupportsEndpointWithContext(azureRoutingContext("voice"), ch, mode), "config %q mode %d", config, mode)
		}
	}
	// The setting means nothing on another channel type.
	other := &model.Channel{Type: channeltype.OpenAI, ModelMapping: &mapping, Config: `{"azure_speech_endpoint":"https://eastus.tts.speech.microsoft.com"}`}
	require.True(t, channelSupportsEndpointWithContext(azureRoutingContext("voice"), other, relaymode.ChatCompletions))
}

// TestAzureSpeechRetryUsesOriginalModel asserts that retry eligibility judges
// a candidate by the client's original model, not by ctxkey.RequestModel after
// an earlier adaptor rewrote it to that channel's mapped name.
func TestAzureSpeechRetryUsesOriginalModel(t *testing.T) {
	mapping := `{"voice":"gpt-4o","gpt-oss-120b":"azure-speech-openai"}`
	ch := &model.Channel{Type: channeltype.Azure, ModelMapping: &mapping,
		Config: `{"azure_speech_endpoint":"https://eastus.tts.speech.microsoft.com"}`}
	// A previous attempt overwrote the request model with its own mapped name.
	rewritten := azureRoutingContext("gpt-oss-120b")
	require.True(t, ChannelSupportsEndpointForRequest(rewritten, ch, relaymode.ChatCompletions, "voice"),
		"a chat fallback for the original model stays eligible")
	require.False(t, ChannelSupportsEndpointForRequest(rewritten, ch, relaymode.ChatCompletions, "gpt-oss-120b"),
		"a model that maps to Speech is still refused outside audio/speech")
	require.True(t, ChannelSupportsEndpointForRequest(rewritten, ch, relaymode.AudioSpeech, "gpt-oss-120b"))
}
