package channeltype

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/relaymode"
)

// TestRealtimeTranslationEndpoint checks the endpoint's name and path, and that only the
// two providers that document the API accept it by default.
func TestRealtimeTranslationEndpoint(t *testing.T) {
	t.Parallel()

	require.Equal(t, EndpointRealtimeTranslation, EndpointNameToID("realtime_translation"))
	require.Equal(t, "realtime_translation", EndpointIDToName(EndpointRealtimeTranslation))
	require.Equal(t, "realtime_translation", RelayModeToEndpointName(relaymode.RealtimeTranslation))
	endpoints := AllEndpoints()
	index := slices.IndexFunc(endpoints, func(ep EndpointInfo) bool { return ep.ID == EndpointRealtimeTranslation })
	require.GreaterOrEqual(t, index, 0, "the endpoint must be listed in AllEndpoints")
	require.Equal(t, "/v1/realtime/translations", endpoints[index].Path)
	for channelType := Unknown; channelType < Dummy; channelType++ {
		require.Equal(t, channelType == OpenAI || channelType == Azure,
			slices.Contains(DefaultEndpointsForChannelType(channelType), EndpointRealtimeTranslation), "channel type %d", channelType)
	}
}
