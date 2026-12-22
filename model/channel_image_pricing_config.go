package model

import (
	"strings"

	"github.com/Laisky/errors/v2"
)

// validateImagePricingLocal validates a channel's image tariff. Parameters: cfg
// is the image block (nil allowed) and modelName names the owning model. Returns:
// whether the block carries pricing data, or an error for an invalid field.
func validateImagePricingLocal(cfg *ImagePricingLocal, modelName string) (bool, error) {
	if cfg == nil {
		return false, nil
	}
	if cfg.PricePerImageUsd < 0 {
		return false, errors.Errorf("image price_per_image_usd cannot be negative for model %s", modelName)
	}
	if cfg.PromptRatio < 0 {
		return false, errors.Errorf("image prompt_ratio cannot be negative for model %s", modelName)
	}
	if cfg.PromptTokenLimit < 0 {
		return false, errors.Errorf("image prompt_token_limit cannot be negative for model %s", modelName)
	}
	if cfg.MinImages < 0 {
		return false, errors.Errorf("image min_images cannot be negative for model %s", modelName)
	}
	if cfg.MaxImages < 0 {
		return false, errors.Errorf("image max_images cannot be negative for model %s", modelName)
	}
	if cfg.MinImages > 0 && cfg.MaxImages > 0 && cfg.MinImages > cfg.MaxImages {
		return false, errors.Errorf("image min_images cannot exceed max_images for model %s", modelName)
	}
	if len(cfg.SizeMultipliers) > 0 {
		for key, value := range cfg.SizeMultipliers {
			if strings.TrimSpace(key) == "" {
				return false, errors.Errorf("image size multiplier key cannot be empty for model %s", modelName)
			}
			if value <= 0 {
				return false, errors.Errorf("image size multiplier for %s (%s) must be positive", modelName, key)
			}
		}
	}
	if len(cfg.QualityMultipliers) > 0 {
		for key, value := range cfg.QualityMultipliers {
			if strings.TrimSpace(key) == "" {
				return false, errors.Errorf("image quality multiplier key cannot be empty for model %s", modelName)
			}
			if value <= 0 {
				return false, errors.Errorf("image quality multiplier for %s (%s) must be positive", modelName, key)
			}
		}
	}
	if len(cfg.QualitySizeMultipliers) > 0 {
		for quality, sizeMap := range cfg.QualitySizeMultipliers {
			if strings.TrimSpace(quality) == "" {
				return false, errors.Errorf("image quality-size multiplier quality cannot be empty for model %s", modelName)
			}
			for size, value := range sizeMap {
				if strings.TrimSpace(size) == "" {
					return false, errors.Errorf("image quality-size multiplier size cannot be empty for model %s quality %s", modelName, quality)
				}
				if value <= 0 {
					return false, errors.Errorf("image quality-size multiplier for %s (%s/%s) must be positive", modelName, quality, size)
				}
			}
		}
	}
	return hasImagePricingData(cfg), nil
}

// hasImagePricingData reports whether cfg states any image price, limit or
// multiplier. Parameters: cfg is the image block (nil allowed).
func hasImagePricingData(cfg *ImagePricingLocal) bool {
	if cfg == nil {
		return false
	}
	if cfg.PricePerImageUsd > 0 || cfg.PromptRatio > 0 || cfg.PromptTokenLimit > 0 {
		return true
	}
	if cfg.MinImages > 0 || cfg.MaxImages > 0 {
		return true
	}
	return len(cfg.SizeMultipliers) > 0 || len(cfg.QualityMultipliers) > 0 || len(cfg.QualitySizeMultipliers) > 0
}

// normalizeImagePricingLocal validates an image tariff and canonicalizes its size
// and quality keys. Parameters: cfg is the image block (nil allowed). Returns: a
// normalized copy, or an error for an invalid field.
func normalizeImagePricingLocal(cfg *ImagePricingLocal) (*ImagePricingLocal, error) {
	if cfg == nil {
		return nil, nil
	}
	if cfg.PricePerImageUsd < 0 {
		return nil, errors.New("image price_per_image_usd cannot be negative")
	}
	if cfg.PromptRatio < 0 {
		return nil, errors.New("image prompt_ratio cannot be negative")
	}
	if cfg.PromptTokenLimit < 0 {
		return nil, errors.New("image prompt_token_limit cannot be negative")
	}
	if cfg.MinImages < 0 {
		return nil, errors.New("image min_images cannot be negative")
	}
	if cfg.MaxImages < 0 {
		return nil, errors.New("image max_images cannot be negative")
	}
	if cfg.MinImages > 0 && cfg.MaxImages > 0 && cfg.MinImages > cfg.MaxImages {
		return nil, errors.New("image min_images cannot exceed max_images")
	}
	normalized := &ImagePricingLocal{
		PricePerImageUsd: cfg.PricePerImageUsd,
		PromptRatio:      cfg.PromptRatio,
		PromptTokenLimit: cfg.PromptTokenLimit,
		MinImages:        cfg.MinImages,
		MaxImages:        cfg.MaxImages,
	}
	if trimmed := strings.TrimSpace(cfg.DefaultSize); trimmed != "" {
		normalized.DefaultSize = normalizeImageSizeKey(trimmed)
	}
	if trimmedQuality := strings.TrimSpace(cfg.DefaultQuality); trimmedQuality != "" {
		normalized.DefaultQuality = normalizeImageQualityKey(trimmedQuality)
	}
	if len(cfg.SizeMultipliers) > 0 {
		normalized.SizeMultipliers = make(map[string]float64, len(cfg.SizeMultipliers))
		for raw, value := range cfg.SizeMultipliers {
			key := normalizeImageSizeKey(raw)
			if key == "" {
				return nil, errors.Errorf("image size multiplier key cannot be empty (input: %q)", raw)
			}
			if value <= 0 {
				return nil, errors.Errorf("image size multiplier for %s must be positive", raw)
			}
			normalized.SizeMultipliers[key] = value
		}
	}
	if len(cfg.QualityMultipliers) > 0 {
		normalized.QualityMultipliers = make(map[string]float64, len(cfg.QualityMultipliers))
		for raw, value := range cfg.QualityMultipliers {
			key := normalizeImageQualityKey(raw)
			if key == "" {
				return nil, errors.Errorf("image quality multiplier key cannot be empty (input: %q)", raw)
			}
			if value <= 0 {
				return nil, errors.Errorf("image quality multiplier for %s must be positive", raw)
			}
			normalized.QualityMultipliers[key] = value
		}
	}
	if len(cfg.QualitySizeMultipliers) > 0 {
		normalized.QualitySizeMultipliers = make(map[string]map[string]float64, len(cfg.QualitySizeMultipliers))
		for rawQuality, sizeMap := range cfg.QualitySizeMultipliers {
			qualityKey := normalizeImageQualityKey(rawQuality)
			if qualityKey == "" {
				return nil, errors.Errorf("image quality-size multiplier quality cannot be empty (input: %q)", rawQuality)
			}
			if len(sizeMap) == 0 {
				continue
			}
			normalizedSizes := make(map[string]float64, len(sizeMap))
			for rawSize, value := range sizeMap {
				sizeKey := normalizeImageSizeKey(rawSize)
				if sizeKey == "" {
					return nil, errors.Errorf("image quality-size multiplier size cannot be empty (quality: %s)", rawQuality)
				}
				if value <= 0 {
					return nil, errors.Errorf("image quality-size multiplier for %s/%s must be positive", rawQuality, rawSize)
				}
				normalizedSizes[sizeKey] = value
			}
			if len(normalizedSizes) > 0 {
				normalized.QualitySizeMultipliers[qualityKey] = normalizedSizes
			}
		}
	}
	return normalized, nil
}

// normalizeImageSizeKey returns the canonical lower-case WxH spelling of an image
// size. Parameters: value is the operator's spelling.
func normalizeImageSizeKey(value string) string {
	trimmed := strings.TrimSpace(strings.ToLower(value))
	trimmed = strings.ReplaceAll(trimmed, "×", "x")
	trimmed = strings.ReplaceAll(trimmed, "*", "x")
	trimmed = strings.ReplaceAll(trimmed, " ", "")
	return trimmed
}

// normalizeImageQualityKey returns the canonical lower-case spelling of an image
// quality. Parameters: value is the operator's spelling.
func normalizeImageQualityKey(value string) string {
	return strings.TrimSpace(strings.ToLower(value))
}
