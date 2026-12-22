package quota

import (
	"strings"
	"time"

	"github.com/Laisky/errors/v2"

	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/realtime"
)

// ErrRealtimePriceUnavailable identifies receipts with one or more unpriceable
// buckets. Resolved buckets remain chargeable; the result is a lower bound.
var ErrRealtimePriceUnavailable = errors.New("realtime price unavailable")

// pausedDurationUpperBoundReason labels paused session seconds billed at the
// active rate because the tariff has no paused price.
const pausedDurationUpperBoundReason = "paused_duration_priced_at_active_rate"

// videoInputUpperBoundReason labels a video-input surcharge billed on every
// active second because the provider reports no video duration.
const videoInputUpperBoundReason = "video_input_surcharge_on_all_active_seconds"

// computeRealtime prices each authoritative receipt under its own model and
// context tier, then rounds the session once. Unpriceable buckets stay explicitly
// unresolved but cannot erase the priceable portions of the same receipt.
func computeRealtime(input ComputeInput) ComputeResult {
	ledger := input.Usage.Realtime
	result := ComputeResult{PromptTokens: int(ledger.InputTokens), CompletionTokens: int(ledger.OutputTokens),
		UsedModelRatio: input.ModelRatio}
	for _, issue := range ledger.Issues {
		appendRealtimeBillingIssue(&result, issue)
	}
	var total, correction float64
	for _, record := range ledger.Records {
		rates, ratios, rateErr := resolveRealtimeRecordRates(input, record)
		if record.Model == "" {
			result.UsedModelRatio, result.UsedCompletionRatio = ratios.UsedModelRatio, ratios.UsedCompletionRatio
		}
		if rateErr != nil {
			result.UnpricedUsage = true
			result.UnpricedModality = result.UnpricedModality || errors.Is(rateErr, errLiveModalityUnpriced)
			appendRealtimeBillingIssue(&result, rateErr.Error())
		}
		t := record.Tokens
		result.CachedPromptTokens += int(t.CachedText + t.CachedAudio + t.CachedImage + t.CachedVideo + t.CachedUnallocated)
		if t.CachedUnallocated > 0 && len(ledger.Issues) == 0 {
			appendRealtimeBillingIssue(&result, realtime.ErrAmbiguousCache.Error())
		}
		// Missing rates are zero only for the unresolved buckets. The issue
		// above prevents that lower bound from masquerading as exact billing.
		cost, err := realtime.Cost(record, rates)
		if err != nil {
			result.UnpricedUsage = true
			appendRealtimeBillingIssue(&result, err.Error())
			continue
		}
		if cost > 0 && input.GroupRatio > 0 && ratios.UpperBoundReason != "" && !strings.Contains(result.UpperBoundReason, ratios.UpperBoundReason) {
			result.UpperBoundReason = strings.TrimPrefix(result.UpperBoundReason+";"+ratios.UpperBoundReason, ";")
		}
		// Compensated summation avoids per-turn floating-point accumulation drift.
		y := cost - correction
		next := total + y
		correction = (next - total) - y
		total = next
	}
	quota, err := realtime.RoundQuota(total, input.GroupRatio, input.Usage.ToolsCost)
	if err != nil {
		result.UnpricedUsage = true
		appendRealtimeBillingIssue(&result, err.Error())
		return result
	}
	result.TotalQuota = quota
	return result
}

// appendRealtimeBillingIssue bounds both the count and bytes of result's log
// diagnostics, including errors containing an administrator-provided model name.
func appendRealtimeBillingIssue(result *ComputeResult, message string) {
	if len(result.BillingIssues) >= realtime.MaxIssues {
		return
	}
	if len(message) > 256 {
		message = message[:256]
	}
	result.BillingIssues = append(result.BillingIssues, message)
}

// resolveRealtimeRecordRates resolves channel, provider/global, context-tier and
// time-window prices for one receipt. On partial failure it returns every known
// rate, zero for unknown buckets, and a classifiable error. Cache supplements
// remain relative to configured modality prices, preserving existing markups.
func resolveRealtimeRecordRates(input ComputeInput, record realtime.Record) (realtime.Rates, ComputeResult, error) {
	modelName := input.ModelName
	if record.Model != "" {
		modelName = record.Model
	}
	// Native Live receipts are priced by the one tariff admission and the
	// session budget use; see resolveGeminiLiveRecordRates.
	if usesGeminiRealtimePricing(input.PricingAdaptor) || realtime.IsGeminiLiveModel(modelName) {
		return resolveGeminiLiveRecordRates(input, record, modelName)
	}
	cfg, known := pricing.ResolveModelConfigRatioOnly(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	if !known {
		return realtime.Rates{}, ComputeResult{}, errors.Wrapf(ErrRealtimePriceUnavailable, "model %q", modelName)
	}
	probe := realtimeRecordProbe(input, record, modelName)
	resolved := Compute(probe)
	rates := realtime.Rates{Text: resolved.UsedModelRatio, OutputText: resolved.UsedModelRatio * resolved.UsedCompletionRatio}
	effective := pricing.ResolveEffectivePricingForUsageFromConfig(probe.Usage.PromptTokens, probe.Usage.CompletionTokens, cfg)
	rates.CachedText = rates.Text
	if effective.CachedInputRatio < 0 {
		rates.CachedText = 0
	} else if effective.CachedInputRatio > 0 {
		rates.CachedText = effective.CachedInputRatio
	}
	audio, hasAudio := pricing.ResolveAudioPricing(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	if record.Duration {
		if !hasAudio || audio.UsdPerSecond <= 0 {
			return rates, resolved, errors.Wrapf(ErrRealtimePriceUnavailable, "duration for model %q", modelName)
		}
		rates.Second = audio.UsdPerSecond * billingratio.QuotaPerUsd
		rates.PausedSecond = audio.PausedUsdPerSecond * billingratio.QuotaPerUsd
		// A paused (standby) second has its own price. Zero means the tariff for
		// paused time is unknown, never that paused time is free: it is billed at
		// the active rate, a labelled upper bound, so the receipt can neither
		// settle paused time as free nor below the provider's charge.
		if record.PausedSeconds > 0 && audio.PausedUsdPerSecond <= 0 {
			rates.PausedSecond = rates.Second
			resolved.UpperBoundReason = pausedDurationUpperBoundReason
		}
		// Video input adds a surcharge to each active second that carries it.
		// Without a positive surcharge price those seconds are an unpriced
		// modality, never free: the known active and paused charge is kept as a
		// lower bound and settlement retains the funded estimate.
		if audio.VideoInputUsdPerSecond > 0 {
			rates.VideoInputSecond = audio.VideoInputUsdPerSecond * billingratio.QuotaPerUsd
			if record.VideoSeconds > 0 {
				// The provider reports no video duration: the surcharge covers
				// every active second of a session whose answer accepted video.
				resolved.UpperBoundReason = strings.TrimPrefix(resolved.UpperBoundReason+";"+videoInputUpperBoundReason, ";")
			}
		} else if record.VideoSeconds > 0 {
			return rates, resolved, errors.Wrapf(errLiveModalityUnpriced, "video input surcharge for model %q", modelName)
		}
		return rates, resolved, nil
	}
	durationPriced := hasAudio && durationPricedAudio(audio)
	if rates.Text == 0 {
		// A duration-priced model's zero token ratio is missing pricing, never
		// free: its token receipt stays unpriced unless the group or an
		// explicit flat channel ratio makes it authoritatively free.
		if durationPriced && input.GroupRatio != 0 && (record.Tokens.Input > 0 || record.Tokens.Output > 0) &&
			!hasModelRatioFlatOverride(modelName, input.ChannelModelRatio, input.ChannelModelConfigs) {
			return realtime.Rates{}, resolved, errors.Wrap(realtime.ErrInvalidUsage, durationTokenReceiptIssue)
		}
		// Explicit free token pricing must not gain a synthetic reservation fee.
		return realtime.Rates{}, resolved, nil
	}
	if durationPriced {
		return realtime.Rates{}, resolved, errors.Wrap(realtime.ErrInvalidUsage, durationTokenReceiptIssue)
	}
	var missing []string
	if hasAudio {
		promptRatio, completionRatio := audio.PromptRatio, audio.CompletionRatio
		if promptRatio == 0 {
			promptRatio = pricing.DefaultAudioPromptRatio
		}
		if completionRatio == 0 {
			completionRatio = pricing.DefaultAudioCompletionRatio
		}
		rates.Audio = rates.Text * promptRatio
		rates.OutputAudio = rates.Audio * completionRatio
	} else if record.Tokens.Audio > 0 || record.Tokens.OutputAudio > 0 {
		missing = append(missing, "audio")
	}
	// Vertex lists "Output: video (avatar)" separately. The operator prices it
	// with video.output_token_ratio, relative to the effective text input rate
	// like the audio and image prompt ratios. Without that field those tokens
	// keep their unallocated-output charge, so the receipt is never cheaper
	// than before, but it is flagged unpriced instead of settling as exact.
	if record.Tokens.OutputVideo > 0 {
		if videoRatio, ok := pricing.ResolveRealtimeVideoOutputRatio(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime); ok {
			rates.OutputVideo = rates.Text * videoRatio
		} else {
			missing = append(missing, "video output")
		}
	}
	cachedAudioDiscount, imageMultiplier, hasSupplement := realtimeSupplement(modelName)
	if hasSupplement {
		rates.CachedAudio = rates.Audio * cachedAudioDiscount
		rates.Image = rates.Text * imageMultiplier
		rates.CachedImage = rates.Image * 0.1
	}
	hasImageCache := hasSupplement && imageMultiplier > 0
	if image, ok := pricing.ResolveImagePricing(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime); ok && image.PromptRatio > 0 {
		rates.Image = rates.Text * image.PromptRatio
		rates.CachedImage = rates.Image * 0.1
		hasImageCache = true
	}
	needsAudioCache := record.Tokens.CachedAudio > 0 || (record.Tokens.CachedUnallocated > 0 && record.Tokens.Audio > 0)
	needsImageCache := record.Tokens.CachedImage > 0 || (record.Tokens.CachedUnallocated > 0 && record.Tokens.Image > 0)
	if needsAudioCache && !hasSupplement {
		missing = append(missing, "audio cache")
	}
	if needsImageCache && !hasImageCache {
		missing = append(missing, "image cache")
	}
	if record.Tokens.Image > 0 && rates.Image == 0 {
		missing = append(missing, "image")
	}
	if record.Tokens.Video > 0 || record.Tokens.CachedVideo > 0 {
		missing = append(missing, "video")
	}
	if len(missing) > 0 {
		return rates, resolved, errors.Wrapf(ErrRealtimePriceUnavailable, "%s for model %q", strings.Join(missing, ", "), modelName)
	}
	return rates, resolved, nil
}

// realtimeRecordProbe builds the token-only Compute input that resolves one
// receipt's text rates at unit group ratio. Parameters: input is the session
// pricing, record the receipt and modelName its billed model. Returns: the
// probe; a receipt of another model resolves that model's own input ratio.
func realtimeRecordProbe(input ComputeInput, record realtime.Record, modelName string) ComputeInput {
	probe := input
	probe.ModelName = modelName
	probe.GroupRatio = 1
	probe.Usage = &relaymodel.Usage{PromptTokens: int(record.Tokens.Input), CompletionTokens: int(record.Tokens.Output)}
	if record.Model != "" {
		probe.ModelRatio = pricing.ResolveModelRatioAt(modelName, input.ChannelModelConfigs, input.ChannelModelRatio, input.PricingAdaptor, input.RequestTime)
	}
	return probe
}

// realtimeSupplement returns audio-cache/input and image/text input multipliers
// missing from the legacy media pricing schema. Sources verified 2026-09-09:
// https://developers.openai.com/api/docs/pricing and the corresponding model pages.
// Text/audio base prices continue to come from the existing pricing resolver.
// Dated snapshots use their family's modality discounts, not a guessed new price.
func realtimeSupplement(modelName string) (audioCacheDiscount, imageMultiplier float64, ok bool) {
	name := modelName
	if len(name) > 11 && name[len(name)-11] == '-' {
		if _, err := time.Parse("2006-01-02", name[len(name)-10:]); err == nil {
			name = name[:len(name)-11]
		}
	}
	switch name {
	case "gpt-realtime", "gpt-realtime-1.5", "gpt-realtime-2", "gpt-realtime-2.1":
		return 0.4 / 32.0, 5.0 / 4.0, true
	case "gpt-realtime-mini", "gpt-realtime-2.1-mini":
		return 0.3 / 10.0, 0.8 / 0.6, true
	case "gpt-4o-realtime-preview":
		return 2.5 / 40.0, 0, true
	case "gpt-4o-mini-realtime-preview":
		return 0.3 / 10.0, 0, true
	default:
		return 0, 0, false
	}
}
