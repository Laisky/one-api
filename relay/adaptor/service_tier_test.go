package adaptor

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestResolveServiceTier covers aliases, scheduled price changes, unknown tiers
// and invalid prices, none of which may silently become the standard price.
func TestResolveServiceTier(t *testing.T) {
	t.Parallel()
	tiers := map[string]ServiceTierPricing{
		"priority":  {Multiplier: 2.5},
		"flex":      {Multiplier: 0.5, CachedInputMultiplier: 0.52},
		"ultrafast": {Multiplier: 3, ChangesAt: "2027-03-01T08:00:00Z", ChangedMultiplier: 6},
		"broken":    {Multiplier: 0},
	}
	now := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		tier          string
		at            time.Time
		token, cached float64
	}{
		{"", now, 1, 1}, {" Default ", now, 1, 1}, {"standard_only", now, 1, 1},
		{"fast", now, 2.5, 2.5}, {"PRIORITY", now, 2.5, 2.5}, {"flex", now, 0.5, 0.52},
		{"ultrafast", now, 3, 3}, {"ultrafast", time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC), 6, 6},
	} {
		rates, err := ResolveServiceTier(tiers, tc.tier, tc.at)
		require.NoError(t, err, tc.tier)
		require.Equal(t, ServiceTierRates{Token: tc.token, CachedInput: tc.cached}, rates, tc.tier)
	}
	for _, tier := range []string{"scale", "auto", "broken"} {
		_, err := ResolveServiceTier(tiers, tier, now)
		require.ErrorIs(t, err, ErrServiceTierUnpriced, tier)
	}
	require.Equal(t, ServiceTierRates{Token: 3, CachedInput: 3}, HighestServiceTier(tiers, now))
	require.Equal(t, StandardServiceTierRates(), HighestServiceTier(nil, now))
}

// TestServiceTierRatesApply checks that every token rate scales in every
// context tier, that omitted rates keep their fallback, and that the catalog
// config is never mutated.
func TestServiceTierRatesApply(t *testing.T) {
	t.Parallel()
	cfg := ModelConfig{Ratio: 4, CompletionRatio: 5, CachedInputRatio: 0.4, CacheWrite5mRatio: 5, CacheWrite12hRatio: 10,
		Tiers: []ModelRatioTier{{Ratio: 8, CompletionRatio: 3.75, CachedInputRatio: 0.8, CacheWrite5mRatio: 10, CacheWrite12hRatio: 20, InputTokenThreshold: 272_001}}}
	got := ServiceTierRates{Token: 2, CachedInput: 3}.Apply(cfg)
	require.InDelta(t, 8, got.Ratio, 1e-12)
	require.InDelta(t, 5, got.CompletionRatio, 1e-12, "output follows the scaled input rate")
	require.InDelta(t, 1.2, got.CachedInputRatio, 1e-12)
	require.InDelta(t, 10, got.CacheWrite5mRatio, 1e-12)
	require.InDelta(t, 20, got.CacheWrite12hRatio, 1e-12)
	require.Equal(t, []ModelRatioTier{{Ratio: 16, CompletionRatio: 3.75, CachedInputRatio: 2.4000000000000004, CacheWrite5mRatio: 20, CacheWrite12hRatio: 40, InputTokenThreshold: 272_001}}, got.Tiers)
	require.InDelta(t, 8, cfg.Tiers[0].Ratio, 1e-12, "the catalog is not mutated")
	require.Zero(t, ServiceTierRates{Token: 2, CachedInput: 2}.Apply(ModelConfig{Ratio: 1}).CachedInputRatio, "an omitted rate still means the input rate")
	require.InDelta(t, 3, ServiceTierRates{Token: 2, CachedInput: 3}.Apply(ModelConfig{Ratio: 1}).CachedInputRatio, 1e-12)
}
