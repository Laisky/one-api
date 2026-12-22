package pricing

import (
	"slices"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// cacheWriteBucket selects one cache-write price field (5-minute, 1-hour or
// 12-hour) on a model config and on a tier.
type cacheWriteBucket struct {
	// config returns the bucket's field of a model config.
	config func(*adaptor.ModelConfig) *float64
	// tier returns the bucket's field of a tier.
	tier func(*adaptor.ModelRatioTier) *float64
}

// cacheWriteBuckets lists the 5-minute, 1-hour and 12-hour cache-write buckets,
// in the index order of omittedCacheWriteFloor's arrays.
var cacheWriteBuckets = [3]cacheWriteBucket{
	{config: func(c *adaptor.ModelConfig) *float64 { return &c.CacheWrite5mRatio },
		tier: func(t *adaptor.ModelRatioTier) *float64 { return &t.CacheWrite5mRatio }},
	{config: func(c *adaptor.ModelConfig) *float64 { return &c.CacheWrite1hRatio },
		tier: func(t *adaptor.ModelRatioTier) *float64 { return &t.CacheWrite1hRatio }},
	{config: func(c *adaptor.ModelConfig) *float64 { return &c.CacheWrite12hRatio },
		tier: func(t *adaptor.ModelRatioTier) *float64 { return &t.CacheWrite12hRatio }},
}

// omittedCacheWriteFloor is the provider write rule for the cache-write
// prices a channel entry omits. For each bucket, multiplier is the provider's
// published write price divided by its input price, and published is the
// provider's write price itself; a zero multiplier leaves the bucket as the
// entry configures it.
type omittedCacheWriteFloor struct {
	multiplier, published [len(cacheWriteBuckets)]float64
}

// providerCacheWriteFloor returns the write rule for a channel entry's
// omitted cache-write prices. A bucket is priced only when the provider (or
// global) layer publishes a write price above its input price, as Anthropic
// does (5-minute writes 1.25x input, 1-hour writes 2x), and the entry states
// no price for that bucket anywhere (base, tiers, windows or window tiers):
// an entry that states any write price for a bucket keeps its own write
// schedule, and a provider whose write price is at or below input changes
// nothing. Parameters: entry is the converted channel entry before inheritance
// and published the provider's unwindowed configuration. Returns: the rule.
func providerCacheWriteFloor(entry, published adaptor.ModelConfig) omittedCacheWriteFloor {
	var floor omittedCacheWriteFloor
	if !(published.Ratio > 0) {
		return floor
	}
	for i, bucket := range cacheWriteBuckets {
		write := *bucket.config(&published)
		if write > published.Ratio && !statesCacheWrite(entry, bucket) {
			floor.multiplier[i], floor.published[i] = write/published.Ratio, write
		}
	}
	return floor
}

// statesCacheWrite reports whether a channel entry states a price for one
// cache-write bucket anywhere in its schedule. Parameters: entry is the
// converted channel entry and bucket the field. Returns: true when the base,
// a tier, a window overlay or a window tier sets the field.
func statesCacheWrite(entry adaptor.ModelConfig, bucket cacheWriteBucket) bool {
	if *bucket.config(&entry) != 0 || tiersStateCacheWrite(entry.Tiers, bucket) {
		return true
	}
	for i := range entry.TimeWindows {
		overlay := &entry.TimeWindows[i].Overlay
		if *bucket.config(overlay) != 0 || tiersStateCacheWrite(overlay.Tiers, bucket) {
			return true
		}
	}
	return false
}

// EntryStatesCacheWrites reports which cache-write buckets a channel entry
// prices itself anywhere in its schedule (base, tiers, windows or window
// tiers); the provider's write rule fills only the buckets it omits.
// Parameters: local is the persisted channel entry. Returns: whether the
// entry states a 5-minute, a 1-hour and a 12-hour write price.
func EntryStatesCacheWrites(local model.ModelConfigLocal) (write5m, write1h, write12h bool) {
	cfg := convertLocalModelConfigRatioOnly(local)
	return statesCacheWrite(cfg, cacheWriteBuckets[0]), statesCacheWrite(cfg, cacheWriteBuckets[1]), statesCacheWrite(cfg, cacheWriteBuckets[2])
}

// tiersStateCacheWrite reports whether any tier sets one cache-write field.
// Parameters: tiers are the tiers and bucket the field. Returns: true when one does.
func tiersStateCacheWrite(tiers []adaptor.ModelRatioTier, bucket cacheWriteBucket) bool {
	for i := range tiers {
		if *bucket.tier(&tiers[i]) != 0 {
			return true
		}
	}
	return false
}

// applied reports whether the rule prices any bucket.
// Returns: true when at least one multiplier is set.
func (f omittedCacheWriteFloor) applied() bool {
	return slices.ContainsFunc(f.multiplier[:], func(multiplier float64) bool { return multiplier > 0 })
}

// applyOwnSchedule prices the omitted writes of the input prices the entry
// states in its own tiers and windows: each own tier, window overlay and
// window tier that states an input ratio bills an omitted write at that ratio
// times the provider's multiplier, so a write never bills below the input
// price in force; a tier or overlay without a ratio keeps the earlier input
// and write prices. It runs before inheritance, so inherited provider tiers
// and windows keep the provider's own write prices. Parameters: entry is the
// converted channel entry. Returns: the entry with independent copies of its
// tiers and windows.
func (f omittedCacheWriteFloor) applyOwnSchedule(entry adaptor.ModelConfig) adaptor.ModelConfig {
	if !f.applied() {
		return entry
	}
	entry.Tiers = f.applyTiers(entry.Tiers)
	if len(entry.TimeWindows) > 0 {
		windows := make([]adaptor.TimeWindow, 0, len(entry.TimeWindows))
		for _, window := range entry.TimeWindows {
			window = window.Clone()
			f.applyStatedInput(&window.Overlay, window.Overlay.Ratio)
			window.Overlay.Tiers = f.applyTiers(window.Overlay.Tiers)
			windows = append(windows, window)
		}
		entry.TimeWindows = windows
	}
	return entry
}

// applyTiers returns copies of tiers whose omitted write prices bill at the
// tier's stated input ratio times the provider's multiplier. Parameters:
// tiers are entry-stated tiers in billing order. Returns: the copies, or nil
// for no tiers.
func (f omittedCacheWriteFloor) applyTiers(tiers []adaptor.ModelRatioTier) []adaptor.ModelRatioTier {
	if len(tiers) == 0 {
		return tiers
	}
	priced := make([]adaptor.ModelRatioTier, 0, len(tiers))
	for _, tier := range tiers {
		tier.Embedding = tier.Embedding.Clone()
		if tier.Ratio > 0 {
			for i, bucket := range cacheWriteBuckets {
				if write := bucket.tier(&tier); *write == 0 && f.multiplier[i] > 0 {
					*write = tier.Ratio * f.multiplier[i]
				}
			}
		}
		priced = append(priced, tier)
	}
	return priced
}

// applyStatedInput prices cfg's omitted base write prices at a stated input
// ratio times the provider's multiplier. Parameters: cfg is an entry or
// window overlay and input its stated input ratio (no change when not
// positive). Returns: nothing; cfg is updated in place.
func (f omittedCacheWriteFloor) applyStatedInput(cfg *adaptor.ModelConfig, input float64) {
	if !(input > 0) {
		return
	}
	for i, bucket := range cacheWriteBuckets {
		if write := bucket.config(cfg); *write == 0 && f.multiplier[i] > 0 {
			*write = input * f.multiplier[i]
		}
	}
}

// applyBase prices the entry's omitted base write prices after inheritance:
// an entry that sets its own ratio bills them at that ratio times the
// provider's multiplier, and an entry that inherits the provider's base input
// price (Ratio 0) bills the provider's published write prices, exactly as an
// inherited tier bills an omitted write price. Parameters: entry is the
// resolved entry. Returns: the entry.
func (f omittedCacheWriteFloor) applyBase(entry adaptor.ModelConfig) adaptor.ModelConfig {
	if entry.Ratio != 0 {
		f.applyStatedInput(&entry, entry.Ratio)
		return entry
	}
	for i, bucket := range cacheWriteBuckets {
		if write := bucket.config(&entry); *write == 0 && f.multiplier[i] > 0 {
			*write = f.published[i]
		}
	}
	return entry
}
