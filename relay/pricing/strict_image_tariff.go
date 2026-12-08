package pricing

import (
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// UsesStrictGPTImageTokenBilling reports whether name is a verified GPT Image
// 2.5/2.6 token-priced ID settled under the strict policy: provider token
// buckets replace the reservation, admission reserves the operator per-image
// fallback or the calculator-derived default, and unused reservation is
// refunded. Parameters: name is the mapped provider model. Returns: whether
// the strict policy applies.
func UsesStrictGPTImageTokenBilling(name string) bool {
	switch name {
	case "gpt-image-2.5-sunburst", "gpt-image-2.5-sunburst-2026-09-08",
		"gpt-image-2.5-flare", "gpt-image-2.5-flare-2026-09-08",
		"gpt-image-2.6-sunburst", "gpt-image-2.6-flare":
		return true
	default:
		return false
	}
}

// ResolveStrictGPTImageTokenTariff captures the token tariff strict GPT Image
// settlement prices a receipt with at request start: the provider (or global)
// configuration with the channel's input and completion ratios and, when the
// channel sets them, its cached-input price, tiers and image prompt ratio, so
// an entry without cached_input_ratio keeps the catalog cached-text price.
// Parameters: name selects the model, configs and ratios are the channel
// model_configs and scalar input ratios, provider supplies defaults, and at
// anchors time windows. Returns: a private configuration, empty for a model
// outside the strict policy.
func ResolveStrictGPTImageTokenTariff(name string, configs map[string]model.ModelConfigLocal, ratios map[string]float64, provider adaptor.Adaptor, at time.Time) adaptor.ModelConfig {
	return resolveStrictGPTImageTokenTariff(name, configs, ratios, provider, at, true)
}

// resolveStrictGPTImageTokenTariff implements ResolveStrictGPTImageTokenTariff.
// Parameters are those of ResolveStrictGPTImageTokenTariff plus windowed,
// which selects request-time windows (true) or the unwindowed schedule.
// Returns: the strict token tariff.
func resolveStrictGPTImageTokenTariff(name string, configs map[string]model.ModelConfigLocal, ratios map[string]float64, provider adaptor.Adaptor, at time.Time, windowed bool) adaptor.ModelConfig {
	if !UsesStrictGPTImageTokenBilling(name) {
		return adaptor.ModelConfig{}
	}
	apply, applyRatio := withoutTimeWindow, withoutTimeWindow
	if windowed {
		apply, applyRatio = ApplyTimeWindow, ApplyTimeWindowRatioOnly
	}
	base, _ := resolveModelConfig(name, nil, provider, at, apply)
	resolved, _ := resolveModelConfig(name, configs, provider, at, apply)
	base.Ratio = resolveModelRatio(name, configs, ratios, provider, at, applyRatio)
	base.CompletionRatio = resolveCompletionRatio(name, configs, nil, provider, at, applyRatio)
	if resolved.CachedInputRatio != 0 {
		base.CachedInputRatio = resolved.CachedInputRatio
	}
	if len(resolved.Tiers) > 0 {
		base.Tiers = resolved.Tiers
	}
	if resolved.Image != nil && resolved.Image.PromptRatio != 0 {
		if base.Image == nil {
			base.Image = &adaptor.ImagePricingConfig{}
		}
		base.Image.PromptRatio = resolved.Image.PromptRatio
	}
	return base
}
