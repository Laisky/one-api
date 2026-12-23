package pricing

import (
	"iter"
	"maps"
	"sort"
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

const (
	// DefaultAudioPromptRatio is used when no audio configuration is published for a model.
	DefaultAudioPromptRatio = 16.0
	// DefaultAudioCompletionRatio is used when audio completion pricing metadata is absent.
	DefaultAudioCompletionRatio = 2.0
	// DefaultAudioPromptTokensPerSecond is used when models omit explicit duration pricing metadata.
	DefaultAudioPromptTokensPerSecond = 10.0
)

// entryName returns the name under which a channel prices a model. Parameters:
// modelName is the billed model, entries are the channel's prices by name, and provider
// is the pricing adaptor, which may be nil. Returns: modelName when the channel has an
// entry for it, else the name of the provider's published price.
func entryName[T any](modelName string, entries map[string]T, provider adaptor.Adaptor) string {
	if _, own := entries[modelName]; own {
		return modelName
	}
	return adaptor.TariffModelName(provider, modelName)
}

// TariffModelName returns the name under which the prices of a channel and its provider
// are found, which differs from the billed name only where the provider declares it
// (adaptor.TariffNamePolicy). Parameters: modelName is the billed model, channelConfigs
// are the channel's prices and provider is the pricing adaptor, which may be nil.
// Returns: the name.
func TariffModelName(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) string {
	return entryName(modelName, channelConfigs, provider)
}

// ResolveModelConfig returns the effective model configuration by applying
// channel overrides first, then adaptor defaults, then global fallbacks.
// A model the provider declares operator-tariff-only resolves from channel
// overrides alone. A channel entry that inherits the provider's base ratio
// also inherits its tiers, time windows and embedding block
// (InheritProviderSchedule). The returned configuration is a clone callers
// can mutate.
func ResolveModelConfig(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (adaptor.ModelConfig, bool) {
	return resolveModelConfig(modelName, channelConfigs, provider, at, ApplyTimeWindow)
}

// resolveModelConfig implements ResolveModelConfig. Parameters: modelName,
// channelConfigs, provider and at select the configuration, and apply is the
// time-window step (ApplyTimeWindow, or withoutTimeWindow for the unwindowed
// schedule). Returns: the configuration and whether any layer knows the model.
func resolveModelConfig(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) (adaptor.ModelConfig, bool) {
	modelName = entryName(modelName, channelConfigs, provider)
	if local, ok := channelConfigs[modelName]; ok {
		return resolveChannelEntry(convertLocalModelConfig(local), modelName, provider, at, apply), true
	}
	if !providerTariffEligible(provider, modelName) {
		return adaptor.ModelConfig{}, false
	}
	return resolveProviderModelConfig(modelName, provider, at, apply)
}

// ResolveModelMetadata returns the provider-default, then global, configuration
// for non-tariff metadata such as context length and output-token bounds. It
// deliberately ignores adaptor.OperatorTariffPolicy: a model's published limits
// remain valid conservative admission bounds even where its price must come
// from the operator. Parameters: modelName is the mapped model, provider the
// pricing adaptor (nil allowed) and at the request time. Returns: a clone and
// whether any layer knows the model. Callers must never price from the result.
func ResolveModelMetadata(modelName string, provider adaptor.Adaptor, at time.Time) (adaptor.ModelConfig, bool) {
	return resolveProviderModelConfig(modelName, provider, at, ApplyTimeWindow)
}

// resolveProviderModelConfig applies the provider-default and global layers.
// Parameters: modelName, provider and at select the configuration, and apply
// is the time-window step. Returns: a clone with apply's window step taken and
// whether either layer knows the model.
func resolveProviderModelConfig(modelName string, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) (adaptor.ModelConfig, bool) {
	modelName = adaptor.TariffModelName(provider, modelName)
	if provider != nil {
		if cfg, ok := provider.GetDefaultModelPricing()[modelName]; ok {
			return apply(cfg.Clone(), at), true
		}
	}
	if cfg, ok := GetGlobalModelConfig(modelName); ok {
		return apply(cfg, at), true
	}
	return adaptor.ModelConfig{}, false
}

// providerTariffEligible reports whether layers below the channel override may
// price modelName. Parameters: provider is the pricing adaptor (nil allowed) and
// modelName is the billed model. Returns: false when the provider declares, via
// adaptor.OperatorTariffPolicy, that only an operator tariff can price the model;
// its own defaults and the global catalog (another provider's tariff) are then skipped.
func providerTariffEligible(provider adaptor.Adaptor, modelName string) bool {
	return !adaptor.RequiresOperatorTariff(provider, modelName)
}

// tariffLayers yields every configuration that can price modelName, in order of
// precedence: the channel's own entry, the provider's default and the global catalog.
// The last two are left out for a model that only an operator can price. Parameters: at
// selects the time window, which each configuration has applied. Every one is a private copy.
func tariffLayers(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) iter.Seq[adaptor.ModelConfig] {
	return func(yield func(adaptor.ModelConfig) bool) {
		if local, ok := channelConfigs[modelName]; ok && !yield(ApplyTimeWindow(convertLocalModelConfig(local), at)) {
			return
		}
		if !providerTariffEligible(provider, modelName) {
			return
		}
		if provider != nil {
			if cfg, ok := provider.GetDefaultModelPricing()[modelName]; ok && !yield(ApplyTimeWindow(cfg.Clone(), at)) {
				return
			}
		}
		if cfg, ok := GetGlobalModelConfig(modelName); ok {
			yield(ApplyTimeWindow(cfg, at))
		}
	}
}

// ResolveAudioPricing returns the audio prices of the first tariff layer that has any
// (tariffLayers), as a private copy, and whether there are some.
func ResolveAudioPricing(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (*adaptor.AudioPricingConfig, bool) {
	for cfg := range tariffLayers(entryName(modelName, channelConfigs, provider), channelConfigs, provider, at) {
		if cfg.Audio.HasData() {
			return cfg.Audio, true
		}
	}
	return nil, false
}

// ConvertLocalServiceTiers converts a channel entry's processing-tier prices into
// adaptor form. Parameters: local is the persisted map. Returns: a new map, or nil
// when the entry states none and therefore inherits the provider's.
func ConvertLocalServiceTiers(local map[string]model.ServiceTierPricingLocal) map[string]adaptor.ServiceTierPricing {
	if len(local) == 0 {
		return nil
	}
	tiers := make(map[string]adaptor.ServiceTierPricing, len(local))
	for name, tier := range local {
		tiers[adaptor.CanonicalServiceTier(name)] = adaptor.ServiceTierPricing(tier)
	}
	return tiers
}

// convertLocalModelConfig converts a persisted channel entry, including its media
// prices and time windows. Parameters: local is the entry. Returns: the adaptor
// configuration, sharing no mutable state with local.
func convertLocalModelConfig(local model.ModelConfigLocal) adaptor.ModelConfig {
	cfg := convertLocalModelConfigRatioOnly(local)
	cfg.ContextLength = local.ContextLength
	cfg.PerCall = (*adaptor.PerCallPricingConfig)(local.PerCall).Clone()
	cfg.PerPage = (*adaptor.PerPagePricingConfig)(local.PerPage).Clone()
	cfg.Audio = (*adaptor.AudioPricingConfig)(local.Audio).Clone()
	cfg.Video = convertLocalVideo(local.Video)
	cfg.Image = convertLocalImage(local.Image)
	return cfg
}

// convertLocalVideo converts a persisted video price, nil for nil.
func convertLocalVideo(local *model.VideoPricingLocal) *adaptor.VideoPricingConfig {
	if local == nil {
		return nil
	}
	return &adaptor.VideoPricingConfig{
		PerSecondUsd:          local.PerSecondUsd,
		InputImageUsd:         local.InputImageUsd,
		BaseResolution:        local.BaseResolution,
		OutputTokenRatio:      local.OutputTokenRatio,
		ResolutionMultipliers: cloneMultipliers(local.ResolutionMultipliers),
	}
}

// convertLocalImage converts a persisted image price, nil for nil.
func convertLocalImage(local *model.ImagePricingLocal) *adaptor.ImagePricingConfig {
	if local == nil {
		return nil
	}
	cfg := &adaptor.ImagePricingConfig{
		PricePerImageUsd: local.PricePerImageUsd,
		PromptRatio:      local.PromptRatio,
		DefaultSize:      local.DefaultSize,
		DefaultQuality:   local.DefaultQuality,
		PromptTokenLimit: local.PromptTokenLimit,
		MinImages:        local.MinImages,
		MaxImages:        local.MaxImages,

		SizeMultipliers:    cloneMultipliers(local.SizeMultipliers),
		QualityMultipliers: cloneMultipliers(local.QualityMultipliers),
	}
	if len(local.QualitySizeMultipliers) > 0 {
		cfg.QualitySizeMultipliers = make(map[string]map[string]float64, len(local.QualitySizeMultipliers))
		for quality, sizes := range local.QualitySizeMultipliers {
			// An empty table stays present, so that it still names its quality.
			cfg.QualitySizeMultipliers[quality] = maps.Collect(maps.All(sizes))
		}
	}
	return cfg
}

// cloneMultipliers returns a copy of a multiplier table, nil for an empty one.
func cloneMultipliers(table map[string]float64) map[string]float64 {
	if len(table) == 0 {
		return nil
	}
	return maps.Clone(table)
}

// convertLocalTimeWindows converts channel-scoped time-window pricing overlays into adaptor form.
// Parameters: local is the persisted ordered window list.
// Returns: a deep-converted adaptor window list preserving order.
func convertLocalTimeWindows(local []model.TimeWindowLocal) []adaptor.TimeWindow {
	if len(local) == 0 {
		return nil
	}
	windows := make([]adaptor.TimeWindow, 0, len(local))
	for _, window := range local {
		ranges := make([]adaptor.ClockRange, 0, len(window.Ranges))
		for _, clockRange := range window.Ranges {
			ranges = append(ranges, adaptor.ClockRange{
				Start: clockRange.Start,
				End:   clockRange.End,
			})
		}
		windows = append(windows, adaptor.TimeWindow{
			Name:       window.Name,
			TimeZone:   window.TimeZone,
			Ranges:     ranges,
			DaysOfWeek: append([]int(nil), window.DaysOfWeek...),
			DateFrom:   window.DateFrom,
			DateTo:     window.DateTo,
			Overlay:    convertLocalModelConfig(window.Overlay),
		})
	}
	return windows
}

// withoutTimeWindow is the window step of an unwindowed resolution.
// Parameters: cfg is the resolved schedule and the time is ignored. Returns:
// cfg unchanged, its time windows still attached.
func withoutTimeWindow(cfg adaptor.ModelConfig, _ time.Time) adaptor.ModelConfig {
	return cfg
}

// ResolveModelConfigRatioOnly is ResolveModelConfig without the image, audio and video
// prices, for paths that bill tokens only.
func ResolveModelConfigRatioOnly(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (adaptor.ModelConfig, bool) {
	modelName = entryName(modelName, channelConfigs, provider)
	if local, ok := channelConfigs[modelName]; ok {
		return resolveChannelEntry(convertLocalModelConfigRatioOnly(local), modelName, provider, at, ApplyTimeWindowRatioOnly), true
	}
	if !providerTariffEligible(provider, modelName) {
		return adaptor.ModelConfig{}, false
	}
	if provider != nil {
		if cfg, ok := provider.GetDefaultModelPricing()[modelName]; ok {
			return ApplyTimeWindowRatioOnly(tokenBillingConfig(cfg), at), true
		}
	}
	if cfg, ok := GetGlobalModelConfigRatioOnly(modelName); ok {
		return ApplyTimeWindowRatioOnly(cfg, at), true
	}
	return adaptor.ModelConfig{}, false
}

// convertLocalModelConfigRatioOnly converts a channel model config into the
// token-billing subset: token ratios, tiers, embedding prices, and time
// windows, without image, audio, or video metadata. Parameters: local is the
// persisted channel config. Returns: the adaptor config.
func convertLocalModelConfigRatioOnly(local model.ModelConfigLocal) adaptor.ModelConfig {
	cfg := adaptor.ModelConfig{
		Ratio:              local.Ratio,
		CompletionRatio:    local.CompletionRatio,
		CachedInputRatio:   local.CachedInputRatio,
		CacheWrite5mRatio:  local.CacheWrite5mRatio,
		CacheWrite1hRatio:  local.CacheWrite1hRatio,
		CacheWrite12hRatio: local.CacheWrite12hRatio,
		ServiceTiers:       ConvertLocalServiceTiers(local.ServiceTiers),
		MaxTokens:          local.MaxTokens,
	}
	if len(local.Tiers) > 0 {
		cfg.Tiers = make([]adaptor.ModelRatioTier, 0, len(local.Tiers))
		for _, t := range local.Tiers {
			cfg.Tiers = append(cfg.Tiers, adaptor.ModelRatioTier{
				Ratio:                t.Ratio,
				CompletionRatio:      t.CompletionRatio,
				CachedInputRatio:     t.CachedInputRatio,
				CacheWrite5mRatio:    t.CacheWrite5mRatio,
				CacheWrite1hRatio:    t.CacheWrite1hRatio,
				CacheWrite12hRatio:   t.CacheWrite12hRatio,
				InputTokenThreshold:  t.InputTokenThreshold,
				OutputTokenThreshold: t.OutputTokenThreshold,
			})
		}
		sort.Slice(cfg.Tiers, func(i, j int) bool {
			if cfg.Tiers[i].InputTokenThreshold == cfg.Tiers[j].InputTokenThreshold {
				return cfg.Tiers[i].OutputTokenThreshold < cfg.Tiers[j].OutputTokenThreshold
			}
			return cfg.Tiers[i].InputTokenThreshold < cfg.Tiers[j].InputTokenThreshold
		})
	}
	cfg.Embedding = (*adaptor.EmbeddingPricingConfig)(local.Embedding).Clone() // embedding prices are token prices
	cfg.TimeWindows = convertLocalTimeWindows(local.TimeWindows)
	return cfg
}
