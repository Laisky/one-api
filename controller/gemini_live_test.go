package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestGeminiRealtimeChannelAndReservation checks protocol selection and actual
// reservation pricing. Parameters: t is the test handle. Returns: none.
func TestGeminiRealtimeChannelAndReservation(t *testing.T) {
	t.Parallel()
	for _, channel := range []int{channeltype.Gemini, channeltype.GeminiOpenAICompatible} {
		m := &meta.Meta{ChannelType: channel, APIType: apitype.OpenAI, Mode: relaymode.Realtime, ActualModelName: "gemini-3.8-live", APIKey: "fixture-not-a-secret", StartTime: time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC)}
		require.True(t, isGeminiLiveRequest(m))
		require.NoError(t, validateGeminiRealtimeTransport(m))
		provider := resolveRealtimePricingAdaptor(m)
		require.IsType(t, &gemini.Adaptor{}, provider)
		reserved, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, .75*ratio.MilliTokensUsd, 1, nil, provider))
		require.NoError(t, err)
		require.EqualValues(t, 22500, reserved)
		free, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, .75*ratio.MilliTokensUsd, 0, nil, provider))
		require.NoError(t, err)
		require.Zero(t, free)
		// Catalog membership is no longer a transport admission rule. The
		// upstream decides model support; unknown prices still require config.
		m.ActualModelName = "operator-configured-live-id"
		require.NoError(t, validateGeminiRealtimeTransport(m))
		_, err = estimateRealtimeSessionReservation(m, realtimeTestPricing(m, .75*ratio.MilliTokensUsd, 1, nil, provider))
		require.Error(t, err)
		m.ActualModelName = "../other-project/model"
		require.Error(t, validateGeminiRealtimeTransport(m))
	}
	// A Vertex channel still needs actual local project/credential configuration.
	require.Error(t, validateGeminiRealtimeTransport(&meta.Meta{ChannelType: channeltype.VertextAI, ActualModelName: "gemini-3.8-live"}))
	require.NoError(t, validateGeminiRealtimeTransport(&meta.Meta{ChannelType: channeltype.OpenAI, ActualModelName: "gpt-realtime"}))
}
