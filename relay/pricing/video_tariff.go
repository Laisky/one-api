package pricing

import (
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// VideoTariff is the unit the video relay bills one generation by. At most one
// of PerCall, QuotaPerCall and PerSecond is set; none is set when the model
// has no video tariff, which the relay refuses.
type VideoTariff struct {
	// PerCall is a flat tariff in USD per thousand generations.
	PerCall *adaptor.PerCallPricingConfig
	// QuotaPerCall is a channel scalar ratio that prices a provider per-call
	// model in quota per generation (a legacy administrator override).
	QuotaPerCall float64
	// PerSecond is the per-second tariff with its resolution multipliers.
	PerSecond *adaptor.VideoPricingConfig
	// FromProviderLayer reports that the selected unit comes from the provider
	// (or global) layer although the channel has an entry for the model, so the
	// provider's time windows, not the entry's, reprice it.
	FromProviderLayer bool
}

// ResolveVideoTariff resolves the unit and tariff the video relay bills a
// generation of modelName by at the request time. A channel per_call tariff
// wins; a provider per-call model keeps per-call billing, priced by a channel
// scalar ratio as quota per call when the entry sets one and by the provider
// tariff otherwise, unless the entry sets a video block; a per-second model
// uses the channel video block, then the provider's. Parameters: modelName is
// the mapped model, channelConfigs the channel model_configs, provider the
// pricing adaptor and at the request start. Returns: the selected tariff.
func ResolveVideoTariff(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) VideoTariff {
	return resolveVideoTariff(modelName, channelConfigs, provider, at, ApplyTimeWindow)
}

// resolveVideoTariff implements ResolveVideoTariff. Parameters are those of
// ResolveVideoTariff plus apply, the time-window step. Returns: the tariff.
func resolveVideoTariff(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time, apply func(adaptor.ModelConfig, time.Time) adaptor.ModelConfig) VideoTariff {
	lower, lowerKnown := resolveModelConfig(modelName, nil, provider, at, apply)
	resolved, known := resolveModelConfig(modelName, channelConfigs, provider, at, apply)
	if !known {
		resolved, known = lower, lowerKnown
	}
	return selectVideoTariff(resolved, known, lower, lowerKnown)
}

// selectVideoTariff applies the video relay's unit precedence to resolved
// configurations. Parameters: resolved is the channel-resolved configuration
// and known whether any layer resolved it; lower is the provider (or global)
// configuration and lowerKnown whether it exists. Returns: the tariff.
func selectVideoTariff(resolved adaptor.ModelConfig, known bool, lower adaptor.ModelConfig, lowerKnown bool) VideoTariff {
	switch {
	case known && resolved.PerCall != nil:
		return VideoTariff{PerCall: resolved.PerCall}
	case lowerKnown && lower.PerCall != nil && resolved.Video == nil:
		// A scalar administrator override for a per-call model is quota per
		// call, not quota per token and not a reason to fall back to
		// per-second pricing. Metadata alone must not turn a paid provider
		// task into a free one: explicit per_call {} is the way to make it free.
		if resolved.Ratio != 0 {
			return VideoTariff{QuotaPerCall: resolved.Ratio}
		}
		return VideoTariff{PerCall: lower.PerCall, FromProviderLayer: true}
	case known && resolved.Video != nil && resolved.Video.HasData():
		return VideoTariff{PerSecond: resolved.Video}
	case lowerKnown && lower.Video != nil && lower.Video.HasData():
		// A channel entry without a video block (a scalar ratio, say) keeps
		// the provider's per-second tariff; a channel video block replaces it.
		return VideoTariff{PerSecond: lower.Video, FromProviderLayer: true}
	}
	return VideoTariff{}
}
