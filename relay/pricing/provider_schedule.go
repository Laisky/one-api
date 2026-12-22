package pricing

import (
	"maps"
	"time"

	"github.com/Laisky/one-api/relay/adaptor"
)

// InheritProviderSchedule applies the provider-schedule inheritance rule to a
// channel entry before any time window is applied. An entry that inherits the
// provider's base input price (Ratio 0) inherits the provider's price schedule
// with it: the provider's tiers when the entry defines none, the provider's
// time windows when the entry defines none, and the provider's embedding
// (modality) prices when the entry has no embedding block. An entry that sets
// its own ratio is an explicit operator schedule and is returned unchanged.
// Inherited windows carry token prices, adjusted by the same rules as
// inherited tiers (see InheritProviderTiers), so a window never undercuts a
// price the entry states nor grants a cached-input discount it never set; they
// also carry the provider window's embedding overlay when the embedding block
// is inherited. Over an inherited embedding block, every input ratio the entry
// states (an own window's, an own tier's or an own window tier's) floors the
// inherited token modality prices while it applies, so no inherited modality
// price undercuts it (floorInheritedEmbeddingWindows,
// floorInheritedEmbeddingTiers). Parameters: entry is the channel config with
// its own windows unapplied; provider is the unwindowed provider-default (or
// global) schedule. Returns: the entry, carrying independent copies of the
// inherited tiers, windows and embedding block.
func InheritProviderSchedule(entry, provider adaptor.ModelConfig) adaptor.ModelConfig {
	if entry.Ratio != 0 {
		return entry
	}
	inheritEmbedding := entry.Embedding == nil
	if inheritEmbedding && provider.Embedding != nil && provider.Embedding.HasData() {
		entry.Embedding = provider.Embedding.Clone()
	}
	switch {
	case len(entry.TimeWindows) == 0 && len(provider.TimeWindows) > 0:
		windows := make([]adaptor.TimeWindow, 0, len(provider.TimeWindows))
		for _, window := range provider.TimeWindows {
			window = window.Clone()
			window.Overlay = inheritedWindowOverlay(entry, window.Overlay, inheritEmbedding)
			windows = append(windows, window)
		}
		entry.TimeWindows = windows
	case len(entry.TimeWindows) > 0 && inheritEmbedding && entry.Embedding != nil:
		entry.TimeWindows = floorInheritedEmbeddingWindows(entry.TimeWindows, entry.Embedding, entry.Tiers)
	}
	if inheritEmbedding && entry.Embedding != nil && len(entry.Tiers) > 0 {
		entry.Tiers = floorInheritedEmbeddingTiers(entry.Tiers, entry.Embedding, nil)
	}
	return InheritProviderTiers(entry, provider)
}

// inheritedWindowOverlay returns the overlay an inherited provider window
// applies to entry. Parameters: entry is the channel config with its own tiers
// unadjusted, overlay the provider window's sparse overlay, and
// inheritEmbedding reports whether the entry inherits the provider's embedding
// block. Returns: the window's input ratio, its other token prices adjusted by
// inheritedTierPrice, its tiers adjusted by InheritProviderTiers unless the
// entry defines its own tiers, and a copy of its embedding overlay when the
// embedding block is inherited, so an inherited block follows the provider's
// window prices. When the entry's own tiers apply inside the window over an
// inherited block, the overlay carries copies of them whose embedding overlays
// floor the window's inherited block (floorInheritedEmbeddingTiers).
func inheritedWindowOverlay(entry, overlay adaptor.ModelConfig, inheritEmbedding bool) adaptor.ModelConfig {
	inherited := adaptor.ModelConfig{
		Ratio:              overlay.Ratio,
		CompletionRatio:    inheritedTierPrice(entry.CompletionRatio, overlay.CompletionRatio, true),
		CachedInputRatio:   inheritedTierPrice(entry.CachedInputRatio, overlay.CachedInputRatio, false),
		CacheWrite5mRatio:  inheritedTierPrice(entry.CacheWrite5mRatio, overlay.CacheWrite5mRatio, true),
		CacheWrite1hRatio:  inheritedTierPrice(entry.CacheWrite1hRatio, overlay.CacheWrite1hRatio, true),
		CacheWrite12hRatio: inheritedTierPrice(entry.CacheWrite12hRatio, overlay.CacheWrite12hRatio, true),
	}
	if len(entry.ServiceTiers) == 0 {
		inherited.ServiceTiers = maps.Clone(overlay.ServiceTiers)
	}
	if inheritEmbedding && overlay.Embedding != nil {
		inherited.Embedding = overlay.Embedding.Clone()
	}
	switch {
	case len(entry.Tiers) == 0:
		inherited.Tiers = InheritProviderTiers(entry, adaptor.ModelConfig{Tiers: overlay.Tiers}).Tiers
	case inheritEmbedding:
		if block := mergeEmbeddingPricing(entry.Embedding, overlay.Embedding); block != nil {
			inherited.Tiers = floorInheritedEmbeddingTiers(entry.Tiers, block, nil)
		}
	}
	return inherited
}

// floorInheritedEmbeddingWindows applies the entry-stated price rule to an
// entry's own windows over an inherited embedding block. A window that states
// an input ratio bills each inherited token modality price at the higher of
// the provider's price and that ratio, so the inherited block never undercuts
// the window's input price. The tiers that apply inside a window (its own, or
// else the entry's own tiers) are entry-stated too, so the window carries
// copies of them that floor the inherited block at their input ratios
// (floorInheritedEmbeddingTiers). Modality prices the window's own embedding
// overlay states are kept as stated. Parameters: windows are the entry's own
// windows, inherited is the inherited embedding block (non-nil) and tiers are
// the entry's own tiers (nil when it inherits the provider's). Returns:
// independent window copies.
func floorInheritedEmbeddingWindows(windows []adaptor.TimeWindow, inherited *adaptor.EmbeddingPricingConfig, tiers []adaptor.ModelRatioTier) []adaptor.TimeWindow {
	floored := make([]adaptor.TimeWindow, 0, len(windows))
	for _, window := range windows {
		window = window.Clone()
		stated := window.Overlay.Embedding
		if window.Overlay.Ratio > 0 {
			window.Overlay.Embedding = mergeEmbeddingPricing(embeddingTokenPriceFloor(inherited, window.Overlay.Ratio), stated)
		}
		windowTiers := window.Overlay.Tiers
		if len(windowTiers) == 0 {
			windowTiers = tiers
		}
		if len(windowTiers) > 0 {
			window.Overlay.Tiers = floorInheritedEmbeddingTiers(windowTiers, inherited, stated)
		}
		floored = append(floored, window)
	}
	return floored
}

// floorInheritedEmbeddingTiers applies the entry-stated price rule to tiers an
// entry states over an inherited embedding block: each tier that states an
// input ratio carries an embedding overlay billing every inherited token
// modality price at the higher of the inherited price and that ratio while the
// tier applies. A tier without a ratio keeps the earlier tier's input price
// and so its overlay. Modality prices in stated (a window's own embedding
// overlay) and in the tier's own overlay are kept as stated. Parameters: tiers
// are the entry-stated tiers in billing order, inherited is the inherited
// block (non-nil) the tiers apply over and stated is the sparse overlay of
// modality prices the entry states there (nil when none). Returns: independent
// tier copies.
func floorInheritedEmbeddingTiers(tiers []adaptor.ModelRatioTier, inherited, stated *adaptor.EmbeddingPricingConfig) []adaptor.ModelRatioTier {
	floored := make([]adaptor.ModelRatioTier, 0, len(tiers))
	for _, tier := range tiers {
		if tier.Ratio > 0 {
			tier.Embedding = mergeEmbeddingPricing(mergeEmbeddingPricing(embeddingTokenPriceFloor(inherited, tier.Ratio), stated), tier.Embedding)
		} else {
			tier.Embedding = tier.Embedding.Clone()
		}
		floored = append(floored, tier)
	}
	return floored
}

// embeddingTokenPriceFloor returns a copy of cfg whose priced token modalities
// bill at least floor. Parameters: cfg is a non-nil embedding block and floor
// the input ratio a window or tier states. Returns: the copy; a modality without a
// price keeps following the text (and then the input) price, and per-unit
// prices are unchanged.
func embeddingTokenPriceFloor(cfg *adaptor.EmbeddingPricingConfig, floor float64) *adaptor.EmbeddingPricingConfig {
	floored := cfg.Clone()
	for _, price := range []*float64{&floored.TextTokenRatio, &floored.ImageTokenRatio, &floored.AudioTokenRatio, &floored.VideoTokenRatio, &floored.DocumentTokenRatio} {
		if *price > 0 {
			*price = max(*price, floor)
		}
	}
	return floored
}

// InheritProviderTiers applies the tier half of the provider-schedule rule.
// An entry that inherits the provider's base input price (Ratio 0) and
// defines no tiers of its own inherits the provider's tiers, so a
// metadata-only entry keeps the provider's long-context prices. An entry that
// sets its own ratio or tiers is returned unchanged. Inside an inherited tier
// a price the entry states is never undercut by the provider tier: completion
// ratio and cache prices bill the higher of the two, a completion ratio or
// cache-write price the entry omits follows the provider tier, and a
// cached-input price it omits bills at the tier input price, as the entry does
// below the first threshold. Parameters: entry is the channel config; provider
// supplies the tiers. Returns: the entry, carrying an independent tier copy.
func InheritProviderTiers(entry, provider adaptor.ModelConfig) adaptor.ModelConfig {
	if entry.Ratio != 0 || len(entry.Tiers) > 0 || len(provider.Tiers) == 0 {
		return entry
	}
	tiers := make([]adaptor.ModelRatioTier, 0, len(provider.Tiers))
	for _, tier := range provider.Tiers {
		tier.CompletionRatio = inheritedTierPrice(entry.CompletionRatio, tier.CompletionRatio, true)
		tier.CachedInputRatio = inheritedTierPrice(entry.CachedInputRatio, tier.CachedInputRatio, false)
		tier.CacheWrite5mRatio = inheritedTierPrice(entry.CacheWrite5mRatio, tier.CacheWrite5mRatio, true)
		tier.CacheWrite1hRatio = inheritedTierPrice(entry.CacheWrite1hRatio, tier.CacheWrite1hRatio, true)
		tier.CacheWrite12hRatio = inheritedTierPrice(entry.CacheWrite12hRatio, tier.CacheWrite12hRatio, true)
		tiers = append(tiers, tier)
	}
	entry.Tiers = tiers
	return entry
}

// inheritedTierPrice returns one price field of an inherited provider tier or
// window. Parameters: entry is the channel entry's own value (0 when omitted,
// negative when free), provider is the provider's value (0 when it keeps the
// earlier value), and keepOmitted reports whether an omitted entry value
// follows the provider (completion ratio, cache writes) instead of billing at
// the input price (cached input, whose provider price is a discount the entry
// never granted). Returns: 0 to keep the entry's or an earlier value,
// otherwise the conservative value.
func inheritedTierPrice(entry, provider float64, keepOmitted bool) float64 {
	switch {
	case provider == 0:
		return 0
	case entry == 0:
		if keepOmitted {
			return provider
		}
		return 0
	default:
		return max(entry, provider)
	}
}

// resolveChannelEntry applies the provider-schedule inheritance rule to a
// channel entry and then its active time window. The entry's base ratio
// decides: an entry that omits it inherits the provider's tiers (and windows,
// when it defines none) and, without an embedding block of its own, the
// provider's embedding block, and its own windows then overlay that schedule
// exactly as provider windows overlay the provider's, so an operator window
// that only reprices the base keeps the inherited tiers (the higher reading).
// Every entry, whatever its base ratio, bills a cache-write price it omits by
// the provider's write rule (providerCacheWriteFloor): no lower than the
// provider's write/input multiplier applied to the input price in force.
// Processing-tier and location multipliers scale whatever price is in force, so
// an entry that omits them inherits the provider's (inheritProcessingMultipliers).
// Parameters: cfg is the converted entry with its windows unapplied,
// modelName and provider select the provider schedule, at is the request time
// and apply merges the active window (full or ratio-only). Returns: the
// request-time entry. A nil provider means a request-free layer-1 check,
// which never inherits, and an operator-tariff-only model never borrows a
// provider schedule: it takes only the multiples the provider publishes for it
// (adaptor.OperatorTariffMultiples), which scale the operator's own price.
func resolveChannelEntry(cfg adaptor.ModelConfig, modelName string, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) adaptor.ModelConfig {
	if provider == nil {
		return apply(cfg, at)
	}
	if !providerTariffEligible(provider, modelName) {
		return apply(inheritProcessingMultipliers(cfg, adaptor.ModelConfig{ServiceTiers: adaptor.OperatorTariffMultiples(provider, modelName)}), at)
	}
	if published, found := providerPublishedConfig(modelName, provider); found {
		writes := providerCacheWriteFloor(cfg, published)
		cfg = writes.applyOwnSchedule(cfg)
		if schedule, inherits := providerSchedule(published); inherits && cfg.Ratio == 0 {
			cfg = InheritProviderSchedule(cfg, schedule)
		}
		cfg = writes.applyBase(cfg)
		cfg = inheritProcessingMultipliers(cfg, published)
	}
	return apply(cfg, at)
}

// inheritProcessingMultipliers gives an entry that states no processing-tier
// (or inference-location) multipliers the provider's published ones, which then
// apply to the entry's own price: the provider charges the operator more for that
// processing whatever the operator's standard price is. Parameters: entry is the
// channel entry and published the provider's configuration. Returns: the entry
// with independent copies of the inherited maps.
func inheritProcessingMultipliers(entry, published adaptor.ModelConfig) adaptor.ModelConfig {
	if len(entry.ServiceTiers) == 0 {
		entry.ServiceTiers = maps.Clone(published.ServiceTiers)
	}
	if len(entry.GeoMultipliers) == 0 {
		entry.GeoMultipliers = maps.Clone(published.GeoMultipliers)
	}
	return entry
}

// providerPublishedConfig returns the unwindowed token configuration layers 2
// and 3 publish for modelName: the provider's default entry, else the global
// catalog's. Parameters: modelName is the billed model and provider is
// non-nil. Returns: the configuration, which the caller must not mutate, and
// whether either layer knows the model.
func providerPublishedConfig(modelName string, provider adaptor.Adaptor) (adaptor.ModelConfig, bool) {
	cfg, found := provider.GetDefaultModelPricing()[modelName]
	if !found {
		cfg, found = GetGlobalModelConfigRatioOnly(modelName)
	}
	return cfg, found
}

// providerSchedule returns the price schedule a channel entry that omits its
// base ratio inherits from the published configuration: the base scalars,
// tiers, time windows and embedding (modality) prices. Parameters: published
// is providerPublishedConfig's result. Returns: the schedule and whether it
// has tiers, windows or an embedding block to inherit.
func providerSchedule(published adaptor.ModelConfig) (adaptor.ModelConfig, bool) {
	hasEmbedding := published.Embedding != nil && published.Embedding.HasData()
	if len(published.Tiers) == 0 && len(published.TimeWindows) == 0 && !hasEmbedding {
		return adaptor.ModelConfig{}, false
	}
	return adaptor.ModelConfig{Ratio: published.Ratio, CompletionRatio: published.CompletionRatio, Tiers: published.Tiers,
		TimeWindows: published.TimeWindows, Embedding: published.Embedding}, true
}
