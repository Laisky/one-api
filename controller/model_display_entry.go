package controller

import (
	"cmp"
	"slices"
	"time"

	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"

	"github.com/Laisky/one-api/model"
	adaptorpkg "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
	relaypricing "github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/quota"
)

// displayWindowSource identifies which price schedule a model display's time
// windows belong to, and therefore where billing merges their overlays.
type displayWindowSource int

const (
	// displayWindowsNone means the displayed tariff has no time windows.
	displayWindowsNone displayWindowSource = iota
	// displayWindowsProvider means the windows are the provider-default (or
	// global) catalog's, merged into that catalog entry.
	displayWindowsProvider
	// displayWindowsChannel means the windows are the channel entry's own, or
	// the provider windows the entry inherits, merged into the channel entry.
	displayWindowsChannel
)

// modelDisplayView selects the tariff state one render prices. The zero value
// renders the base schedule; a view with an overlay renders the tariff billing
// applies while the window carrying that overlay is the first match.
type modelDisplayView struct {
	source  displayWindowSource
	overlay *adaptorpkg.ModelConfig
}

// mergesProvider reports whether the view reprices the provider catalog entry.
// It takes no parameters and returns true only for a provider-window overlay.
func (v modelDisplayView) mergesProvider() bool {
	return v.overlay != nil && v.source == displayWindowsProvider
}

// mergesChannel reports whether the view reprices the channel entry.
// It takes no parameters and returns true only for a channel-window overlay.
func (v modelDisplayView) mergesChannel() bool {
	return v.overlay != nil && v.source == displayWindowsChannel
}

// modelDisplayRender is one model being rendered and the schedule it is priced from.
type modelDisplayRender struct {
	info    ModelDisplayInfo
	source  displayWindowSource
	windows []adaptorpkg.TimeWindow

	actual string
	view   modelDisplayView
	// residency is the regional surcharge and convert turns a ratio into USD per
	// million tokens, with that surcharge.
	residency float64
	convert   func(float64) float64
	// tariff is the ratio-space token tariff billing prices tiers and windows
	// from: the provider default, or the channel config wholesale.
	tariff adaptorpkg.ModelConfig
}

// setSchedule publishes the time windows of one schedule. Parameters: source
// names the schedule, windows are its windows and now is the display time;
// without windows no schedule is published.
func (r *modelDisplayRender) setSchedule(source displayWindowSource, windows []adaptorpkg.TimeWindow, baseInputPrice float64, now time.Time) {
	r.info.TimeWindows, r.info.ActiveTimeWindow = buildTimeWindowDisplays(windows, r.tariff, baseInputPrice, now, r.convert)
	r.source, r.windows = source, windows
	if len(windows) == 0 {
		r.source, r.windows = displayWindowsNone, nil
	}
}

// modelDisplayContext carries the per-channel inputs every model render shares.
type modelDisplayContext struct {
	channel        *model.Channel
	adaptor        adaptorpkg.Adaptor
	defaultPricing map[string]adaptorpkg.ModelConfig
	convert        func(float64) float64
	now            time.Time
	lg             glog.Logger
	config         model.ChannelConfig
}

// lookupDisplayOverride returns the channel entry billing prices a listed model
// with. Billing resolves model_configs by the mapped upstream model
// (meta.ActualModelName), so an entry keyed by a client-facing alias is never
// consulted. Parameters: overrides is the channel model_configs and actual the
// mapped upstream name. Returns: a copy of the entry keyed by actual, or nil.
func lookupDisplayOverride(overrides map[string]model.ModelConfigLocal, actual string) *model.ModelConfigLocal {
	if cfg, ok := overrides[actual]; ok {
		copied := cfg
		return &copied
	}
	return nil
}

// buildModelDisplay renders one model at display time.
//
// The top-level prices are what billing charges at dc.now: the base schedule,
// or, while a time window is the first match, the tariff billing's own merge
// (relaypricing.ApplyTimeWindowOverlay) produces for that window. Each window
// also carries the complete tariff it applies (effective_pricing), so a client
// that tracks the active window live switches tariffs without pricing anything
// itself, and the base schedule is kept as inactive_base_pricing while a window
// replaces it. Parameters: actual is the mapped model billing prices and
// override the channel entry (nil when none). Returns: the display record.
func (dc modelDisplayContext) buildModelDisplay(actual string, override *model.ModelConfigLocal) ModelDisplayInfo {
	base := dc.renderModel(actual, override, modelDisplayView{})
	info := base.info
	liveOnly := quota.HasLiveOnlyDisplayTariff(actual, dc.adaptor)
	if base.source == displayWindowsNone || len(base.windows) != len(info.TimeWindows) {
		if liveOnly {
			dc.applyLiveDisplayPrices(actual, override, &dc.now, modelDisplayView{}, &info.ModelDisplayTariff)
		}
		return info
	}
	if liveOnly {
		dc.applyLiveDisplayPrices(actual, override, nil, modelDisplayView{}, &info.ModelDisplayTariff)
	}
	active := -1
	for i := range base.windows {
		overlay := base.windows[i].Overlay
		view := modelDisplayView{source: base.source, overlay: &overlay}
		tariff := dc.renderModel(actual, override, view).info.ModelDisplayTariff
		if liveOnly {
			dc.applyLiveDisplayPrices(actual, override, nil, view, &tariff)
		}
		info.TimeWindows[i].EffectivePricing = &tariff
		if active < 0 && relaypricing.MatchTimeWindow(base.windows[i], dc.now) {
			active = i
		}
	}
	if active >= 0 {
		inactive := info.ModelDisplayTariff
		info.InactiveBasePricing = &inactive
		info.ModelDisplayTariff = *info.TimeWindows[active].EffectivePricing
		if dc.lg != nil && dc.channel != nil {
			dc.lg.Debug("model display quotes the active time window tariff",
				dc.channel.Ref().AppendZap([]zap.Field{
					zap.String("resolved_model", actual),
					zap.Int("window_index", active),
					zap.String("window_name", base.windows[active].Name),
					zap.Bool("channel_schedule", base.source == displayWindowsChannel),
				})...)
		}
	}
	if liveOnly && active >= 0 {
		// A real request can apply verified catalog media pricing in a
		// time window independent of the channel overlay preview.
		dc.applyLiveDisplayPrices(actual, override, &dc.now, modelDisplayView{}, &info.ModelDisplayTariff)
		*info.TimeWindows[active].EffectivePricing = info.ModelDisplayTariff
	}
	return info
}

// renderModel prices one model for one tariff state.
//
// It follows billing's layer order: the provider default (or the adaptor's
// scalar ratios), then the channel entry, which inherits the provider schedule
// when it omits a base ratio. A view with an overlay merges it where billing
// does: into the provider entry for provider windows, or into the channel
// entry after schedule inheritance for channel windows; the provider layer a
// channel entry falls back to then stays unwindowed, as in billing.
// Parameters: actual is the mapped model, override the channel entry (nil when
// none) and view the tariff state. Returns: the rendered model, plus the base
// view's window source and windows in billing order.
func (dc modelDisplayContext) renderModel(actual string, override *model.ModelConfigLocal, view modelDisplayView) modelDisplayRender {
	// A regional endpoint raises every price this function quotes: token prices as
	// they are converted, and prices per unit once at the end.
	residency := displayResidencyMultiplier(dc.channel, dc.config, dc.adaptor, actual)
	r := modelDisplayRender{actual: actual, view: view, residency: residency,
		convert: func(value float64) float64 { return dc.convert(value) * residency }}
	dc.renderProviderLayer(&r)
	if override != nil {
		dc.renderChannelEntry(&r, *override)
	}

	info := &r.info
	info.ServiceTiers = buildServiceTierDisplays(r.tariff, dc.now, r.convert)
	info.GeoMultipliers = displayGeoMultipliers(r.tariff)
	buckets, imageBuckets := relaypricing.GPTImageTokenBucketPrices(actual)
	imageBuckets = imageBuckets && buckets.InputTextUSD > 0 && !relaypricing.UsesStrictGPTImageTokenBilling(actual)
	unitPriced := info.PerCallPricing != nil || info.PerPagePricing != nil
	if unitPriced || imageBuckets {
		info.InputPrice, info.OutputPrice, info.CachedInputPrice = 0, 0, 0
		info.CacheWrite5mPrice, info.CacheWrite1hPrice, info.CacheWrite12hPrice = 0, 0, 0
		info.ServiceTiers, info.GeoMultipliers, info.Tiers = nil, nil, nil
	}
	if imageBuckets && !unitPriced {
		// Non-strict GPT Image token receipts settle at the published text
		// bucket prices, whatever the channel's token tariff, with output
		// tokens priced as image output.
		info.InputPrice, info.OutputPrice = buckets.InputTextUSD*residency, buckets.OutputImageUSD*residency
		info.CachedInputPrice = info.InputPrice
		if buckets.CachedInputTextUSD > 0 {
			info.CachedInputPrice = buckets.CachedInputTextUSD * residency
		}
	}
	if residency != 1 && surchargeUnitPrices(residency, info) {
		info.ResidencyMultiplier = residency
	}
	return r
}

// renderProviderLayer renders the tariff and metadata of the layers below the
// channel entry: the provider's catalog entry, the global catalog for a model the
// provider does not publish (as in billing), or the adaptor's scalar ratios.
// Parameters: r is the render to fill.
func (dc modelDisplayContext) renderProviderLayer(r *modelDisplayRender) {
	cfg, known := dc.defaultPricing[r.actual]
	if !known {
		cfg, known = relaypricing.ResolveProviderLayerConfig(r.actual, dc.adaptor)
	}
	if !known {
		cfg = adaptorpkg.ModelConfig{Ratio: dc.adaptor.GetModelRatio(r.actual), CompletionRatio: dc.adaptor.GetCompletionRatio(r.actual)}
	} else if r.view.mergesProvider() {
		cfg = relaypricing.ApplyTimeWindowOverlay(cfg, *r.view.overlay)
	}
	r.tariff = displayTierBase(cfg)
	r.setSchedule(displayWindowsProvider, cfg.TimeWindows, r.convert(cfg.Ratio), dc.now)

	info := &r.info
	info.InputPrice = r.convert(cfg.Ratio)
	info.CachedInputPrice = info.InputPrice
	if cfg.CachedInputRatio != 0 {
		info.CachedInputPrice = r.convert(cfg.CachedInputRatio)
		if info.InputPrice == 0 && cfg.CachedInputRatio > 0 {
			if dc.lg != nil && r.view.overlay == nil {
				dc.lg.Debug("model display fell back to cached input ratio",
					dc.channel.Ref().AppendZap([]zap.Field{
						zap.String("resolved_model", r.actual),
						zap.Float64("cached_ratio", cfg.CachedInputRatio),
					})...)
			}
			info.InputPrice = info.CachedInputPrice
		}
	}
	info.CacheWrite5mPrice = r.convert(cfg.CacheWrite5mRatio)
	info.CacheWrite1hPrice = r.convert(cfg.CacheWrite1hRatio)
	info.CacheWrite12hPrice = r.convert(cfg.CacheWrite12hRatio)
	info.OutputPrice = info.InputPrice * cfg.CompletionRatio
	info.Tiers = buildDisplayTiers(r.tariff, r.convert)
	info.PerCallPricing = buildPerCallDisplayPricing(cfg.PerCall)
	info.PerPagePricing = buildPerPageDisplayPricing(cfg.PerPage)
	info.VideoPricing = buildVideoDisplayPricing(cfg.Video)
	info.AudioPricing = buildAudioDisplayPricing(cfg.Audio)
	info.EmbeddingPricing = buildEmbeddingDisplayPricing(cfg.Embedding, r.convert)
	if cfg.Image != nil {
		info.ImagePrice = cfg.Image.PricePerImageUsd
		info.ImagePricing = buildAdaptorImageDisplayPricing(cfg.Image)
	}

	info.MaxTokens = cfg.MaxTokens
	info.ContextLength = cfg.ContextLength
	info.MaxOutputTokens = cfg.MaxOutputTokens
	info.MaxReasoningTokens = cfg.MaxReasoningTokens
	info.InputModalities = slices.Clone(cfg.InputModalities)
	info.OutputModalities = slices.Clone(cfg.OutputModalities)
	info.SupportedFeatures = slices.Clone(cfg.SupportedFeatures)
	info.SupportedSampling = slices.Clone(cfg.SupportedSamplingParameters)
	info.SupportedReasoningEfforts = slices.Clone(cfg.SupportedReasoningEfforts)
	info.DefaultReasoningEffort = cfg.DefaultReasoningEffort
	info.Quantization = cfg.Quantization
	info.HuggingFaceID = cfg.HuggingFaceID
	info.Description = cfg.Description
}

// renderChannelEntry applies the channel's own entry to a rendered provider
// layer. Token billing selects the entry wholesale: its own tiers replace the
// provider's and its cache prices are not inherited. An omitted ratio inherits the
// provider's schedule as a unit, its tiers and, without windows of its own, its
// windows (relaypricing.ResolveChannelSchedule); an omitted completion_ratio falls
// back to the provider default. Parameters: r is the render to change and cfg the entry.
func (dc modelDisplayContext) renderChannelEntry(r *modelDisplayRender, cfg model.ModelConfigLocal) {
	info := &r.info
	if cfg.MaxTokens != 0 {
		info.MaxTokens = cfg.MaxTokens
	}
	// Runtime admission prefers the channel context window when one is
	// configured; zero keeps the provider value.
	if cfg.ContextLength > 0 {
		info.ContextLength = cfg.ContextLength
	}
	converted := relaypricing.ConvertLocalModelConfig(cfg)
	schedule := displayTierBase(converted)
	schedule.TimeWindows = converted.TimeWindows
	if !adaptorpkg.RequiresOperatorTariff(dc.adaptor, r.actual) {
		schedule = relaypricing.ResolveChannelSchedule(schedule, r.actual, dc.adaptor)
	}
	windows := schedule.TimeWindows
	if r.view.mergesChannel() {
		// Billing merges the active window after schedule inheritance. An
		// inherited window carries token prices only, so it leaves the
		// entry's media blocks as configured.
		schedule = relaypricing.ApplyTimeWindowOverlay(schedule, *r.view.overlay)
		converted = relaypricing.ApplyTimeWindowOverlay(converted, *r.view.overlay)
	}

	provider := r.tariff
	r.tariff = displayTierBase(schedule)
	r.tariff.Ratio = cmp.Or(r.tariff.Ratio, provider.Ratio)
	r.tariff.CompletionRatio = cmp.Or(r.tariff.CompletionRatio, provider.CompletionRatio)
	r.setTokenPrices(schedule)
	info.EmbeddingPricing = buildEmbeddingDisplayPricing(schedule.Embedding, r.convert)
	if cfg.Image != nil && converted.Image != nil && converted.Image.PricePerImageUsd > 0 {
		info.ImagePrice = converted.Image.PricePerImageUsd
		info.ImagePricing = buildAdaptorImageDisplayPricing(converted.Image)
	}
	// A channel video block replaces the provider's rather than merging field by field.
	if converted.Video.HasData() {
		info.VideoPricing = buildVideoDisplayPricing(converted.Video)
	}
	if converted.PerCall.HasData() {
		info.PerCallPricing = buildPerCallDisplayPricing(converted.PerCall)
	} else if info.PerCallPricing != nil && cfg.Ratio != 0 && cfg.Video == nil {
		// The video relay interprets a legacy scalar override as
		// quota/call, not quota/token. Keep its native display unit.
		info.PerCallPricing = buildPerCallDisplayPricing(&adaptorpkg.PerCallPricingConfig{
			UsdPerThousandCalls: schedule.Ratio * 1000 / ratio.QuotaPerUsd,
		})
	}
	var replacesPageTariff bool
	info.PerCallPricing, info.PerPagePricing, replacesPageTariff = applyUnitTariffDisplayOverride(converted, info.PerCallPricing, info.PerPagePricing)
	if converted.Audio.HasData() {
		info.AudioPricing = buildAudioDisplayPricing(converted.Audio)
	} else if relaypricing.AudioRatioOverride(r.actual, map[string]model.ModelConfigLocal{r.actual: cfg}, dc.adaptor) {
		if audio := info.AudioPricing; audio != nil && audio.InputUnit == "" && audio.UsdPerSecond > 0 &&
			len(info.InputModalities) > 0 && !slices.Contains(info.InputModalities, "text") {
			// The ratio replaces the duration price of a model that only hears.
			audio.InputUnit = "seconds"
		}
		info.AudioPricing = buildLegacyAudioTariffDisplay(info.AudioPricing, schedule.Ratio)
	}

	// The published schedule is the entry's own windows, or the provider windows a
	// token entry inherits with token-only overlays. A provider schedule belongs to
	// the tariff it prices, so an entry that replaces that tariff drops it.
	hasUnit := info.PerCallPricing != nil || info.PerPagePricing != nil || info.AudioPricing != nil
	hasMedia := info.VideoPricing != nil || info.ImagePricing != nil || info.EmbeddingPricing != nil
	explicitNative := converted.PerCall != nil || converted.PerPage != nil || converted.Audio.HasData() || cfg.Ratio != 0
	switch {
	case len(cfg.TimeWindows) > 0, !hasUnit && !hasMedia:
		r.setSchedule(displayWindowsChannel, windows, info.InputPrice, dc.now)
	case replacesPageTariff, hasUnit && explicitNative:
		r.setSchedule(displayWindowsNone, nil, 0, dc.now)
	}
}

// setTokenPrices replaces the provider's token prices with those of the channel's
// schedule. A cache write or a completion ratio that the schedule omits keeps the
// provider's price, but a cache read does not: it then costs fresh input, except on a
// strict GPT Image model, whose token settlement keeps the catalog price. Parameters:
// schedule is the resolved channel schedule.
func (r *modelDisplayRender) setTokenPrices(schedule adaptorpkg.ModelConfig) {
	info := &r.info
	previous := info.InputPrice
	if schedule.Ratio != 0 {
		info.InputPrice = r.convert(schedule.Ratio)
		if r.tariff.CompletionRatio != 0 {
			info.OutputPrice = info.InputPrice * r.tariff.CompletionRatio
		} else if info.OutputPrice == 0 {
			info.OutputPrice = info.InputPrice
		}
	} else if schedule.CompletionRatio != 0 && info.InputPrice > 0 {
		info.OutputPrice = info.InputPrice * schedule.CompletionRatio
	}
	switch {
	case !relaypricing.UsesStrictGPTImageTokenBilling(r.actual):
		info.CachedInputPrice = info.InputPrice
		if schedule.CachedInputRatio != 0 {
			info.CachedInputPrice = r.convert(max(schedule.CachedInputRatio, 0))
		}
	case schedule.Ratio == 0:
	case schedule.CachedInputRatio != 0:
		info.CachedInputPrice = r.convert(schedule.CachedInputRatio)
	case info.CachedInputPrice == previous:
		// The provider has no price for cached input of its own.
		info.CachedInputPrice = info.InputPrice
	}
	for _, write := range []struct {
		price *float64
		ratio float64
	}{
		{&info.CacheWrite5mPrice, schedule.CacheWrite5mRatio},
		{&info.CacheWrite1hPrice, schedule.CacheWrite1hRatio},
		{&info.CacheWrite12hPrice, schedule.CacheWrite12hRatio},
	} {
		if write.ratio != 0 {
			*write.price = r.convert(write.ratio)
		}
	}
	info.Tiers = buildDisplayTiers(r.tariff, r.convert)
}
