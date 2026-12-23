package model

import (
	"strings"

	"github.com/Laisky/errors/v2"
)

// imagePricingFault describes the first invalid number of an image tariff.
// Parameters: cfg is the image block. Returns: the message without the model's name,
// or empty when every number is valid.
func imagePricingFault(cfg *ImagePricingLocal) string {
	for _, field := range []struct {
		name     string
		negative bool
	}{
		{"price_per_image_usd", cfg.PricePerImageUsd < 0},
		{"prompt_ratio", cfg.PromptRatio < 0},
		{"prompt_token_limit", cfg.PromptTokenLimit < 0},
		{"min_images", cfg.MinImages < 0},
		{"max_images", cfg.MaxImages < 0},
	} {
		if field.negative {
			return "image " + field.name + " cannot be negative"
		}
	}
	if cfg.MinImages > 0 && cfg.MaxImages > 0 && cfg.MinImages > cfg.MaxImages {
		return "image min_images cannot exceed max_images"
	}
	return ""
}

// validateImagePricingLocal validates a channel's image tariff. Parameters: cfg
// is the image block (nil allowed) and modelName names the owning model. Returns:
// whether the block carries pricing data, or an error for an invalid field.
func validateImagePricingLocal(cfg *ImagePricingLocal, modelName string) (bool, error) {
	if cfg == nil {
		return false, nil
	}
	if fault := imagePricingFault(cfg); fault != "" {
		return false, errors.Errorf("%s for model %s", fault, modelName)
	}
	for _, table := range []struct {
		name        string
		multipliers map[string]float64
	}{{"size", cfg.SizeMultipliers}, {"quality", cfg.QualityMultipliers}} {
		for key, value := range table.multipliers {
			if strings.TrimSpace(key) == "" {
				return false, errors.Errorf("image %s multiplier key cannot be empty for model %s", table.name, modelName)
			}
			if value <= 0 {
				return false, errors.Errorf("image %s multiplier for %s (%s) must be positive", table.name, modelName, key)
			}
		}
	}
	for quality, sizes := range cfg.QualitySizeMultipliers {
		if strings.TrimSpace(quality) == "" {
			return false, errors.Errorf("image quality-size multiplier quality cannot be empty for model %s", modelName)
		}
		for size, value := range sizes {
			if strings.TrimSpace(size) == "" {
				return false, errors.Errorf("image quality-size multiplier size cannot be empty for model %s quality %s", modelName, quality)
			}
			if value <= 0 {
				return false, errors.Errorf("image quality-size multiplier for %s (%s/%s) must be positive", modelName, quality, size)
			}
		}
	}
	return hasImagePricingData(cfg), nil
}

// hasImagePricingData reports whether cfg states any image price, limit or
// multiplier. Parameters: cfg is the image block (nil allowed).
func hasImagePricingData(cfg *ImagePricingLocal) bool {
	return cfg != nil && (cfg.PricePerImageUsd > 0 || cfg.PromptRatio > 0 || cfg.PromptTokenLimit > 0 ||
		cfg.MinImages > 0 || cfg.MaxImages > 0 ||
		len(cfg.SizeMultipliers) > 0 || len(cfg.QualityMultipliers) > 0 || len(cfg.QualitySizeMultipliers) > 0)
}

// normalizeImagePricingLocal validates an image tariff and canonicalizes its size
// and quality keys. Parameters: cfg is the image block (nil allowed). Returns: a
// normalized copy, or an error for an invalid field.
func normalizeImagePricingLocal(cfg *ImagePricingLocal) (*ImagePricingLocal, error) {
	if cfg == nil {
		return nil, nil
	}
	if fault := imagePricingFault(cfg); fault != "" {
		return nil, errors.New(fault)
	}
	normalized := *cfg
	normalized.DefaultSize = normalizeImageSizeKey(cfg.DefaultSize)
	normalized.DefaultQuality = normalizeImageQualityKey(cfg.DefaultQuality)
	var err error
	if normalized.SizeMultipliers, err = normalizeImageMultipliers("size", cfg.SizeMultipliers, normalizeImageSizeKey); err != nil {
		return nil, errors.WithStack(err)
	}
	if normalized.QualityMultipliers, err = normalizeImageMultipliers("quality", cfg.QualityMultipliers, normalizeImageQualityKey); err != nil {
		return nil, errors.WithStack(err)
	}
	normalized.QualitySizeMultipliers = nil
	if len(cfg.QualitySizeMultipliers) > 0 {
		normalized.QualitySizeMultipliers = make(map[string]map[string]float64, len(cfg.QualitySizeMultipliers))
	}
	for rawQuality, sizes := range cfg.QualitySizeMultipliers {
		quality := normalizeImageQualityKey(rawQuality)
		if quality == "" {
			return nil, errors.Errorf("image quality-size multiplier quality cannot be empty (input: %q)", rawQuality)
		}
		if len(sizes) == 0 {
			continue
		}
		normalizedSizes := make(map[string]float64, len(sizes))
		for rawSize, value := range sizes {
			size := normalizeImageSizeKey(rawSize)
			if size == "" {
				return nil, errors.Errorf("image quality-size multiplier size cannot be empty (quality: %s)", rawQuality)
			}
			if value <= 0 {
				return nil, errors.Errorf("image quality-size multiplier for %s/%s must be positive", rawQuality, rawSize)
			}
			normalizedSizes[size] = value
		}
		normalized.QualitySizeMultipliers[quality] = normalizedSizes
	}
	return &normalized, nil
}

// normalizeImageMultipliers copies one multiplier table under canonical keys.
// Parameters: table names it in errors, multipliers is the operator's table and
// normalize canonicalizes a key. Returns: nil for an empty table, or an error for an
// empty key or a multiplier that is not positive.
func normalizeImageMultipliers(table string, multipliers map[string]float64, normalize func(string) string) (map[string]float64, error) {
	if len(multipliers) == 0 {
		return nil, nil
	}
	normalized := make(map[string]float64, len(multipliers))
	for raw, value := range multipliers {
		key := normalize(raw)
		if key == "" {
			return nil, errors.Errorf("image %s multiplier key cannot be empty (input: %q)", table, raw)
		}
		if value <= 0 {
			return nil, errors.Errorf("image %s multiplier for %s must be positive", table, raw)
		}
		normalized[key] = value
	}
	return normalized, nil
}

// normalizeImageSizeKey returns the canonical lower-case WxH spelling of an image
// size. Parameters: value is the operator's spelling.
func normalizeImageSizeKey(value string) string {
	return strings.NewReplacer("×", "x", "*", "x", " ", "").Replace(strings.TrimSpace(strings.ToLower(value)))
}

// normalizeImageQualityKey returns the canonical lower-case spelling of an image
// quality. Parameters: value is the operator's spelling.
func normalizeImageQualityKey(value string) string {
	return strings.TrimSpace(strings.ToLower(value))
}
