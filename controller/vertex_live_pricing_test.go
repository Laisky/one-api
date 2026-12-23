package controller

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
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

// TestVertexLiveExplicitPricingAndSettlement exercises the production pricing
// resolver, reservation and receipt settlement with independent hand-calculated
// values. Parameters: t owns the test. Returns: none; no provider calls occur.
func TestVertexLiveExplicitPricingAndSettlement(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"gemini-3.8-live", "operator-configured-live-id"} {
		t.Run(name, func(t *testing.T) {
			m := vertexLiveFixtureMeta(name)
			m.StartTime = time.Date(2026, 9, 19, 0, 0, 0, 0, time.UTC)
			provider := resolveRealtimePricingAdaptor(m)
			require.IsType(t, &vertexai.Adaptor{}, provider)
			published, err := estimateRealtimeSessionReservation(m, realtimeTestPricing(m, 1, 1, nil, provider))
			if name == "gemini-3.8-live" {
				// Vertex's own Live tariff: 3000 audio tokens at $3 in and $12 out.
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
			collector := realtime.NewGeminiLedger()
			require.NoError(t, collector.Observe([]byte(`{"serverContent":{"modelTurn":{},"turnComplete":true},"usageMetadata":{"promptTokenCount":400,"responseTokenCount":200,"totalTokenCount":600,"promptTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":100},{"modality":"IMAGE","tokenCount":100},{"modality":"VIDEO","tokenCount":100}],"responseTokensDetails":[{"modality":"TEXT","tokenCount":100},{"modality":"AUDIO","tokenCount":100}]}}`)))
			input := quota.ComputeInput{Usage: &relaymodel.Usage{Realtime: collector.Finish(false)}, ModelName: name,
				ModelRatio: 1, GroupRatio: 1, ChannelModelConfigs: cfg, PricingAdaptor: provider, RequestTime: m.StartTime}
			result, metadata := prepareRealtimeReceiptSettlement(input, reserved, logger.Logger)
			require.False(t, result.UnpricedUsage)
			require.EqualValues(t, 4000, result.TotalQuota, "100 * (1 + 4 + 6 + 6 + 3 + 20)")
			require.Equal(t, true, metadata["realtime_billing_complete"])
			require.Equal(t, 400, result.PromptTokens)
			require.Equal(t, 200, result.CompletionTokens)
			input.GroupRatio = 2
			require.EqualValues(t, 8000, quota.Compute(input).TotalQuota)
			input.GroupRatio = 0
			require.Zero(t, quota.Compute(input).TotalQuota)
			input.GroupRatio = 1
			input.Usage = &relaymodel.Usage{Realtime: realtime.NewGeminiLedger().Finish(false)}
			idle, _ := prepareRealtimeReceiptSettlement(input, reserved, logger.Logger)
			require.Zero(t, idle.TotalQuota)
			input.Usage = &relaymodel.Usage{Realtime: realtime.NewGeminiLedger().Finish(true)}
			unresolved, metadata := prepareRealtimeReceiptSettlement(input, reserved, logger.Logger)
			require.Equal(t, reserved, unresolved.TotalQuota)
			require.Equal(t, false, metadata["realtime_billing_complete"])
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
