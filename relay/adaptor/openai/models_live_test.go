package openai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestGPTLiveCatalog checks the GPT-Live entries against the published
// session-duration tariff (2026-12-22): no token price, $0.05/min active and
// $0.02/min standby billed per second, the WebSocket-only transport contract
// in each description, native-only scope, and the gpt-live-1 retirement. It
// takes a test handle and returns nothing; no provider is called.
func TestGPTLiveCatalog(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"gpt-live-1.2", "gpt-live-1.1", "gpt-live-1"} {
		t.Run(id, func(t *testing.T) {
			t.Parallel()
			cfg, ok := ModelRatios[id]
			require.True(t, ok)
			require.Contains(t, ModelList, id)
			require.Zero(t, cfg.Ratio, "a GPT-Live session has no token price")
			require.Zero(t, cfg.CompletionRatio)
			require.Empty(t, cfg.Tiers)
			require.NotNil(t, cfg.Audio)
			require.InDelta(t, 0.05, cfg.Audio.UsdPerSecond*60, 1e-12, "active audio is $0.05/min")
			require.InDelta(t, 0.02, cfg.Audio.PausedUsdPerSecond*60, 1e-12, "standby is $0.02/min")
			require.Zero(t, cfg.Audio.PromptRatio, "no token conversion may price a duration session")
			require.Zero(t, cfg.Audio.CompletionRatio)
			require.Zero(t, cfg.Audio.MinimumBillableSeconds, "no minimum is published")
			require.Zero(t, cfg.Audio.BillingIncrementSeconds, "billing is per second, not rounded to minutes")
			require.Empty(t, cfg.Audio.InputUnit)
			require.EqualValues(t, 128000, cfg.ContextLength)
			require.Equal(t, []string{"audio", "text"}, cfg.InputModalities, "the WebSocket transport carries no video")
			require.Equal(t, []string{"audio", "text"}, cfg.OutputModalities)
			require.ElementsMatch(t, []string{"tools", "streaming"}, cfg.SupportedFeatures)
			require.Contains(t, cfg.Description, "GET /v1/live/sessions")
			require.Contains(t, cfg.Description, "$0.05/min active")
			require.Contains(t, cfg.Description, "$0.02/min standby")
			require.Contains(t, cfg.Description, "backend usage is billed separately")
			require.Contains(t, cfg.Description, "WebRTC and SIP transports are not supported")

			require.True(t, IsNativeOnlyModel(id), "only OpenAI's first-party API serves the Live endpoint")
			require.NotContains(t, InheritedModelRatios(), id)
			require.NotContains(t, InheritedModelList(), id)
			native := &Adaptor{ChannelType: channeltype.OpenAI}
			require.Contains(t, native.GetModelList(), id)
			require.Zero(t, native.GetModelRatio(id), "a cataloged zero ratio must not borrow the unknown-model fallback")
		})
	}

	require.Contains(t, ModelRatios["gpt-live-1"].Description,
		"announced shutdown date 2027-06-01; recommended replacement: gpt-live-1.1")
	for _, id := range []string{"gpt-live-1.2", "gpt-live-1.1"} {
		require.NotContains(t, ModelRatios[id].Description, openAILifecycleMarker, "%s has no announced shutdown", id)
	}
	require.Contains(t, ModelRatios["gpt-live-1.2"].Description, "video input is WebRTC-only")
	// gpt-live-transcribe is a token-billed transcription model, not a Live session.
	require.Positive(t, ModelRatios["gpt-live-transcribe"].Ratio)
	require.Zero(t, ModelRatios["gpt-live-transcribe"].Audio.PausedUsdPerSecond)
}
