package quota_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestGeminiLivePublishedPricesThroughBilling exercises the production quota
// resolver, not just catalog multipliers. Parameters: t is the test handle.
// Returns: none. Prices are USD per million tokens, verified 2026-09-18 at
// https://ai.google.dev/gemini-api/docs/pricing#gemini-3.8-live and, for the models of the
// fourth generation, 2026-12-22 at https://aistudio.google.com/docs/pricing#gemini-live-1.
func TestGeminiLivePublishedPricesThroughBilling(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"gemini-3.8-live", "gemini-3.8-live-extended-thinking", "gemini-4-live", "gemini-live-1"} {
		for _, tc := range []struct {
			name   string
			tokens realtime.Tokens
			usd    float64
		}{
			{"text_input", realtime.Tokens{Input: 1_000_000, Text: 1_000_000}, 0.75},
			{"audio_input", realtime.Tokens{Input: 1_000_000, Audio: 1_000_000}, 3},
			{"image_input", realtime.Tokens{Input: 1_000_000, Image: 1_000_000}, 1},
			{"video_input", realtime.Tokens{Input: 1_000_000, Video: 1_000_000}, 1},
			{"text_output", realtime.Tokens{Output: 1_000_000, OutputText: 1_000_000}, 4.5},
			{"audio_output", realtime.Tokens{Output: 1_000_000, OutputAudio: 1_000_000}, 12},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				ledger := realtime.NewLedger()
				ledger.Records = []realtime.Record{{Tokens: tc.tokens}}
				ledger.InputTokens, ledger.OutputTokens = tc.tokens.Input, tc.tokens.Output
				result := quota.Compute(quota.ComputeInput{
					Usage: &model.Usage{Realtime: ledger}, ModelName: name,
					ModelRatio: 0.75 * ratio.MilliTokensUsd, GroupRatio: 1,
					PricingAdaptor: &gemini.Adaptor{}, RequestTime: time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC),
				})
				t.Logf("model=%s bucket=%s quota=%d expected_usd=%g issues=%v", name, tc.name, result.TotalQuota, tc.usd, result.BillingIssues)
				require.False(t, result.UnpricedUsage, "published modality must have a price")
				require.EqualValues(t, tc.usd*ratio.QuotaPerUsd, result.TotalQuota)
			})
		}
	}
}

// TestGeminiLiveCachedInput charges a receipt whose input is partly cached. gemini-live-1
// publishes $0.0375, $0.15 and $0.05 per million cached text, audio and visual tokens. The
// other models publish none, so their cached input costs as much as fresh input and the
// charge is an upper bound. A channel can state its own price.
func TestGeminiLiveCachedInput(t *testing.T) {
	t.Parallel()
	const million = 1_000_000
	tokens := realtime.Tokens{Input: 8 * million, Text: 2 * million, Audio: 2 * million, Image: 2 * million, Video: 2 * million,
		CachedText: million, CachedAudio: million, CachedImage: million, CachedVideo: million, Output: million, OutputAudio: million}
	const fresh = 0.75 + 3 + 1 + 1
	for _, tc := range []struct {
		name, model string
		entry       *dbmodel.ModelConfigLocal
		usd         float64
		bounded     bool
	}{
		{name: "published", model: "gemini-live-1", usd: fresh + 0.0375 + 0.15 + 0.05 + 0.05 + 12},
		{name: "unpublished", model: "gemini-4-live", usd: 2*fresh + 12, bounded: true},
		{name: "channel_price", model: "gemini-4-live", entry: &dbmodel.ModelConfigLocal{Ratio: 0.75 * ratio.MilliTokensUsd, CachedInputRatio: 0.075 * ratio.MilliTokensUsd},
			usd: 1.1*fresh + 12},
		{name: "free_cache", model: "gemini-live-1", entry: &dbmodel.ModelConfigLocal{Ratio: 0.75 * ratio.MilliTokensUsd, CachedInputRatio: -1}, usd: fresh + 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := realtime.NewLedger()
			ledger.Records = []realtime.Record{{Tokens: tokens}}
			var configs map[string]dbmodel.ModelConfigLocal
			if tc.entry != nil {
				configs = map[string]dbmodel.ModelConfigLocal{tc.model: *tc.entry}
			}
			result := quota.Compute(quota.ComputeInput{Usage: &model.Usage{Realtime: ledger}, ModelName: tc.model, GroupRatio: 1,
				ModelRatio: 0.75 * ratio.MilliTokensUsd, ChannelModelConfigs: configs, PricingAdaptor: &gemini.Adaptor{},
				RequestTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)})
			require.False(t, result.UnpricedUsage)
			require.EqualValues(t, math.Round(tc.usd*ratio.QuotaPerUsd), result.TotalQuota)
			require.Equal(t, tc.bounded, strings.Contains(result.UpperBoundReason, "cached_input<fresh_input"))
		})
	}
}
