package model

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestChannelProcessingPricesRoundTrip proves that a channel stores its
// processing-tier and 12-hour cache-write prices under their billing names, in the
// base entry, its context tiers and its time windows.
func TestChannelProcessingPricesRoundTrip(t *testing.T) {
	t.Parallel()
	const raw = `{"gpt-6-sol":{"ratio":1,"completion_ratio":5,"cache_write_12h_ratio":2.5,
		"tiers":[{"ratio":2,"input_token_threshold":272001,"cache_write_12h_ratio":5}],
		"service_tiers":{" Fast ":{"multiplier":2,"cached_input_multiplier":1.5},"ultrafast":{"multiplier":3,"changes_at":" 2027-03-01T08:00:00Z ","changed_multiplier":6}},
		"time_windows":[{"timezone":"UTC","ranges":[{"start":"00:00","end":"06:00"}],"overlay":{"cache_write_12h_ratio":2,"service_tiers":{"flex":{"multiplier":0.5}}}}]},
		"tiers-only":{"service_tiers":{"flex":{"multiplier":0.4}}}}`
	var configs map[string]ModelConfigLocal
	require.NoError(t, json.Unmarshal([]byte(raw), &configs))
	channel := &Channel{Id: 1}
	require.NoError(t, channel.SetModelPriceConfigs(configs))
	stored := channel.GetModelPriceConfigs()

	entry := stored["gpt-6-sol"]
	require.Equal(t, map[string]ServiceTierPricingLocal{
		"priority":  {Multiplier: 2, CachedInputMultiplier: 1.5},
		"ultrafast": {Multiplier: 3, ChangesAt: "2027-03-01T08:00:00Z", ChangedMultiplier: 6},
	}, entry.ServiceTiers)
	require.InDelta(t, 2.5, entry.CacheWrite12hRatio, 0)
	require.InDelta(t, 5, entry.Tiers[0].CacheWrite12hRatio, 0)
	require.InDelta(t, 2, entry.TimeWindows[0].Overlay.CacheWrite12hRatio, 0)
	require.Equal(t, map[string]ServiceTierPricingLocal{"flex": {Multiplier: .5}}, entry.TimeWindows[0].Overlay.ServiceTiers)
	require.Equal(t, map[string]ServiceTierPricingLocal{"flex": {Multiplier: .4}}, stored["tiers-only"].ServiceTiers)
}

// TestChannelProcessingPricesValidation proves that a price that is not finite and
// positive, a tier without its own price and an incomplete price change are refused
// wherever they appear.
func TestChannelProcessingPricesValidation(t *testing.T) {
	t.Parallel()
	tier := func(name string, pricing ServiceTierPricingLocal) map[string]ServiceTierPricingLocal {
		return map[string]ServiceTierPricingLocal{name: pricing}
	}
	many := map[string]ServiceTierPricingLocal{}
	for i := range maxServiceTiersLocal + 1 {
		many["tier-"+string(rune('a'+i))] = ServiceTierPricingLocal{Multiplier: 1}
	}
	for name, tc := range map[string]struct {
		cfg   ModelConfigLocal
		wants string
	}{
		"zero multiplier":        {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{})}, "multiplier must be a positive number"},
		"negative multiplier":    {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: -1})}, "multiplier must be a positive number"},
		"infinite multiplier":    {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: math.Inf(1)})}, "multiplier must be a positive number"},
		"undefined multiplier":   {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: math.NaN()})}, "multiplier must be a positive number"},
		"negative cache":         {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: 2, CachedInputMultiplier: -1})}, "cached_input_multiplier"},
		"negative context cache": {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: 2, ContextCachedInputMultiplier: -1})}, "context_cached_input_multiplier"},
		"change without a date":  {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: 2, ChangedMultiplier: 3})}, "changes_at"},
		"change without a price": {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: 2, ChangesAt: "2027-03-01T08:00:00Z"})}, "changed_multiplier"},
		"change with a bad date": {ModelConfigLocal{ServiceTiers: tier("fast", ServiceTierPricingLocal{Multiplier: 2, ChangesAt: "tomorrow", ChangedMultiplier: 3})}, "RFC 3339"},
		"standard tier":          {ModelConfigLocal{ServiceTiers: tier("Default", ServiceTierPricingLocal{Multiplier: 1})}, "standard price"},
		"auto tier":              {ModelConfigLocal{ServiceTiers: tier("auto", ServiceTierPricingLocal{Multiplier: 1})}, "auto"},
		"empty tier":             {ModelConfigLocal{ServiceTiers: tier(" ", ServiceTierPricingLocal{Multiplier: 1})}, "cannot be empty"},
		"one tier twice": {ModelConfigLocal{ServiceTiers: map[string]ServiceTierPricingLocal{
			"fast": {Multiplier: 2}, "priority": {Multiplier: 3}}}, "priced twice"},
		"too many tiers":       {ModelConfigLocal{ServiceTiers: many}, "at most"},
		"negative write":       {ModelConfigLocal{CacheWrite12hRatio: -1}, "cache_write_12h_ratio"},
		"infinite write":       {ModelConfigLocal{CacheWrite12hRatio: math.Inf(1)}, "cache_write_12h_ratio"},
		"undefined write":      {ModelConfigLocal{CacheWrite12hRatio: math.NaN()}, "cache_write_12h_ratio"},
		"negative tier write":  {ModelConfigLocal{Tiers: []ModelRatioTierLocal{{Ratio: 2, InputTokenThreshold: 10, CacheWrite12hRatio: -1}}}, "cache_write_12h_ratio"},
		"undefined tier write": {ModelConfigLocal{Tiers: []ModelRatioTierLocal{{Ratio: 2, InputTokenThreshold: 10, CacheWrite12hRatio: math.NaN()}}}, "cache_write_12h_ratio"},
	} {
		tc.cfg.Ratio = 1
		err := (&Channel{Id: 1}).SetModelPriceConfigs(map[string]ModelConfigLocal{"m": tc.cfg})
		require.ErrorContains(t, err, tc.wants, name)
		if len(tc.cfg.Tiers) > 0 {
			continue
		}
		overlay := tc.cfg
		err = (&Channel{Id: 1}).SetModelPriceConfigs(map[string]ModelConfigLocal{"m": {Ratio: 1, TimeWindows: []TimeWindowLocal{{
			TimeZone: "UTC", Ranges: []ClockRangeLocal{{Start: "00:00", End: "06:00"}}, Overlay: overlay}}}})
		require.ErrorContains(t, err, tc.wants, "%s in a time window", name)
	}
}
