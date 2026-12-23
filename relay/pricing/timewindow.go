package pricing

import (
	"cmp"
	"maps"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
)

var timeWindowLocationCache sync.Map

// ApplyTimeWindow applies the first matching time-of-day pricing overlay.
// Parameters: cfg is the resolved base model config and at is the request start time.
// Returns: cfg unchanged when no windows exist or match, otherwise a merged config with TimeWindows cleared.
func ApplyTimeWindow(cfg adaptor.ModelConfig, at time.Time) adaptor.ModelConfig {
	return applyTimeWindow(cfg, at, false)
}

// ApplyTimeWindowRatioOnly applies the first matching overlay for token-only billing.
// Parameters: cfg is the resolved base model config and at is the request start time.
// Returns: cfg unchanged when no windows exist or match, otherwise a scalar/tier merged config with TimeWindows cleared.
func ApplyTimeWindowRatioOnly(cfg adaptor.ModelConfig, at time.Time) adaptor.ModelConfig {
	return applyTimeWindow(cfg, at, true)
}

// ApplyTimeWindowOverlay merges one window's sparse overlay into cfg exactly as
// ApplyTimeWindow does when that window is the first match, so a price display
// can quote any window's tariff with billing's own merge rules instead of
// reimplementing them. Parameters: cfg is the unwindowed configuration and
// overlay the window's overlay. Returns: a merged clone with TimeWindows cleared.
func ApplyTimeWindowOverlay(cfg, overlay adaptor.ModelConfig) adaptor.ModelConfig {
	return mergePricing(cfg, overlay)
}

// ActiveTimeWindowName returns the first window name that matches at.
// Parameters: cfg is the resolved model config and at is the instant to evaluate.
// Returns: the matching window name, or an empty string when no named window is active.
func ActiveTimeWindowName(cfg adaptor.ModelConfig, at time.Time) string {
	for _, window := range cfg.TimeWindows {
		if MatchTimeWindow(window, at) {
			return window.Name
		}
	}
	return ""
}

// MatchTimeWindow reports whether a time window matches an instant.
// Parameters: window is the pricing window and at is the instant to evaluate.
// Returns: true when date, weekday, and clock ranges all match.
func MatchTimeWindow(window adaptor.TimeWindow, at time.Time) bool {
	matched, err := matchWindow(window, at)
	return err == nil && matched
}

func applyTimeWindow(cfg adaptor.ModelConfig, at time.Time, ratioOnly bool) adaptor.ModelConfig {
	if len(cfg.TimeWindows) == 0 {
		return cfg
	}
	if at.IsZero() {
		at = time.Now()
	}
	for _, window := range cfg.TimeWindows {
		matched, err := matchWindow(window, at)
		if err != nil {
			continue
		}
		if !matched {
			continue
		}
		if ratioOnly {
			return mergePricingRatioOnly(cfg, window.Overlay)
		}
		return mergePricing(cfg, window.Overlay)
	}
	return cfg
}

func matchWindow(window adaptor.TimeWindow, at time.Time) (bool, error) {
	loc, err := loadLocationCached(window.TimeZone)
	if err != nil {
		return false, err
	}
	local := at.In(loc)

	if window.DateFrom != "" || window.DateTo != "" {
		localDate := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
		if window.DateFrom != "" {
			from, err := time.ParseInLocation("2006-01-02", window.DateFrom, loc)
			if err != nil {
				return false, errors.WithStack(err)
			}
			if localDate.Before(from) {
				return false, nil
			}
		}
		if window.DateTo != "" {
			to, err := time.ParseInLocation("2006-01-02", window.DateTo, loc)
			if err != nil {
				return false, errors.WithStack(err)
			}
			if !localDate.Before(to) {
				return false, nil
			}
		}
	}

	if len(window.DaysOfWeek) > 0 {
		weekday := int(local.Weekday())
		found := false
		for _, day := range window.DaysOfWeek {
			if day == weekday {
				found = true
				break
			}
		}
		if !found {
			return false, nil
		}
	}

	if len(window.Ranges) == 0 {
		return false, nil
	}
	tod := local.Hour()*60 + local.Minute()
	for _, clockRange := range window.Ranges {
		start, err := parseClockMinutes(clockRange.Start)
		if err != nil {
			return false, err
		}
		end, err := parseClockMinutes(clockRange.End)
		if err != nil {
			return false, err
		}
		if start == end {
			return true, nil
		}
		if start < end {
			if tod >= start && tod < end {
				return true, nil
			}
			continue
		}
		if tod >= start || tod < end {
			return true, nil
		}
	}
	return false, nil
}

func parseClockMinutes(value string) (int, error) {
	parsed, err := time.Parse("15:04", value)
	if err != nil {
		return 0, errors.WithStack(err)
	}
	return parsed.Hour()*60 + parsed.Minute(), nil
}

func loadLocationCached(tz string) (*time.Location, error) {
	if tz == "" {
		tz = "UTC"
	}
	if cached, ok := timeWindowLocationCache.Load(tz); ok {
		return cached.(*time.Location), nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	actual, _ := timeWindowLocationCache.LoadOrStore(tz, loc)
	return actual.(*time.Location), nil
}

func mergePricingRatioOnly(base adaptor.ModelConfig, overlay adaptor.ModelConfig) adaptor.ModelConfig {
	merged := base.Clone()
	mergeScalarPricing(&merged, overlay)
	if len(overlay.Tiers) > 0 {
		merged.Tiers = append([]adaptor.ModelRatioTier(nil), overlay.Tiers...)
	}
	merged.Embedding = mergeEmbeddingPricing(merged.Embedding, overlay.Embedding)
	merged.Video = nil
	merged.Audio = nil
	merged.Image = nil
	merged.PerCall = nil
	merged.PerPage = nil
	merged.TimeWindows = nil
	return merged
}

func mergePricing(base adaptor.ModelConfig, overlay adaptor.ModelConfig) adaptor.ModelConfig {
	merged := base.Clone()
	mergeScalarPricing(&merged, overlay)
	if len(overlay.Tiers) > 0 {
		merged.Tiers = append([]adaptor.ModelRatioTier(nil), overlay.Tiers...)
	}
	merged.Video = mergeVideoPricing(merged.Video, overlay.Video)
	merged.Audio = mergeAudioPricing(merged.Audio, overlay.Audio)
	merged.Image = mergeImagePricing(merged.Image, overlay.Image)
	merged.Embedding = mergeEmbeddingPricing(merged.Embedding, overlay.Embedding)
	merged.PerCall = mergePerCallPricing(merged.PerCall, overlay.PerCall)
	merged.PerPage = mergePerPagePricing(merged.PerPage, overlay.PerPage)
	merged.TimeWindows = nil
	return merged
}

// mergeScalarPricing merges a window's token prices and processing-tier
// multipliers onto base. Parameters: base is the config to update, a private
// copy, and overlay the window's sparse overlay. Returns: nothing.
func mergeScalarPricing(base *adaptor.ModelConfig, overlay adaptor.ModelConfig) {
	base.Ratio = cmp.Or(overlay.Ratio, base.Ratio)
	base.CompletionRatio = cmp.Or(overlay.CompletionRatio, base.CompletionRatio)
	base.CachedInputRatio = cmp.Or(overlay.CachedInputRatio, base.CachedInputRatio)
	base.CacheWrite5mRatio = cmp.Or(overlay.CacheWrite5mRatio, base.CacheWrite5mRatio)
	base.CacheWrite1hRatio = cmp.Or(overlay.CacheWrite1hRatio, base.CacheWrite1hRatio)
	base.CacheWrite12hRatio = cmp.Or(overlay.CacheWrite12hRatio, base.CacheWrite12hRatio)
	if len(overlay.ServiceTiers) > 0 {
		// A window states only the processing tiers it reprices.
		tiers := make(map[string]adaptor.ServiceTierPricing, len(base.ServiceTiers)+len(overlay.ServiceTiers))
		maps.Copy(tiers, base.ServiceTiers)
		maps.Copy(tiers, overlay.ServiceTiers)
		base.ServiceTiers = tiers
	}
}

// mergeVideoPricing deep-merges a sparse time-window video overlay onto base.
// Parameters: base is the inherited block and overlay the window's block.
// Returns: a clone in which every non-zero overlay field replaces its base value.
func mergeVideoPricing(base *adaptor.VideoPricingConfig, overlay *adaptor.VideoPricingConfig) *adaptor.VideoPricingConfig {
	if overlay == nil {
		return base
	}
	if base == nil {
		return overlay.Clone()
	}
	merged := base.Clone()
	if overlay.TotalUsd != 0 || overlay.TotalUsdDecimal != "" {
		// A total quote's float and decimal forms describe one pricing choice.
		// Replacing either form must not leave the inherited form behind.
		merged.TotalUsd = overlay.TotalUsd
		merged.TotalUsdDecimal = overlay.TotalUsdDecimal
	}
	merged.PerSecondUsd = cmp.Or(overlay.PerSecondUsd, merged.PerSecondUsd)
	merged.InputImageUsd = cmp.Or(overlay.InputImageUsd, merged.InputImageUsd)
	merged.BaseResolution = cmp.Or(overlay.BaseResolution, merged.BaseResolution)
	merged.OutputTokenRatio = cmp.Or(overlay.OutputTokenRatio, merged.OutputTokenRatio)
	merged.ResolutionMultipliers = mergeFloatMap(merged.ResolutionMultipliers, overlay.ResolutionMultipliers)
	return merged
}

func mergeAudioPricing(base *adaptor.AudioPricingConfig, overlay *adaptor.AudioPricingConfig) *adaptor.AudioPricingConfig {
	if overlay == nil {
		return base
	}
	if base == nil {
		return overlay.Clone()
	}
	merged := base.Clone()
	merged.PromptRatio = cmp.Or(overlay.PromptRatio, merged.PromptRatio)
	merged.CompletionRatio = cmp.Or(overlay.CompletionRatio, merged.CompletionRatio)
	merged.PromptTokensPerSecond = cmp.Or(overlay.PromptTokensPerSecond, merged.PromptTokensPerSecond)
	merged.CompletionTokensPerSecond = cmp.Or(overlay.CompletionTokensPerSecond, merged.CompletionTokensPerSecond)
	merged.UsdPerSecond = cmp.Or(overlay.UsdPerSecond, merged.UsdPerSecond)
	merged.PausedUsdPerSecond = cmp.Or(overlay.PausedUsdPerSecond, merged.PausedUsdPerSecond)
	merged.VideoInputUsdPerSecond = cmp.Or(overlay.VideoInputUsdPerSecond, merged.VideoInputUsdPerSecond)
	merged.SpokenReplyTextFree = merged.SpokenReplyTextFree || overlay.SpokenReplyTextFree
	if overlay.InputUnit != "" {
		merged.InputUnit = overlay.InputUnit
		merged.InputPriceUsd = overlay.InputPriceUsd
		merged.InputPriceQuantity = overlay.InputPriceQuantity
		merged.MinimumBillableSeconds = overlay.MinimumBillableSeconds
		merged.BillingIncrementSeconds = overlay.BillingIncrementSeconds
		if overlay.InputUnit == "seconds" {
			merged.UsdPerSecond = overlay.UsdPerSecond
		}
	}
	merged.InputPriceUsd = cmp.Or(overlay.InputPriceUsd, merged.InputPriceUsd)
	merged.MinimumBillableSeconds = cmp.Or(overlay.MinimumBillableSeconds, merged.MinimumBillableSeconds)
	merged.BillingIncrementSeconds = cmp.Or(overlay.BillingIncrementSeconds, merged.BillingIncrementSeconds)
	return merged
}

func mergeImagePricing(base *adaptor.ImagePricingConfig, overlay *adaptor.ImagePricingConfig) *adaptor.ImagePricingConfig {
	if overlay == nil {
		return base
	}
	if base == nil {
		return overlay.Clone()
	}
	merged := base.Clone()
	merged.PricePerImageUsd = cmp.Or(overlay.PricePerImageUsd, merged.PricePerImageUsd)
	merged.PromptRatio = cmp.Or(overlay.PromptRatio, merged.PromptRatio)
	merged.DefaultSize = cmp.Or(overlay.DefaultSize, merged.DefaultSize)
	merged.DefaultQuality = cmp.Or(overlay.DefaultQuality, merged.DefaultQuality)
	merged.PromptTokenLimit = cmp.Or(overlay.PromptTokenLimit, merged.PromptTokenLimit)
	merged.MinImages = cmp.Or(overlay.MinImages, merged.MinImages)
	merged.MaxImages = cmp.Or(overlay.MaxImages, merged.MaxImages)
	merged.SizeMultipliers = mergeFloatMap(merged.SizeMultipliers, overlay.SizeMultipliers)
	merged.QualityMultipliers = mergeFloatMap(merged.QualityMultipliers, overlay.QualityMultipliers)
	merged.QualitySizeMultipliers = mergeNestedFloatMap(merged.QualitySizeMultipliers, overlay.QualitySizeMultipliers)
	return merged
}

func mergeEmbeddingPricing(base *adaptor.EmbeddingPricingConfig, overlay *adaptor.EmbeddingPricingConfig) *adaptor.EmbeddingPricingConfig {
	if overlay == nil {
		return base
	}
	if base == nil {
		return overlay.Clone()
	}
	merged := base.Clone()
	merged.TextTokenRatio = cmp.Or(overlay.TextTokenRatio, merged.TextTokenRatio)
	merged.ImageTokenRatio = cmp.Or(overlay.ImageTokenRatio, merged.ImageTokenRatio)
	merged.AudioTokenRatio = cmp.Or(overlay.AudioTokenRatio, merged.AudioTokenRatio)
	merged.VideoTokenRatio = cmp.Or(overlay.VideoTokenRatio, merged.VideoTokenRatio)
	merged.DocumentTokenRatio = cmp.Or(overlay.DocumentTokenRatio, merged.DocumentTokenRatio)
	merged.UsdPerImage = cmp.Or(overlay.UsdPerImage, merged.UsdPerImage)
	merged.UsdPerAudioSecond = cmp.Or(overlay.UsdPerAudioSecond, merged.UsdPerAudioSecond)
	merged.UsdPerVideoFrame = cmp.Or(overlay.UsdPerVideoFrame, merged.UsdPerVideoFrame)
	merged.UsdPerDocumentPage = cmp.Or(overlay.UsdPerDocumentPage, merged.UsdPerDocumentPage)
	return merged
}

func mergePerCallPricing(base *adaptor.PerCallPricingConfig, overlay *adaptor.PerCallPricingConfig) *adaptor.PerCallPricingConfig {
	if overlay == nil {
		return base
	}
	return overlay.Clone()
}

// mergePerPagePricing returns base with overlay's per-page price applied.
// Parameters: base is the effective tariff and overlay is a sparse window override.
// Returns: a cloned tariff, or base unchanged when overlay is nil.
func mergePerPagePricing(base *adaptor.PerPagePricingConfig, overlay *adaptor.PerPagePricingConfig) *adaptor.PerPagePricingConfig {
	if overlay == nil {
		return base
	}
	return overlay.Clone()
}

func mergeFloatMap(base map[string]float64, overlay map[string]float64) map[string]float64 {
	if len(overlay) == 0 {
		return base
	}
	merged := make(map[string]float64, len(base)+len(overlay))
	maps.Copy(merged, base)
	maps.Copy(merged, overlay)
	return merged
}

func mergeNestedFloatMap(base map[string]map[string]float64, overlay map[string]map[string]float64) map[string]map[string]float64 {
	if len(overlay) == 0 {
		return base
	}
	merged := make(map[string]map[string]float64, len(base)+len(overlay))
	for quality, sizes := range base {
		inner := make(map[string]float64, len(sizes))
		maps.Copy(inner, sizes)
		merged[quality] = inner
	}
	for quality, sizes := range overlay {
		inner := merged[quality]
		if inner == nil {
			inner = make(map[string]float64, len(sizes))
		}
		maps.Copy(inner, sizes)
		merged[quality] = inner
	}
	return merged
}
