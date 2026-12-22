package channeltype

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/relaymode"
)

// TestLiveEndpointVocabulary verifies that the GPT-Live endpoint is part of the
// endpoint vocabulary and maps to the Live relay mode in both directions.
// Parameters: t is the test handle.
func TestLiveEndpointVocabulary(t *testing.T) {
	t.Parallel()

	require.Equal(t, Endpoint(relaymode.Live), EndpointLive)
	require.Equal(t, EndpointLive, EndpointNameToID("live"))
	require.Equal(t, EndpointLive, EndpointNameToID(" LIVE "))
	require.Equal(t, "live", EndpointIDToName(EndpointLive))
	require.Equal(t, "live", RelayModeToEndpointName(relaymode.Live))
	require.Equal(t, []Endpoint{EndpointLive}, ParseEndpointList([]string{"live"}))

	found := false
	for _, ep := range AllEndpoints() {
		if ep.ID == EndpointLive {
			found = true
			require.Equal(t, "live", ep.Name)
			require.Equal(t, "/v1/live/sessions", ep.Path)
			require.NotEmpty(t, ep.Description)
		}
	}
	require.True(t, found, "live endpoint must be listed in AllEndpoints")
}

// TestLiveEndpointDefaultOnlyForNativeOpenAI verifies that GPT-Live is enabled
// by default only on the native OpenAI channel type, so no existing
// OpenAI-shaped or realtime-capable channel silently starts accepting it.
// Parameters: t is the test handle.
func TestLiveEndpointDefaultOnlyForNativeOpenAI(t *testing.T) {
	t.Parallel()

	require.Contains(t, DefaultEndpointsForChannelType(OpenAI), EndpointLive)
	require.True(t, IsEndpointSupported(relaymode.Live, DefaultEndpointsForChannelType(OpenAI)))
	require.Contains(t, DefaultEndpointNamesForChannelType(OpenAI), "live")
	// Adding live must not drop any existing OpenAI default.
	require.Contains(t, DefaultEndpointsForChannelType(OpenAI), EndpointRealtime)
	require.Contains(t, DefaultEndpointsForChannelType(OpenAI), EndpointVideos)

	for _, channelType := range []int{
		Azure, OpenAICompatible, Custom, Gemini, GeminiOpenAICompatible, VertextAI,
		API2D, CloseAI, OpenAISB, OpenAIMax, OhMyGPT, Ails, AIProxy, API2GPT, AIGC2D, FastGPT,
		Proxy, Zhipu, Anthropic, ClaudeCompatible,
	} {
		require.NotContains(t, DefaultEndpointsForChannelType(channelType), EndpointLive, "channel type %d", channelType)
	}
}
