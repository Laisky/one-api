package quota

import (
	"math"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/realtime"
)

// LiveRateSource is the provenance of one native Live modality price.
type LiveRateSource string

const (
	// LiveRateMissing marks a modality without a safe price. Work of that
	// modality is refused before it reaches the provider; it is never free.
	LiveRateMissing LiveRateSource = ""
	// LiveRateChannel is a price the channel's model_configs entry states.
	LiveRateChannel LiveRateSource = "channel"
	// LiveRateProvider is inherited from the provider's verified Live catalog
	// for the same model on the same host.
	LiveRateProvider LiveRateSource = "provider"
	// LiveRateUpperBound is a conservative price taken from another priced
	// modality of the same tariff that Google's published Live prices never
	// undercut (see completeLiveUpperBounds).
	LiveRateUpperBound LiveRateSource = "upper_bound"
)

// Live modality names used in tariff provenance and billing metadata.
const (
	LiveModalityTextOutput  = "text_output"
	LiveModalityAudioInput  = "audio_input"
	LiveModalityAudioOutput = "audio_output"
	LiveModalityVisualInput = "visual_input"
)

// geminiLiveDocumentedVisualMultiplier is the published Developer API visual
// input price of the 3.8 Live family relative to its text input price:
// $1.00 (image/video) versus $0.75 (text) per million tokens.
const geminiLiveDocumentedVisualMultiplier = 1.0 / 0.75

// LiveRate is one modality price of a Live tariff. Multiplier is relative to
// the effective (tier- and window-resolved) text input rate; Source says where
// it came from and Basis names the priced modality an upper bound reuses.
type LiveRate struct {
	Multiplier float64
	Source     LiveRateSource
	Basis      string
}

// Priced reports whether the rate can price work. Parameters: none. Returns:
// false only for a missing rate.
func (r LiveRate) Priced() bool { return r.Source != LiveRateMissing }

// LiveTariff is the per-modality price set one native Gemini Live session is
// admitted, funded and settled with. Text input is the base: it always comes
// from the shared token tier resolver and must be positive. TextOutput is the
// price at the lowest usage tier; measured usage can select a different price.
// VisualInput covers image and video input, which Google prices identically.
type LiveTariff struct {
	// Operator reports that the provider requires an operator-owned tariff:
	// only the channel entry prices it and no upstream price is inferred.
	Operator    bool
	TextOutput  LiveRate
	AudioInput  LiveRate
	AudioOutput LiveRate
	VisualInput LiveRate
}

// UpperBoundReasons lists the modalities priced at a conservative upper bound.
// Parameters: none. Returns: "modality<basis" labels in a stable order.
func (t LiveTariff) UpperBoundReasons() []string {
	var reasons []string
	for _, item := range []struct {
		name string
		rate LiveRate
	}{{LiveModalityTextOutput, t.TextOutput}, {LiveModalityVisualInput, t.VisualInput}} {
		if item.rate.Source == LiveRateUpperBound {
			reasons = append(reasons, item.name+"<"+item.rate.Basis)
		}
	}
	return reasons
}

// ResolveLiveTariff resolves every modality of a native Live model once, for
// admission, per-operation funding and settlement alike. Parameters: name is
// the mapped model, configs the channel's model_configs, provider the pricing
// adaptor and at the request start time. Returns: the tariff, or an error
// wrapping ErrRealtimePriceUnavailable when the configuration is invalid or
// cannot price the text that every Live session produces (input context,
// thoughts and transcripts). Missing optional modalities are not errors: their
// work is refused before forwarding instead of blocking the whole session.
func ResolveLiveTariff(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (LiveTariff, error) {
	tariff, _, err := resolveLiveSchedule(name, configs, provider, at)
	if err != nil {
		return LiveTariff{}, errors.Wrap(err, "resolve Live tariff")
	}
	return tariff, nil
}

// resolveLiveSchedule resolves the pinned base and authored tier prices together.
// Parameters: name, configs, provider and at select the channel tariff. Returns:
// the modality prices at minimum usage, the authored token schedule (without
// synthetic completion defaults), or an error when minimum usage is unpriceable.
func resolveLiveSchedule(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (LiveTariff, adaptor.ModelConfig, error) {
	tariff, cfg, err := resolveLiveScheduleWith(name, configs, provider, func(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) (adaptor.ModelConfig, bool) {
		return pricing.ResolveModelConfig(name, configs, provider, at)
	})
	if err != nil {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(err, "resolve request-time Live pricing")
	}
	return tariff, cfg, nil
}

// liveConfigResolver resolves a tariff layer. Parameters: name, configs and
// provider identify the permitted sources. Returns: the configuration and
// whether it exists, with the caller's selected time overlay applied.
type liveConfigResolver func(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) (adaptor.ModelConfig, bool)

// resolveLiveScheduleWith applies the same modality rules to request-time and
// display tariff views. Parameters: name, configs and provider identify the
// model tariff, and resolve selects each configuration layer's time overlay.
// Returns: modality prices, authored token schedule and any refusal.
func resolveLiveScheduleWith(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, resolve liveConfigResolver) (LiveTariff, adaptor.ModelConfig, error) {
	var tariff LiveTariff
	var cfg adaptor.ModelConfig
	var err error
	if requiresExplicitRealtimePricing(provider, name) {
		tariff, cfg, err = resolveOperatorLiveTariff(name, configs, resolve)
	} else {
		tariff, cfg, err = resolveProviderLiveTariff(name, configs, provider, resolve)
	}
	if err != nil {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(err, "resolve the Live price schedule")
	}
	completeLiveUpperBounds(&tariff)
	if !tariff.TextOutput.Priced() {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(ErrRealtimePriceUnavailable, "configure the Live completion_ratio (text output, including thinking and transcripts) or an audio output price that bounds it")
	}
	return tariff, cfg, nil
}

// resolveOperatorLiveTariff reads an operator-owned tariff from the channel
// entry alone, with its active time window applied. Parameters: name, configs
// and resolve select the entry. Returns: the stated modality prices, or an error for
// an absent entry, an invalid value, or a missing base price. An omitted or zero
// ratio decodes identically, so it is missing pricing and never a free tariff;
// a zero group ratio is the explicit way to serve a model free.
func resolveOperatorLiveTariff(name string, configs map[string]model.ModelConfigLocal, resolve liveConfigResolver) (LiveTariff, adaptor.ModelConfig, error) {
	local, exists := configs[name]
	if !exists {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(ErrRealtimePriceUnavailable, "configure this Live model's channel pricing; no upstream price is inferred")
	}
	if err := validateLiveEntry(local); err != nil {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(err, "validate the stored Live channel tariff")
	}
	if local.Ratio <= 0 {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(ErrRealtimePriceUnavailable, "configure a positive Live input ratio; an omitted or zero ratio is missing pricing, not a free tariff (a zero group ratio serves free)")
	}
	// A nil provider keeps the resolution channel-only: no provider schedule,
	// catalog block or global price is inherited into an operator tariff.
	cfg, _ := resolve(name, configs, nil)
	if err := validateLiveConfig(cfg); err != nil {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(err, "validate the active Live channel tariff")
	}
	if cfg.Ratio <= 0 {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(ErrRealtimePriceUnavailable, "the active Live price window has no positive input ratio")
	}
	tariff := LiveTariff{Operator: true}
	tariff.TextOutput = liveMinimumTextOutput(cfg, LiveRateChannel)
	tariff.AudioInput, tariff.AudioOutput = liveAudioRates(cfg.Audio, nil, LiveRateChannel)
	if cfg.Image != nil && cfg.Image.PromptRatio > 0 {
		tariff.VisualInput = LiveRate{Multiplier: cfg.Image.PromptRatio, Source: LiveRateChannel}
	}
	return tariff, cfg, nil
}

// resolveProviderLiveTariff resolves a model whose provider publishes a
// verified Live catalog for this host. Each modality comes from the channel
// entry when it states the price, otherwise from that catalog. Parameters:
// name, configs, provider and resolve select the tariff. Returns: the tariff, or an
// error for an invalid value or a non-positive effective base price.
func resolveProviderLiveTariff(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, resolve liveConfigResolver) (LiveTariff, adaptor.ModelConfig, error) {
	cfg, _ := resolve(name, configs, provider)
	if err := validateLiveConfig(cfg); err != nil {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(err, "validate the resolved Live token schedule")
	}
	var channel adaptor.ModelConfig
	if local, ok := configs[name]; ok {
		if err := validateLiveEntry(local); err != nil {
			return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(err, "validate the stored Live override")
		}
		channel, _ = resolve(name, configs, nil)
	}
	catalog := providerLiveCatalog(name, provider, resolve)
	if err := validateLiveConfig(catalog); err != nil {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(err, "validate the provider Live catalog")
	}
	// An entry that omits its ratio bills the verified catalog base (the token
	// resolver falls back to the provider's ratio); it is never free.
	if cfg.Ratio <= 0 {
		cfg.Ratio = catalog.Ratio
	}
	if cfg.Ratio <= 0 {
		return LiveTariff{}, adaptor.ModelConfig{}, errors.Wrap(ErrRealtimePriceUnavailable, "no positive Live input price; an omitted or zero ratio is never a free tariff")
	}
	if cfg.CompletionRatio == 0 {
		cfg.CompletionRatio = catalog.CompletionRatio
	}
	source := LiveRateProvider
	if liveMinimumTextOutput(channel, LiveRateChannel).Priced() {
		source = LiveRateChannel
	}
	tariff := LiveTariff{TextOutput: liveMinimumTextOutput(cfg, source)}
	tariff.AudioInput, tariff.AudioOutput = liveAudioRates(channel.Audio, catalog.Audio, LiveRateChannel)
	switch {
	case channel.Image != nil && channel.Image.PromptRatio > 0:
		tariff.VisualInput = LiveRate{Multiplier: channel.Image.PromptRatio, Source: LiveRateChannel}
	case catalog.Image != nil && catalog.Image.PromptRatio > 0:
		tariff.VisualInput = LiveRate{Multiplier: catalog.Image.PromptRatio, Source: LiveRateProvider}
	case realtime.IsGeminiLiveModel(name):
		tariff.VisualInput = LiveRate{Multiplier: geminiLiveDocumentedVisualMultiplier, Source: LiveRateProvider}
	}
	return tariff, cfg, nil
}

// liveMinimumTextOutput reports the authored completion price at minimum
// usage. Parameters: cfg is the pinned token schedule and source its text
// provenance. Returns: the base or zero-threshold tier price, or a missing
// rate when positive thresholds would leave initial work without a price.
func liveMinimumTextOutput(cfg adaptor.ModelConfig, source LiveRateSource) LiveRate {
	minimum := pricing.ResolveEffectivePricingForUsageFromConfig(0, 0, cfg)
	if minimum.CompletionRatio <= 0 {
		return LiveRate{}
	}
	return LiveRate{Multiplier: minimum.CompletionRatio, Source: source}
}

// liveTextRates selects the author's applicable text prices, with a Live
// bound only when the receipt has no authored completion ratio. Parameters:
// cfg is the pinned schedule, textOutput its minimum-usage price, and input
// and output are the receipt token counts. Returns: effective input rate,
// completion multiplier and the upper-bound basis if it supplied the price.
func liveTextRates(cfg adaptor.ModelConfig, textOutput LiveRate, input, output int) (float64, float64, string) {
	effective := pricing.ResolveEffectivePricingForUsageFromConfig(input, output, cfg)
	if effective.CompletionRatio > 0 {
		return effective.InputRatio, effective.CompletionRatio, ""
	}
	return effective.InputRatio, textOutput.Multiplier, textOutput.Basis
}

// providerLiveCatalog returns the provider's own catalog entry for name with
// its active time window applied. The global catalog is deliberately not
// consulted: it may hold another host's tariff. Parameters: name, provider and
// resolve select the entry. Returns: the entry, or a zero configuration.
func providerLiveCatalog(name string, provider adaptor.Adaptor, resolve liveConfigResolver) adaptor.ModelConfig {
	if provider == nil {
		return adaptor.ModelConfig{}
	}
	if _, ok := provider.GetDefaultModelPricing()[name]; !ok {
		return adaptor.ModelConfig{}
	}
	cfg, _ := resolve(name, nil, provider)
	return cfg
}

// liveAudioRates resolves audio input and output field by field: a positive
// stated field wins, otherwise the inherited block's field. Parameters: stated
// is the higher-precedence block, inherited the provider block (nil for
// operator tariffs) and source the provenance of stated fields. Returns: the
// input multiplier (relative to text input) and the output multiplier
// (relative to text input, i.e. audio input times audio completion ratio).
func liveAudioRates(stated, inherited *adaptor.AudioPricingConfig, source LiveRateSource) (LiveRate, LiveRate) {
	pick := func(field func(*adaptor.AudioPricingConfig) float64) (float64, LiveRateSource) {
		if stated != nil && field(stated) > 0 {
			return field(stated), source
		}
		if inherited != nil && field(inherited) > 0 {
			return field(inherited), LiveRateProvider
		}
		return 0, LiveRateMissing
	}
	prompt, promptSource := pick(func(a *adaptor.AudioPricingConfig) float64 { return a.PromptRatio })
	if promptSource == LiveRateMissing {
		// Audio output is priced relative to audio input; without that base
		// neither direction has a price.
		return LiveRate{}, LiveRate{}
	}
	input := LiveRate{Multiplier: prompt, Source: promptSource}
	completion, completionSource := pick(func(a *adaptor.AudioPricingConfig) float64 { return a.CompletionRatio })
	if completionSource == LiveRateMissing {
		return input, LiveRate{}
	}
	outputSource := source
	if promptSource != source || completionSource != source {
		outputSource = LiveRateProvider
	}
	return input, LiveRate{Multiplier: prompt * completion, Source: outputSource}
}

// completeLiveUpperBounds fills missing modalities whose price Google's Live
// tariffs bound by another priced modality of the same model. Evidence, read
// 2026-12-09 from https://ai.google.dev/gemini-api/docs/pricing and
// https://cloud.google.com/vertex-ai/generative-ai/pricing: on every published
// Live model with both prices, image/video input costs at most audio input
// (3.x Live $1.00 vs $3.00; 2.5/2.0 Live $3.00 vs $3.00) and text output costs
// at most audio output ($4.50 vs $12.00; $2.00 vs $12.00). The bound never
// crosses models. Parameters: tariff is updated in place. Returns: none.
func completeLiveUpperBounds(tariff *LiveTariff) {
	if !tariff.VisualInput.Priced() && tariff.AudioInput.Priced() {
		tariff.VisualInput = LiveRate{Multiplier: tariff.AudioInput.Multiplier, Source: LiveRateUpperBound, Basis: LiveModalityAudioInput}
	}
	if !tariff.TextOutput.Priced() && tariff.AudioOutput.Priced() {
		tariff.TextOutput = LiveRate{Multiplier: tariff.AudioOutput.Multiplier, Source: LiveRateUpperBound, Basis: LiveModalityAudioOutput}
	}
}

// liveDurationPriceRejection explains why a Gemini Live tariff with any
// session-duration price is refused: Live receipts are token counts.
const liveDurationPriceRejection = "Live audio is token-priced; remove audio usd_per_second, paused_usd_per_second and video_input_usd_per_second"

// validLivePrice reports whether n is a usable stored price: nonnegative and
// finite. Parameters: n is a configured value. Returns: the verdict.
func validLivePrice(n float64) bool { return n >= 0 && !math.IsNaN(n) && !math.IsInf(n, 0) }

// validateLiveEntry rejects a persisted entry whose Live price fields are
// negative, NaN or infinite, or whose audio is duration-priced (Live receipts
// are token counts). Parameters: local is the raw channel entry. Returns: nil
// or an error wrapping ErrRealtimePriceUnavailable; nothing is clamped.
func validateLiveEntry(local model.ModelConfigLocal) error {
	values := []float64{local.Ratio, local.CompletionRatio}
	if local.Audio != nil {
		values = append(values, local.Audio.PromptRatio, local.Audio.CompletionRatio, local.Audio.UsdPerSecond, local.Audio.PausedUsdPerSecond,
			local.Audio.VideoInputUsdPerSecond)
		if local.Audio.UsdPerSecond != 0 || local.Audio.PausedUsdPerSecond != 0 || local.Audio.VideoInputUsdPerSecond != 0 {
			return errors.Wrap(ErrRealtimePriceUnavailable, liveDurationPriceRejection)
		}
	}
	if local.Image != nil {
		values = append(values, local.Image.PromptRatio)
	}
	for _, tier := range local.Tiers {
		values = append(values, tier.Ratio, tier.CompletionRatio)
	}
	return firstInvalidLivePrice(values)
}

// validateLiveConfig applies validateLiveEntry's rule to a resolved
// configuration, whose active time window may have replaced the entry's
// prices. Parameters: cfg is the effective configuration. Returns: nil or an
// error wrapping ErrRealtimePriceUnavailable.
func validateLiveConfig(cfg adaptor.ModelConfig) error {
	values := []float64{cfg.Ratio, cfg.CompletionRatio}
	if cfg.Audio != nil {
		values = append(values, cfg.Audio.PromptRatio, cfg.Audio.CompletionRatio, cfg.Audio.UsdPerSecond, cfg.Audio.PausedUsdPerSecond,
			cfg.Audio.VideoInputUsdPerSecond)
		if cfg.Audio.UsdPerSecond != 0 || cfg.Audio.PausedUsdPerSecond != 0 || cfg.Audio.VideoInputUsdPerSecond != 0 {
			return errors.Wrap(ErrRealtimePriceUnavailable, liveDurationPriceRejection)
		}
	}
	if cfg.Image != nil {
		values = append(values, cfg.Image.PromptRatio)
	}
	for _, tier := range cfg.Tiers {
		values = append(values, tier.Ratio, tier.CompletionRatio)
	}
	return firstInvalidLivePrice(values)
}

// firstInvalidLivePrice returns an error for the first invalid value.
// Parameters: values are configured prices. Returns: nil when all are valid.
func firstInvalidLivePrice(values []float64) error {
	for _, value := range values {
		if !validLivePrice(value) {
			return errors.Wrap(ErrRealtimePriceUnavailable, "invalid Live price: prices must be finite and nonnegative")
		}
	}
	return nil
}

// liveUpperBoundReason formats the billing reason of an upper-bound charge.
// Parameters: reasons are UpperBoundReasons entries actually used by a receipt.
// Returns: a stable reason string, or "" when none was used.
func liveUpperBoundReason(reasons []string) string {
	if len(reasons) == 0 {
		return ""
	}
	return "gemini_live_modality_upper_bound:" + strings.Join(reasons, ",")
}
