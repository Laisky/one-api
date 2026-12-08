package controller

import (
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
)

// applyLocalTokenDisplayOverride aligns local token schedules/cache tariffs with
// billing without changing native media/unit tariff display. Parameters: local
// and converted are the saved tariff; prices are current display values;
// hasUnit/hasMedia describe the selected display unit; catalogCache reports
// that the model's token settlement keeps the catalog cache-hit price an entry
// omits (strict GPT Image), and convert quotes a ratio.
// Returns: whether to discard an inherited schedule and the effective cache price.
func applyLocalTokenDisplayOverride(local model.ModelConfigLocal, converted adaptor.ModelConfig, inputPrice, cachedPrice float64, hasUnit, hasMedia, catalogCache bool, convert func(float64) float64) (bool, float64) {
	// Token billing selects the local config wholesale, also for a model that
	// additionally has a unit or media tariff (audio-capable chat models bill
	// their text tokens this way): cache-hit prices are not inherited from the
	// provider's defaults.
	if !catalogCache {
		cachedPrice = inputPrice
		if local.CachedInputRatio < 0 {
			cachedPrice = 0
		} else if local.CachedInputRatio > 0 {
			cachedPrice = convert(local.CachedInputRatio)
		}
	}
	if hasUnit || hasMedia {
		// Preserve the existing explicit native tariff schedule boundary.
		explicitNative := converted.PerCall != nil || converted.PerPage != nil ||
			(converted.Audio != nil && converted.Audio.HasData()) || local.Ratio != 0
		return hasUnit && explicitNative, cachedPrice
	}
	return true, cachedPrice
}
