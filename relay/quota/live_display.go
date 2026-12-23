package quota

import (
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/pricing"
)

// HasLiveOnlyDisplayTariff reports whether the model display represents native
// Live rather than a shared REST contract. Parameters: name is the mapped
// model and provider the pricing adaptor. Returns: true only for known native
// Live-only IDs, not arbitrary operator IDs that may also serve REST.
func HasLiveOnlyDisplayTariff(name string, provider adaptor.Adaptor) bool {
	return usesGeminiRealtimePricing(provider) && adaptor.IsLiveOnlyGoogleModel(name)
}

// LiveDisplaySchedule exposes the authored token schedule and the base-tier
// text rate. Consumers apply the audio-derived text bound only where the
// authored schedule has no text output rate.
type LiveDisplaySchedule struct {
	Authored       adaptor.ModelConfig
	BaseTextOutput LiveRate
}

// ResolveLiveDisplaySchedule quotes native Live text tariffs for display.
// Parameters: name, configs and provider identify the model. A non-nil at
// selects real request-time pricing; otherwise an optional chosen overlay
// previews the base or a single window, with channelWindow marking its layer.
// Returns: the shared tariff and schedule, or the regular pricing refusal.
func ResolveLiveDisplaySchedule(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at *time.Time, overlay *adaptor.ModelConfig, channelWindow bool) (LiveDisplaySchedule, error) {
	var tariff LiveTariff
	var cfg adaptor.ModelConfig
	var err error
	if at != nil {
		tariff, cfg, err = ResolveLiveTariff(name, configs, provider, *at)
	} else {
		tariff, cfg, err = resolveLiveScheduleWith(name, configs, provider, func(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor) (adaptor.ModelConfig, bool) {
			cfg, ok := pricing.ResolveUnwindowedModelConfig(name, configs, provider)
			_, fromChannel := configs[name]
			if ok && overlay != nil && fromChannel == channelWindow {
				cfg = pricing.ApplyTimeWindowOverlay(cfg, *overlay)
			}
			return cfg, ok
		})
	}
	if err != nil {
		return LiveDisplaySchedule{}, errors.Wrap(err, "display the Live tariff")
	}
	if err := validateLiveSessionModality(name, tariff); err != nil {
		return LiveDisplaySchedule{}, errors.Wrap(err, "validate the displayed Live tariff")
	}
	return LiveDisplaySchedule{Authored: cfg, BaseTextOutput: tariff.TextOutput}, nil
}

// TextPrices quotes exactly what a receipt with the selected token counts
// would pay for one text token of each direction. Parameters: input and
// output are the receipt's total counts in both directions. Returns: the
// input and output rates and the upper-bound basis when it supplies output.
func (s LiveDisplaySchedule) TextPrices(input, output int) (float64, float64, string) {
	in, completion, basis := liveTextRates(pricing.ResolveEffectivePricingForUsageFromConfig(input, output, s.Authored), s.BaseTextOutput)
	return in, in * completion, basis
}
