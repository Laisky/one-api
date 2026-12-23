package pricing

import (
	"cmp"
	"time"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// ResolveImagePricing resolves an image tariff and its request defaults.
// Parameters: modelName identifies the model, channelConfigs holds operator
// overrides, provider supplies defaults, and at is the request start time.
// Returns: a private configuration and whether any image data exists. Tariffs
// retain channel/provider/global precedence; request-only overrides do not erase
// a tariff, and price-only overrides do not erase the provider's request defaults.
func ResolveImagePricing(modelName string, channelConfigs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (*adaptor.ImagePricingConfig, bool) {
	modelName = entryName(modelName, channelConfigs, provider)
	var lower *adaptor.ImagePricingConfig
	for cfg := range tariffLayers(modelName, nil, provider, at) {
		if hasImageConfiguration(cfg.Image) {
			lower = cfg.Image
			break
		}
	}

	localModel, exists := channelConfigs[modelName]
	if !exists {
		return lower, lower != nil
	}
	local := ApplyTimeWindow(ConvertLocalModelConfig(localModel), at).Image
	if !hasImageConfiguration(local) {
		return lower, lower != nil
	}
	if hasImageTariff(local) {
		// An explicit tariff is a complete billing override, not an additive
		// surcharge. Inherit request defaults only, never price multipliers.
		fillImageRequestDefaults(local, lower)
		return local, true
	}
	if lower == nil {
		return local, true
	}
	// The entry's request defaults do not change the billing policy, so they
	// overlay the selected tariff, whose dated transition is applied already.
	fillImageRequestDefaults(local, lower)
	lower.DefaultSize, lower.DefaultQuality = local.DefaultSize, local.DefaultQuality
	lower.PromptTokenLimit, lower.MinImages, lower.MaxImages = local.PromptTokenLimit, local.MinImages, local.MaxImages
	return lower, true
}

// hasImageTariff distinguishes billing overrides from request defaults.
// Parameters: cfg is optional image metadata. Returns: true for explicit
// prices, multiplier tables, or a megapixel tariff; this function does not
// validate their values.
func hasImageTariff(cfg *adaptor.ImagePricingConfig) bool {
	return cfg != nil && (cfg.PricePerImageUsd != 0 || cfg.PromptRatio != 0 || cfg.Megapixel != nil ||
		len(cfg.SizeMultipliers) > 0 || len(cfg.QualityMultipliers) > 0 || len(cfg.QualitySizeMultipliers) > 0)
}

// hasImageConfiguration detects tariff or request metadata, including defaults
// omitted by the legacy HasData predicate. Parameters: cfg may be nil.
// Returns: whether cfg has any effective image setting.
func hasImageConfiguration(cfg *adaptor.ImagePricingConfig) bool {
	return cfg != nil && (hasImageTariff(cfg) || cfg.DefaultSize != "" || cfg.DefaultQuality != "" ||
		cfg.PromptTokenLimit != 0 || cfg.MinImages != 0 || cfg.MaxImages != 0)
}

// fillImageRequestDefaults fills only missing non-price fields in a private copy.
// Parameters: dst is mutated and src may be nil. Returns: none; prices and
// multiplier maps are never inherited over an explicit operator tariff.
func fillImageRequestDefaults(dst, src *adaptor.ImagePricingConfig) {
	if src == nil {
		return
	}
	dst.DefaultSize = cmp.Or(dst.DefaultSize, src.DefaultSize)
	dst.DefaultQuality = cmp.Or(dst.DefaultQuality, src.DefaultQuality)
	dst.PromptTokenLimit = cmp.Or(dst.PromptTokenLimit, src.PromptTokenLimit)
	dst.MinImages = cmp.Or(dst.MinImages, src.MinImages)
	dst.MaxImages = cmp.Or(dst.MaxImages, src.MaxImages)
}
