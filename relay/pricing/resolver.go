package pricing

import (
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
	if channelConfigs != nil {
		if local, ok := channelConfigs[modelName]; ok {
			return resolveChannelEntry(convertLocalModelConfig(local), modelName, provider, at, apply), true
		}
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
		if defaults := provider.GetDefaultModelPricing(); defaults != nil {
			if cfg, ok := defaults[modelName]; ok {
				return apply(cloneModelConfig(cfg), at), true
			}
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

// ResolveAudioPricing resolves audio pricing metadata with three-layer precedence:
// channel overrides (when they include audio pricing), provider defaults, then global pricing.
// It returns nil when no audio metadata is defined in any layer.
func ResolveAudioPricing(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (*adaptor.AudioPricingConfig, bool) {
	return resolveAudioPricing(modelName, channelConfigs, provider, at, ApplyTimeWindow)
}

// resolveAudioPricing implements ResolveAudioPricing. Parameters: modelName,
// channelConfigs, provider and at select the tariff, and apply is the
// time-window step. Returns: a block the caller owns and whether one exists.
func resolveAudioPricing(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) (*adaptor.AudioPricingConfig, bool) {
	modelName = entryName(modelName, channelConfigs, provider)
	if channelConfigs != nil {
		if local, ok := channelConfigs[modelName]; ok {
			cfg := apply(convertLocalModelConfig(local), at)
			if cfg.Audio != nil && cfg.Audio.HasData() {
				return cfg.Audio.Clone(), true
			}
		}
	}
	if !providerTariffEligible(provider, modelName) {
		return nil, false
	}

	if provider != nil {
		if defaults := provider.GetDefaultModelPricing(); defaults != nil {
			if cfg, ok := defaults[modelName]; ok {
				cfg = apply(cloneModelConfig(cfg), at)
				if cfg.Audio != nil && cfg.Audio.HasData() {
					return cfg.Audio.Clone(), true
				}
			}
		}
	}

	if cfg, ok := GetGlobalModelConfig(modelName); ok {
		cfg = apply(cfg, at)
		if cfg.Audio != nil && cfg.Audio.HasData() {
			return cfg.Audio.Clone(), true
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
	cfg := adaptor.ModelConfig{
		Ratio:              local.Ratio,
		CompletionRatio:    local.CompletionRatio,
		CachedInputRatio:   local.CachedInputRatio,
		CacheWrite5mRatio:  local.CacheWrite5mRatio,
		CacheWrite1hRatio:  local.CacheWrite1hRatio,
		CacheWrite12hRatio: local.CacheWrite12hRatio,
		ServiceTiers:       ConvertLocalServiceTiers(local.ServiceTiers),
		MaxTokens:          local.MaxTokens,
		ContextLength:      local.ContextLength,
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
	if local.PerCall != nil {
		cfg.PerCall = &adaptor.PerCallPricingConfig{UsdPerThousandCalls: local.PerCall.UsdPerThousandCalls}
	}
	if local.PerPage != nil {
		cfg.PerPage = &adaptor.PerPagePricingConfig{UsdPerThousandPages: local.PerPage.UsdPerThousandPages}
	}
	if local.Video != nil {
		cfg.Video = convertLocalVideo(local.Video)
	}
	if local.Audio != nil {
		cfg.Audio = convertLocalAudio(local.Audio)
	}
	if local.Image != nil {
		cfg.Image = convertLocalImage(local.Image)
	}
	if local.Embedding != nil {
		cfg.Embedding = convertLocalEmbedding(local.Embedding)
	}
	if len(local.TimeWindows) > 0 {
		cfg.TimeWindows = convertLocalTimeWindows(local.TimeWindows)
	}
	return cfg
}

func convertLocalVideo(local *model.VideoPricingLocal) *adaptor.VideoPricingConfig {
	if local == nil {
		return nil
	}
	cfg := &adaptor.VideoPricingConfig{
		PerSecondUsd:     local.PerSecondUsd,
		InputImageUsd:    local.InputImageUsd,
		BaseResolution:   local.BaseResolution,
		OutputTokenRatio: local.OutputTokenRatio,
	}
	if len(local.ResolutionMultipliers) > 0 {
		cfg.ResolutionMultipliers = make(map[string]float64, len(local.ResolutionMultipliers))
		for k, v := range local.ResolutionMultipliers {
			cfg.ResolutionMultipliers[k] = v
		}
	}
	return cfg
}

func convertLocalAudio(local *model.AudioPricingLocal) *adaptor.AudioPricingConfig {
	if local == nil {
		return nil
	}
	return &adaptor.AudioPricingConfig{
		PromptRatio:               local.PromptRatio,
		CompletionRatio:           local.CompletionRatio,
		PromptTokensPerSecond:     local.PromptTokensPerSecond,
		CompletionTokensPerSecond: local.CompletionTokensPerSecond,
		UsdPerSecond:              local.UsdPerSecond,
		PausedUsdPerSecond:        local.PausedUsdPerSecond,
		VideoInputUsdPerSecond:    local.VideoInputUsdPerSecond,
		InputUnit:                 local.InputUnit,
		InputPriceUsd:             local.InputPriceUsd,
		InputPriceQuantity:        local.InputPriceQuantity,
		MinimumBillableSeconds:    local.MinimumBillableSeconds,
		BillingIncrementSeconds:   local.BillingIncrementSeconds,
		SpokenReplyTextFree:       local.SpokenReplyTextFree,
	}
}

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
	}
	if len(local.SizeMultipliers) > 0 {
		cfg.SizeMultipliers = make(map[string]float64, len(local.SizeMultipliers))
		for k, v := range local.SizeMultipliers {
			cfg.SizeMultipliers[k] = v
		}
	}
	if len(local.QualityMultipliers) > 0 {
		cfg.QualityMultipliers = make(map[string]float64, len(local.QualityMultipliers))
		for k, v := range local.QualityMultipliers {
			cfg.QualityMultipliers[k] = v
		}
	}
	if len(local.QualitySizeMultipliers) > 0 {
		cfg.QualitySizeMultipliers = make(map[string]map[string]float64, len(local.QualitySizeMultipliers))
		for quality, sizes := range local.QualitySizeMultipliers {
			inner := make(map[string]float64, len(sizes))
			for size, value := range sizes {
				inner[size] = value
			}
			cfg.QualitySizeMultipliers[quality] = inner
		}
	}
	return cfg
}

// convertLocalEmbedding converts the persisted local embedding pricing metadata into adaptor form.
func convertLocalEmbedding(local *model.EmbeddingPricingLocal) *adaptor.EmbeddingPricingConfig {
	if local == nil {
		return nil
	}
	return &adaptor.EmbeddingPricingConfig{
		TextTokenRatio:     local.TextTokenRatio,
		ImageTokenRatio:    local.ImageTokenRatio,
		AudioTokenRatio:    local.AudioTokenRatio,
		VideoTokenRatio:    local.VideoTokenRatio,
		DocumentTokenRatio: local.DocumentTokenRatio,
		UsdPerImage:        local.UsdPerImage,
		UsdPerAudioSecond:  local.UsdPerAudioSecond,
		UsdPerVideoFrame:   local.UsdPerVideoFrame,
		UsdPerDocumentPage: local.UsdPerDocumentPage,
	}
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

// ResolveModelConfigRatioOnly returns a shallow configuration by applying
// channel overrides first, then adaptor defaults, then global fallbacks.
// It omits media metadata other than embedding prices to optimize for
// token-only billing paths, and, like ResolveModelConfig, resolves
// operator-tariff-only models from overrides alone and lets an entry that
// inherits the provider's base ratio inherit its tiers, time windows and
// embedding block.
func ResolveModelConfigRatioOnly(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (adaptor.ModelConfig, bool) {
	return resolveModelConfigRatioOnly(modelName, channelConfigs, provider, at, ApplyTimeWindowRatioOnly)
}

// withoutTimeWindow is the window step of an unwindowed resolution.
// Parameters: cfg is the resolved schedule and the time is ignored. Returns:
// cfg unchanged, its time windows still attached.
func withoutTimeWindow(cfg adaptor.ModelConfig, _ time.Time) adaptor.ModelConfig {
	return cfg
}

// resolveModelConfigRatioOnly implements ResolveModelConfigRatioOnly.
// Parameters: modelName, channelConfigs, provider and at select the
// configuration, and apply merges the active time window. Returns: the
// token-billing configuration and whether any layer knows the model.
func resolveModelConfigRatioOnly(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) (adaptor.ModelConfig, bool) {
	modelName = entryName(modelName, channelConfigs, provider)
	if channelConfigs != nil {
		if local, ok := channelConfigs[modelName]; ok {
			return resolveChannelEntry(convertLocalModelConfigRatioOnly(local), modelName, provider, at, apply), true
		}
	}
	if !providerTariffEligible(provider, modelName) {
		return adaptor.ModelConfig{}, false
	}

	if provider != nil {
		if defaults := provider.GetDefaultModelPricing(); defaults != nil {
			if cfg, ok := defaults[modelName]; ok {
				clone := cfg
				if len(cfg.Tiers) > 0 {
					clone.Tiers = append([]adaptor.ModelRatioTier(nil), cfg.Tiers...)
				}
				clone.Video = nil
				clone.Audio = nil
				clone.Image = nil
				if cfg.Embedding != nil {
					clone.Embedding = cfg.Embedding.Clone()
				}
				return apply(clone, at), true
			}
		}
	}

	if cfg, ok := GetGlobalModelConfigRatioOnly(modelName); ok {
		return apply(cfg, at), true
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
	if local.Embedding != nil {
		// Embedding prices are token prices, which token billing applies; the
		// provider-default branch keeps them too.
		cfg.Embedding = convertLocalEmbedding(local.Embedding)
	}
	if len(local.TimeWindows) > 0 {
		cfg.TimeWindows = convertLocalTimeWindows(local.TimeWindows)
	}
	return cfg
}
