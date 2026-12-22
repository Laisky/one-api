package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// writeProviderModel publishes writes above input (5-minute 1.25x, 1-hour
// 2x); discountedWriteModel publishes a write price below input.
const (
	writeProviderModel   = "write-provider-model"
	discountedWriteModel = "discounted-write-model"
)

// writeProvider returns a provider publishing both write fixtures, the first
// with an off-peak window that discounts every price and a provider tier.
func writeProvider() *MockAdaptor {
	return &MockAdaptor{pricing: map[string]adaptor.ModelConfig{
		writeProviderModel: {Ratio: 2, CompletionRatio: 5, CachedInputRatio: 0.2, CacheWrite5mRatio: 2.5, CacheWrite1hRatio: 4,
			Tiers: []adaptor.ModelRatioTier{{InputTokenThreshold: 200_000, Ratio: 4, CacheWrite5mRatio: 5, CacheWrite1hRatio: 8}},
			TimeWindows: []adaptor.TimeWindow{{Name: "offpeak", TimeZone: "UTC", Ranges: []adaptor.ClockRange{{Start: "00:00", End: "06:00"}},
				Overlay: adaptor.ModelConfig{Ratio: 1, CacheWrite5mRatio: 1.25, CacheWrite1hRatio: 2}}}},
		discountedWriteModel: {Ratio: 2, CompletionRatio: 5, CacheWrite5mRatio: 1.25},
	}}
}

// TestResolveChannelEntryOmittedCacheWrites pins the provider write rule for
// cache-write prices a channel entry omits, through both resolvers: an entry
// without ratio bills the provider's write prices (inherited tiers and windows
// keep the provider's own), an entry's stated input prices (base, tier,
// window) carry the provider's write multiplier, and stated write prices,
// discounted provider writes, request-free checks and operator-only models
// are unchanged.
func TestResolveChannelEntryOmittedCacheWrites(t *testing.T) {
	provider := writeProvider()
	midday := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	night := time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC)
	window := func(overlay model.ModelConfigLocal) []model.TimeWindowLocal {
		return []model.TimeWindowLocal{{Name: "always", TimeZone: "UTC", Ranges: []model.ClockRangeLocal{{Start: "00:00", End: "00:00"}}, Overlay: overlay}}
	}
	for _, tc := range []struct {
		name     string
		model    string
		local    model.ModelConfigLocal
		at       time.Time
		provider adaptor.Adaptor
		// requestFree resolves without a provider, as request-free validators do.
		requestFree bool
		// w5 and w1 are the resolved base write prices; tiers the resolved tiers' (5m, 1h) write prices.
		w5, w1 float64
		tiers  [][2]float64
	}{
		{name: "metadata_entry_bills_provider_writes", model: writeProviderModel, local: model.ModelConfigLocal{MaxTokens: 4096},
			at: midday, w5: 2.5, w1: 4, tiers: [][2]float64{{5, 8}}},
		{name: "inherited_window_keeps_provider_window_writes", model: writeProviderModel, local: model.ModelConfigLocal{MaxTokens: 4096},
			at: night, w5: 1.25, w1: 2, tiers: [][2]float64{{5, 8}}},
		{name: "explicit_ratio_carries_multiplier", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3, CompletionRatio: 5},
			at: midday, w5: 3.75, w1: 6},
		{name: "own_tier_carries_multiplier", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3,
			Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 6}, {InputTokenThreshold: 5000, CompletionRatio: 4}}},
			at: midday, w5: 3.75, w1: 6, tiers: [][2]float64{{7.5, 12}, {0, 0}}},
		{name: "own_window_carries_multiplier", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3, TimeWindows: window(model.ModelConfigLocal{Ratio: 8})},
			at: midday, w5: 10, w1: 16},
		{name: "own_window_without_ratio_keeps_base_writes", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3,
			TimeWindows: window(model.ModelConfigLocal{CompletionRatio: 9})}, at: midday, w5: 3.75, w1: 6},
		{name: "stated_write_keeps_entry_schedule", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3, CacheWrite5mRatio: 1},
			at: midday, w5: 1, w1: 6},
		{name: "write_stated_in_window_only", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3,
			TimeWindows: window(model.ModelConfigLocal{Ratio: 3, CacheWrite1hRatio: 3})}, at: midday, w5: 3.75, w1: 3},
		// A write stated only in an inactive window keeps the base write omitted.
		{name: "write_stated_in_inactive_window", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3,
			TimeWindows: []model.TimeWindowLocal{{Name: "night", TimeZone: "UTC", Ranges: []model.ClockRangeLocal{{Start: "01:00", End: "02:00"}},
				Overlay: model.ModelConfigLocal{CacheWrite1hRatio: 3}}}}, at: midday, w5: 3.75},
		// A write stated only in a tier keeps the base and every tier write of
		// that bucket as configured; the other bucket follows the multiplier.
		{name: "write_stated_in_tier_only", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3,
			Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1000, Ratio: 6, CacheWrite5mRatio: 7}}},
			at: midday, w1: 6, tiers: [][2]float64{{7, 12}}},
		{name: "discounted_provider_write_unchanged", model: discountedWriteModel, local: model.ModelConfigLocal{MaxTokens: 4096}, at: midday},
		{name: "discounted_provider_write_explicit_unchanged", model: discountedWriteModel, local: model.ModelConfigLocal{Ratio: 3}, at: midday},
		{name: "request_free_check_unchanged", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3}, at: midday,
			requestFree: true},
		{name: "operator_only_model_unchanged", model: writeProviderModel, local: model.ModelConfigLocal{Ratio: 3}, at: midday,
			provider: &operatorTariffMockAdaptor{MockAdaptor: *writeProvider(), operatorOnly: map[string]bool{writeProviderModel: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var resolver adaptor.Adaptor = provider
			switch {
			case tc.requestFree:
				resolver = nil
			case tc.provider != nil:
				resolver = tc.provider
			}
			configs := map[string]model.ModelConfigLocal{tc.model: tc.local}
			ratioOnly, found := ResolveModelConfigRatioOnly(tc.model, configs, resolver, tc.at)
			require.True(t, found)
			full, found := ResolveModelConfig(tc.model, configs, resolver, tc.at)
			require.True(t, found)
			for _, cfg := range []adaptor.ModelConfig{ratioOnly, full} {
				require.Equal(t, tc.w5, cfg.CacheWrite5mRatio, "5-minute write")
				require.Equal(t, tc.w1, cfg.CacheWrite1hRatio, "1-hour write")
				require.Len(t, cfg.Tiers, len(tc.tiers))
				for i, want := range tc.tiers {
					require.Equal(t, want, [2]float64{cfg.Tiers[i].CacheWrite5mRatio, cfg.Tiers[i].CacheWrite1hRatio}, "tier %d writes", i)
				}
			}
		})
	}
	require.Equal(t, writeProvider().pricing, provider.pricing, "the provider catalog must not be mutated")
}

// TestResolveTariffQuotesOmittedCacheWrites pins that the display tariff
// (ResolveTariff) carries the same write prices billing resolves.
func TestResolveTariffQuotesOmittedCacheWrites(t *testing.T) {
	provider := writeProvider()
	configs := map[string]model.ModelConfigLocal{writeProviderModel: {Ratio: 3, CompletionRatio: 5}}
	tariff := ResolveTariff(TariffQuery{Model: writeProviderModel, Configs: configs, Provider: provider,
		ModelRatios: map[string]float64{writeProviderModel: 3}, CompletionRatios: map[string]float64{writeProviderModel: 5}})
	require.Equal(t, 3.75, tariff.Token.CacheWrite5mRatio)
	require.Equal(t, 6.0, tariff.Token.CacheWrite1hRatio)
	tariff = ResolveTariff(TariffQuery{Model: writeProviderModel, Configs: map[string]model.ModelConfigLocal{writeProviderModel: {MaxTokens: 1}}, Provider: provider})
	require.Equal(t, 2.5, tariff.Token.CacheWrite5mRatio)
	require.Equal(t, 4.0, tariff.Token.CacheWrite1hRatio)
}

// TestEntryStatesCacheWrites pins which buckets an entry prices itself.
func TestEntryStatesCacheWrites(t *testing.T) {
	w5, w1, _ := EntryStatesCacheWrites(model.ModelConfigLocal{Ratio: 1})
	require.False(t, w5)
	require.False(t, w1)
	w5, w1, _ = EntryStatesCacheWrites(model.ModelConfigLocal{Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1, CacheWrite1hRatio: 2}}})
	require.False(t, w5)
	require.True(t, w1)
	w5, w1, _ = EntryStatesCacheWrites(model.ModelConfigLocal{TimeWindows: []model.TimeWindowLocal{{Overlay: model.ModelConfigLocal{
		Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1, CacheWrite5mRatio: 2}}}}}})
	require.True(t, w5)
	require.False(t, w1)
}

// TestPerCallQuotaIsExactDecimal pins the per-call tariff conversion.
func TestPerCallQuotaIsExactDecimal(t *testing.T) {
	// Float arithmetic yields 2049.9999999999995 for 4.1 and 35.00000000000001 for 0.07.
	for usd, want := range map[float64]float64{2: 1000, 2.5: 1250, 0.7: 350, 0.0007: 0.35, 0.07: 35, 4.1: 2050, 0: 0} {
		require.Equal(t, want, perCallQuota(&adaptor.PerCallPricingConfig{UsdPerThousandCalls: usd}), "usd %v", usd)
	}
}
