package pricing

import (
	"math"
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
)

// TariffQuery identifies the tariff billing applies to one model on one channel.
type TariffQuery struct {
	// Model is the mapped upstream model billing prices (meta.ActualModelName),
	// never a client-facing model_mapping alias: every relay resolves the
	// channel model_configs entry keyed by the mapped name.
	Model string
	// Configs is the channel's parsed model_configs.
	Configs map[string]model.ModelConfigLocal
	// ModelRatios and CompletionRatios are the channel scalar ratio maps the
	// relays pass to ResolveModelRatioAt and quota.Compute, derived from
	// Configs by model.Channel.GetModelRatioFromConfigs and
	// GetCompletionRatioFromConfigs.
	ModelRatios, CompletionRatios map[string]float64
	// Provider is the pricing adaptor bound to the channel type.
	Provider adaptor.Adaptor
}

// Tariff is the tariff billing applies to a model, before any time window is
// selected. Each field is produced by the resolver the corresponding relay
// calls, so a reader that only converts units quotes what billing charges.
type Tariff struct {
	// Token is the token schedule token billing settles (quota.Compute): the
	// base input, completion and cache ratios, the tiers in billing order and
	// the embedding (modality) block, after channel-entry precedence and
	// provider-schedule inheritance, with an omitted base ratio or completion
	// ratio filled by the fallbacks billing uses. Its windows are in TimeWindows.
	Token adaptor.ModelConfig
	// Video is the video relay's unit: flat per call, a scalar quota per call,
	// or per second (see ResolveVideoTariff).
	Video VideoTariff
	// PerPage is the OCR relay's flat page tariff, nil when not page-priced.
	PerPage *adaptor.PerPagePricingConfig
	// Audio is the audio relay's tariff (ResolveAudioPricing), nil when none.
	Audio *adaptor.AudioPricingConfig
	// AudioRatioOverride reports that a channel scalar ratio (Token.Ratio)
	// prices the audio relay's input unit instead of Audio's direct prices.
	AudioRatioOverride bool
	// Image is the image relay's tariff and request defaults
	// (ResolveImagePricing), nil when the model has none.
	Image *adaptor.ImagePricingConfig
	// TimeWindows are the windows that reprice the tariff, in billing order,
	// each with the sparse overlay billing merges while it is the first match.
	TimeWindows []adaptor.TimeWindow
}

// ResolveTariff returns the tariff billing applies to q.Model on the channel
// described by q. It runs the same resolvers the relays call, with the
// time-window step deferred so the caller sees the base tariff and every
// window. Parameters: q identifies the model, channel prices and provider.
// Returns: the resolved tariff; its blocks are private copies or shared
// read-only catalog values the caller must not mutate.
func ResolveTariff(q TariffQuery) Tariff {
	q.Model = entryName(q.Model, q.Configs, q.Provider)
	full, known := resolveModelConfig(q.Model, q.Configs, q.Provider, time.Time{}, withoutTimeWindow)
	tariff := Tariff{
		Token:              resolveTokenSchedule(q),
		Video:              resolveVideoTariff(q.Model, q.Configs, q.Provider, time.Time{}, withoutTimeWindow),
		AudioRatioOverride: AudioRatioOverride(q.Model, q.Configs, q.Provider),
		TimeWindows:        full.TimeWindows,
	}
	if known {
		tariff.PerPage = full.PerPage
	}
	tariff.Audio, _ = resolveAudioPricing(q.Model, q.Configs, q.Provider, time.Time{}, withoutTimeWindow)
	tariff.Image, _ = resolveImagePricing(q.Model, q.Configs, q.Provider, time.Time{}, withoutTimeWindow)
	tariff.Token.TimeWindows = nil

	entry, hasEntry := q.Configs[q.Model]
	if hasEntry && len(entry.TimeWindows) == 0 && unitFromProviderLayer(tariff, entry) {
		lower, _ := resolveModelConfig(q.Model, nil, q.Provider, time.Time{}, withoutTimeWindow)
		tariff.TimeWindows = providerUnitWindows(full.TimeWindows, lower.TimeWindows)
	}
	return tariff
}

// AudioRatioOverride reports whether a channel scalar ratio prices the audio
// relay's input unit (quota per character, byte or token-converted second)
// instead of the resolved audio tariff: the channel entry sets a ratio and no
// audio block, and the ratio is the operator's. A copy of the catalogue's own
// ratio is not: beside a duration price that number only serves token receipts,
// so as a price of seconds it would be far too cheap. Parameters: modelName is
// the mapped model, channelConfigs the channel model_configs and provider the
// pricing adaptor, which may be nil. Returns: true for the legacy scalar contract.
func AudioRatioOverride(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) bool {
	modelName = entryName(modelName, channelConfigs, provider)
	local, ok := channelConfigs[modelName]
	if !ok || local.Ratio == 0 || local.Audio != nil {
		return false
	}
	if len(local.TimeWindows) > 0 {
		return true
	}
	catalogue, known := resolveModelConfig(modelName, nil, provider, time.Time{}, withoutTimeWindow)
	return !known || math.Abs(local.Ratio-catalogue.Ratio) > catalogue.Ratio*1e-9
}

// resolveTokenSchedule returns the unwindowed token schedule billing settles:
// for a strict GPT Image model the strict settlement tariff
// (ResolveStrictGPTImageTokenTariff), for another GPT Image model its text
// bucket prices (GPTImageTokenBucketPrices), otherwise quota.Compute's ratio-only
// configuration (ResolveModelConfigRatioOnly), whose omitted base ratio bills
// at ResolveModelRatioAt's value and whose omitted completion ratio bills at
// the provider-layer completion ratio (ResolveCompletionRatioAt without
// channel configs). Parameters: q identifies the model. Returns: the schedule
// with its windows attached.
func resolveTokenSchedule(q TariffQuery) adaptor.ModelConfig {
	if UsesStrictGPTImageTokenBilling(q.Model) {
		// Strict GPT Image settlement keeps catalog prices the entry omits.
		return resolveStrictGPTImageTokenTariff(q.Model, q.Configs, q.ModelRatios, q.Provider, time.Time{}, false)
	}
	if prices, ok := GPTImageTokenBucketPrices(q.Model); ok && prices.InputTextUSD > 0 {
		// Other GPT Image token receipts settle at the published text bucket
		// prices whatever the channel's token tariff.
		return adaptor.ModelConfig{Ratio: prices.InputTextUSD * billingratio.MilliTokensUsd,
			CachedInputRatio: prices.CachedInputTextUSD * billingratio.MilliTokensUsd,
			CompletionRatio:  prices.OutputImageUSD / prices.InputTextUSD}
	}
	token, known := resolveModelConfigRatioOnly(q.Model, q.Configs, q.Provider, time.Time{}, withoutTimeWindow)
	if !known {
		token = adaptor.ModelConfig{}
	}
	if token.Ratio == 0 {
		token.Ratio = resolveModelRatio(q.Model, q.Configs, q.ModelRatios, q.Provider, time.Time{}, withoutTimeWindow)
	}
	if token.CompletionRatio == 0 {
		token.CompletionRatio = resolveCompletionRatio(q.Model, nil, q.CompletionRatios, q.Provider, time.Time{}, withoutTimeWindow)
	}
	return token
}

// unitFromProviderLayer reports whether the tariff's priced media unit comes
// from the provider (or global) layer although the channel has an entry, in
// which case the provider's windows reprice it. Parameters: tariff is the
// resolved tariff and entry the channel entry. Returns: true for a provider
// per-call or per-second video tariff, a provider audio tariff without a
// scalar override, or a provider image tariff.
func unitFromProviderLayer(tariff Tariff, entry model.ModelConfigLocal) bool {
	if tariff.Video.FromProviderLayer {
		return true
	}
	if tariff.Audio != nil && !tariff.AudioRatioOverride && !convertLocalAudio(entry.Audio).HasData() {
		return true
	}
	return tariff.Image != nil && !hasImageTariff(convertLocalImage(entry.Image))
}

// providerUnitWindows returns the windows that reprice a tariff whose token
// prices come from the channel entry and whose media unit comes from the
// provider layer. Parameters: token holds the entry's windows, which for an
// entry without windows of its own are inherited one to one from the
// provider (empty when the entry sets a ratio), and provider holds the
// provider's windows. Returns: the provider's windows, each overlay carrying
// the provider's media-unit prices and the inherited token prices.
func providerUnitWindows(token, provider []adaptor.TimeWindow) []adaptor.TimeWindow {
	if len(provider) == 0 {
		return token
	}
	inherited := len(token) == len(provider)
	windows := make([]adaptor.TimeWindow, 0, len(provider))
	for i, window := range provider {
		window = window.Clone()
		overlay := adaptor.ModelConfig{Video: window.Overlay.Video, Audio: window.Overlay.Audio, Image: window.Overlay.Image,
			PerCall: window.Overlay.PerCall, PerPage: window.Overlay.PerPage}
		if inherited {
			own := token[i].Overlay
			overlay.Ratio, overlay.CompletionRatio, overlay.CachedInputRatio = own.Ratio, own.CompletionRatio, own.CachedInputRatio
			overlay.CacheWrite5mRatio, overlay.CacheWrite1hRatio = own.CacheWrite5mRatio, own.CacheWrite1hRatio
			overlay.CacheWrite12hRatio, overlay.ServiceTiers = own.CacheWrite12hRatio, own.ServiceTiers
			overlay.Tiers, overlay.Embedding = own.Tiers, own.Embedding
		}
		window.Overlay = overlay
		windows = append(windows, window)
	}
	return windows
}
