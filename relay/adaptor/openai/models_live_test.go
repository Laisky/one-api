package openai

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestGPTLiveCatalog checks the GPT-Live entries against the published
// session-duration tariff (2026-12-22): no token price, $0.05/min active and
// $0.02/min standby billed per second, gpt-live-1.2's $0.02/min video-input
// surcharge (and none on the audio-only models), the WebSocket and WebRTC
// transport contract in each description, native-only scope, and the
// gpt-live-1 retirement. It takes a test handle and returns nothing; no
// provider is called.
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
			wantInputs := []string{"audio", "text"}
			if id == "gpt-live-1.2" {
				// Only 1.2 accepts video input, over WebRTC, priced by its surcharge.
				wantInputs = []string{"audio", "text", "video"}
			}
			require.Equal(t, wantInputs, cfg.InputModalities)
			require.Equal(t, []string{"audio", "text"}, cfg.OutputModalities)
			require.ElementsMatch(t, []string{"tools", "streaming"}, cfg.SupportedFeatures)
			require.Contains(t, cfg.Description, "GET /v1/live/sessions")
			require.Contains(t, cfg.Description, "$0.05/min active")
			require.Contains(t, cfg.Description, "$0.02/min standby")
			require.Contains(t, cfg.Description, "backend usage is billed separately")
			require.Contains(t, cfg.Description, "POST /v1/live/sessions")
			require.Contains(t, cfg.Description, "SIP, Chat Completions, Responses, Realtime and Batch are not supported")
			require.NotContains(t, cfg.Description, "WebRTC and SIP transports are not supported")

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
	video := ModelRatios["gpt-live-1.2"]
	require.InDelta(t, 0.02, video.Audio.VideoInputUsdPerSecond*60, 1e-12, "gpt-live-1.2 video input adds $0.02/min")
	require.InDelta(t, 0.07, (video.Audio.UsdPerSecond+video.Audio.VideoInputUsdPerSecond)*60, 1e-12,
		"the published $0.07/min video rate is $0.05 audio plus $0.02 video")
	require.Contains(t, video.Description, "video input over WebRTC")
	require.Contains(t, video.Description, "adds $0.02/min to every active second, an upper bound")
	for _, id := range []string{"gpt-live-1.1", "gpt-live-1"} {
		require.Zero(t, ModelRatios[id].Audio.VideoInputUsdPerSecond, "%s takes no video input", id)
		require.NotContains(t, ModelRatios[id].Description, "video", "%s takes no video input", id)
	}
	require.NotSame(t, ModelRatios["gpt-live-1.2"].Audio, ModelRatios["gpt-live-1.1"].Audio, "audio blocks must not be shared")
	// gpt-live-transcribe is a token-billed transcription model, not a Live session.
	require.Positive(t, ModelRatios["gpt-live-transcribe"].Ratio)
	require.Zero(t, ModelRatios["gpt-live-transcribe"].Audio.PausedUsdPerSecond)
	require.Zero(t, ModelRatios["gpt-live-transcribe"].Audio.VideoInputUsdPerSecond)
}
