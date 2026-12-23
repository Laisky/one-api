package controller

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/quota"
)

// vertexLivePrices supplies deliberately distinctive administrator prices.
// Parameters: none. Returns: text input/output 1/3 quota units per token,
// audio input/output 4/20, and image/video input 6; these are not provider quotes.
func vertexLivePrices() dbmodel.ModelConfigLocal {
	return dbmodel.ModelConfigLocal{
		Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 3,
		Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5},
		Image: &dbmodel.ImagePricingLocal{PromptRatio: 6},
	}
}

// TestVertexLiveReservation checks what admission holds for a session: at the channel's prices,
// at Vertex's own Live tariff without any, and nothing in a free group. A model that Vertex does
// not price needs channel pricing.
func TestVertexLiveReservation(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"gemini-3.8-live", "operator-configured-live-id"} {
		t.Run(name, func(t *testing.T) {
			m := vertexLiveFixtureMeta(name)
			m.StartTime = time.Date(2026, 9, 19, 0, 0, 0, 0, time.UTC)
			provider := resolveRealtimePricingAdaptor(m)
			require.IsType(t, &vertexai.Adaptor{}, provider)
			published, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 1, nil, provider))
			if name == "gemini-3.8-live" {
				// 3000 audio tokens at $3 in and $12 out.
				require.NoError(t, err)
				require.EqualValues(t, 3000*1.5+3000*6, published)
			} else {
				require.ErrorContains(t, err, "channel pricing")
			}
			cfg := map[string]dbmodel.ModelConfigLocal{name: vertexLivePrices()}
			reserved, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 1, cfg, provider))
			require.NoError(t, err)
			require.EqualValues(t, 72000, reserved, "3000 audio tokens times (4 + 20)")
			free, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 0, cfg, provider))
			require.NoError(t, err)
			require.Zero(t, free)
		})
	}
}

// TestVertexLiveIncompletePricingCannotStartWork verifies that published catalog
// entries cannot silently borrow another backend's rates, that invalid prices
// refuse the session, and that a missing optional modality does not. Parameters:
// t owns the test. Returns: none; a zero or omitted model ratio is never free,
// while a zero group ratio still serves the session free.
func TestVertexLiveIncompletePricingCannotStartWork(t *testing.T) {
	t.Parallel()
	// An audio-only Live ID Vertex publishes no price for: only the channel
	// entry prices it.
	m := vertexLiveFixtureMeta("gemini-3.8-live-extended-thinking")
	provider := resolveRealtimePricingAdaptor(m)
	for _, tc := range []struct {
		name string
		edit func(*dbmodel.ModelConfigLocal)
	}{
		// gemini-3.8-live answers only in audio, so audio output is required.
		{"missing audio", func(c *dbmodel.ModelConfigLocal) { c.Audio = nil }},
		{"zero audio output", func(c *dbmodel.ModelConfigLocal) { c.Audio.CompletionRatio = 0 }},
		{"negative visual rate", func(c *dbmodel.ModelConfigLocal) { c.Image.PromptRatio = -1 }},
		{"NaN output rate", func(c *dbmodel.ModelConfigLocal) { c.CompletionRatio = math.NaN() }},
		{"infinite audio rate", func(c *dbmodel.ModelConfigLocal) { c.Audio.PromptRatio = math.Inf(1) }},
		{"duration-priced audio", func(c *dbmodel.ModelConfigLocal) { c.Audio.UsdPerSecond = 0.01 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := vertexLivePrices()
			tc.edit(&cfg)
			_, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 1, map[string]dbmodel.ModelConfigLocal{m.ActualModelName: cfg}, provider))
			require.Error(t, err)
		})
	}
	// A missing image price no longer refuses the session: image input is
	// funded at the audio input rate (an upper bound) when it arrives, so the
	// reservation of the text-and-audio allowance is unchanged.
	full, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 1, map[string]dbmodel.ModelConfigLocal{m.ActualModelName: vertexLivePrices()}, provider))
	require.NoError(t, err)
	withoutImage := vertexLivePrices()
	withoutImage.Image = nil
	reserved, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 1, map[string]dbmodel.ModelConfigLocal{m.ActualModelName: withoutImage}, provider))
	require.NoError(t, err)
	require.Equal(t, full, reserved)
	// An omitted and an explicit zero ratio decode alike, so neither is a free
	// tariff, whatever media blocks the entry states; a zero group ratio is the
	// explicit free policy.
	for _, metadata := range []dbmodel.ModelConfigLocal{{}, {MaxTokens: 4096}, {Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}},
		{Audio: &dbmodel.AudioPricingLocal{}, Image: &dbmodel.ImagePricingLocal{}},
		{Audio: &dbmodel.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}, Image: &dbmodel.ImagePricingLocal{PromptRatio: 6}}} {
		_, err = estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 0, 1, map[string]dbmodel.ModelConfigLocal{m.ActualModelName: metadata}, provider))
		require.ErrorIs(t, err, quota.ErrRealtimePriceUnavailable)
	}
	freeGroup, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 0, map[string]dbmodel.ModelConfigLocal{m.ActualModelName: vertexLivePrices()}, provider))
	require.NoError(t, err)
	require.Zero(t, freeGroup, "a zero group ratio serves the session free")
	// gemini-3.8-live has a published Vertex tariff: an entry without audio
	// prices inherits Vertex's instead of being refused.
	published := vertexLiveFixtureMeta("gemini-3.8-live")
	withoutAudio := vertexLivePrices()
	withoutAudio.Audio = nil
	_, err = estimateRealtimeSessionReservation(published, realtimeTestPricing(published, 1, 1, map[string]dbmodel.ModelConfigLocal{published.ActualModelName: withoutAudio}, provider))
	require.NoError(t, err)
}
