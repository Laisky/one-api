package adaptor

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestValidateRESTModelTransportGPTLive refuses GPT-Live models on REST before
// dispatch on native OpenAI channels and classifies the refusal as a local
// transport mismatch; other models and channel types are unaffected.
func TestValidateRESTModelTransportGPTLive(t *testing.T) {
	t.Parallel()
	err := ValidateRESTModelTransport(&meta.Meta{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-live-1.2", OriginModelName: "gpt-live-1.2"})
	require.ErrorIs(t, err, ErrModelRequiresLiveSessionTransport)
	require.True(t, IsRESTTransportMismatch(err))
	require.Contains(t, err.Error(), "GET /v1/live/sessions")

	for _, m := range []*meta.Meta{
		{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-live-transcribe"},
		{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-6-sol"},
		{ChannelType: channeltype.OpenAICompatible, ActualModelName: "gpt-live-1.2"},
	} {
		require.NoError(t, ValidateRESTModelTransport(m), m.ActualModelName)
	}
	require.True(t, IsOpenAILiveSessionModel(" GPT-LIVE-1 "))
	require.False(t, IsOpenAILiveSessionModel("gpt-live-transcribe"))
}
