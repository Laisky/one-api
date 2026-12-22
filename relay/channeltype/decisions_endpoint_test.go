package channeltype

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/relaymode"
)

// TestDecisionsEndpointVocabulary verifies that administrators can select the
// Decisions endpoint by name and that it maps to its relay mode in both
// directions. Parameters: t is the test handle.
func TestDecisionsEndpointVocabulary(t *testing.T) {
	t.Parallel()

	require.Equal(t, Endpoint(relaymode.Decisions), EndpointDecisions)
	require.Equal(t, EndpointDecisions, EndpointNameToID("decisions"))
	require.Equal(t, "decisions", EndpointIDToName(EndpointDecisions))
	require.Equal(t, "decisions", RelayModeToEndpointName(relaymode.Decisions))
	endpoints := AllEndpoints()
	index := slices.IndexFunc(endpoints, func(ep EndpointInfo) bool { return ep.ID == EndpointDecisions })
	require.GreaterOrEqual(t, index, 0, "decisions must be listed in AllEndpoints")
	require.Equal(t, "/v1/decisions", endpoints[index].Path)
}

// TestDecisionsEndpointDefaultOnlyForNativeOpenAI verifies that no other channel
// type accepts Decisions requests by default. Parameters: t is the test handle.
func TestDecisionsEndpointDefaultOnlyForNativeOpenAI(t *testing.T) {
	t.Parallel()

	for channelType := Unknown; channelType < Dummy; channelType++ {
		require.Equal(t, channelType == OpenAI,
			slices.Contains(DefaultEndpointsForChannelType(channelType), EndpointDecisions), "channel type %d", channelType)
	}
}
