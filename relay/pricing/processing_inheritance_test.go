package pricing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// TestChannelEntryProcessingPrices pins how a channel entry's processing prices
// combine with the provider's, through both resolvers: omitted multipliers are
// inherited over the entry's own price, stated ones replace the provider's as a
// set, a time window adds to or replaces single tiers while it is active, and an
// omitted 12-hour write keeps the provider's write-to-input proportion.
func TestChannelEntryProcessingPrices(t *testing.T) {
	const name = "processing-model"
	provider := &MockAdaptor{pricing: map[string]adaptor.ModelConfig{name: {
		Ratio: 2, CompletionRatio: 5, CacheWrite5mRatio: 2.5, CacheWrite12hRatio: 5,
		Tiers:          []adaptor.ModelRatioTier{{InputTokenThreshold: 1000, Ratio: 4, CacheWrite5mRatio: 5, CacheWrite12hRatio: 10}},
		ServiceTiers:   map[string]adaptor.ServiceTierPricing{"priority": {Multiplier: 2}, "flex": {Multiplier: .5}},
		GeoMultipliers: map[string]float64{"us": 1.1},
	}}}
	published := provider.pricing[name].ServiceTiers
	own := map[string]model.ServiceTierPricingLocal{"Fast": {Multiplier: 1.5}}
	night := []model.TimeWindowLocal{{Name: "night", TimeZone: "UTC", Ranges: []model.ClockRangeLocal{{Start: "00:00", End: "06:00"}},
		Overlay: model.ModelConfigLocal{Ratio: 1, ServiceTiers: map[string]model.ServiceTierPricingLocal{"flex": {Multiplier: .25}}}}}
	for _, tc := range []struct {
		name     string
		local    *model.ModelConfigLocal
		hour     int
		tiers    map[string]adaptor.ServiceTierPricing
		write12h float64
	}{
		{"no entry", nil, 12, published, 5},
		{"metadata entry", &model.ModelConfigLocal{MaxTokens: 10}, 12, published, 5},
		{"own price", &model.ModelConfigLocal{Ratio: 3, CompletionRatio: 4}, 12, published, 7.5},
		{"own price and write", &model.ModelConfigLocal{Ratio: 3, CacheWrite12hRatio: 6}, 12, published, 6},
		{"own tiers", &model.ModelConfigLocal{Ratio: 3, ServiceTiers: own}, 12, map[string]adaptor.ServiceTierPricing{"priority": {Multiplier: 1.5}}, 7.5},
		{"outside the window", &model.ModelConfigLocal{Ratio: 3, TimeWindows: night}, 12, published, 7.5},
		{"inside the window", &model.ModelConfigLocal{Ratio: 3, TimeWindows: night}, 3,
			map[string]adaptor.ServiceTierPricing{"priority": {Multiplier: 2}, "flex": {Multiplier: .25}}, 2.5},
		{"inside the window with own tiers", &model.ModelConfigLocal{Ratio: 3, ServiceTiers: own, TimeWindows: night}, 3,
			map[string]adaptor.ServiceTierPricing{"priority": {Multiplier: 1.5}, "flex": {Multiplier: .25}}, 2.5},
	} {
		configs := map[string]model.ModelConfigLocal{}
		if tc.local != nil {
			configs[name] = *tc.local
		}
		at := time.Date(2026, 12, 22, tc.hour, 0, 0, 0, time.UTC)
		for resolver, resolve := range map[string]func(string, map[string]model.ModelConfigLocal, adaptor.Adaptor, time.Time) (adaptor.ModelConfig, bool){
			"full": ResolveModelConfig, "ratio only": ResolveModelConfigRatioOnly,
		} {
			cfg, ok := resolve(name, configs, provider, at)
			require.True(t, ok)
			require.Equal(t, tc.tiers, cfg.ServiceTiers, "%s/%s", tc.name, resolver)
			require.InDelta(t, tc.write12h, cfg.CacheWrite12hRatio, 1e-9, "%s/%s", tc.name, resolver)
			require.Equal(t, map[string]float64{"us": 1.1}, cfg.GeoMultipliers, "%s/%s", tc.name, resolver)
			if tc.local == nil && resolver == "ratio only" {
				continue // documented as a shallow, read-only view of the catalog
			}
			// The resolved maps are the caller's own.
			cfg.ServiceTiers["priority"] = adaptor.ServiceTierPricing{Multiplier: 99}
			require.InDelta(t, 2, provider.pricing[name].ServiceTiers["priority"].Multiplier, 0, "%s/%s mutated the catalog", tc.name, resolver)
		}
	}
	require.Len(t, own, 1)
}

// TestEffectivePricingSelectsContextCacheWrites checks that a context tier's
// 12-hour write price replaces the base one and that an omitted one keeps it.
func TestEffectivePricingSelectsContextCacheWrites(t *testing.T) {
	cfg := adaptor.ModelConfig{Ratio: 2, CompletionRatio: 5, CacheWrite12hRatio: 5,
		Tiers: []adaptor.ModelRatioTier{{InputTokenThreshold: 1000, Ratio: 4, CacheWrite12hRatio: 10}, {InputTokenThreshold: 2000, Ratio: 6}}}
	for prompt, want := range map[int]float64{999: 5, 1000: 10} {
		require.InDelta(t, want, ResolveEffectivePricingFromConfig(prompt, cfg).CacheWrite12hRatio, 1e-9, prompt)
	}
	require.GreaterOrEqual(t, ResolveEffectivePricingFromConfig(2000, cfg).CacheWrite12hRatio, 10.0, "a tier without a write price never lowers it")
}
