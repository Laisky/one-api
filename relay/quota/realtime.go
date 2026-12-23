package quota

import (
	"strings"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/realtime"
)

// ErrRealtimePriceUnavailable identifies receipts with one or more unpriceable
// buckets and no session model whose prices could bound them.
var ErrRealtimePriceUnavailable = errors.New("realtime price unavailable")

// pausedDurationUpperBoundReason labels paused session seconds billed at the
// active rate because the tariff has no paused price.
const pausedDurationUpperBoundReason = "paused_duration_priced_at_active_rate"

// videoInputUpperBoundReason labels a video-input surcharge billed on every
// active second because the provider reports no video duration.
const videoInputUpperBoundReason = "video_input_surcharge_on_all_active_seconds"

// unpricedModalityUpperBoundPrefix precedes the modalities of a receipt that were
// charged at the dearest rate they can have because the tariff has no price for them.
const unpricedModalityUpperBoundPrefix = "unpriced_modality_at_dearest_rate:"

// fallbackModelUpperBoundReason labels a receipt whose model or unit has no price and
// that was charged at the conversation model's rates.
const fallbackModelUpperBoundReason = "unpriced_model_at_session_rates"

// realtimeAudioTokensPerSecond is the number of audio input tokens OpenAI counts per
// second (one per 100 ms).
const realtimeAudioTokensPerSecond = 10

// extendedCacheWriteFactor is the published price of a 12-hour cache write
// relative to a 30-minute one, for tariffs that state only the latter.
const extendedCacheWriteFactor = 2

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
		if rateErr != nil {
			if bound, boundRatios, ok := boundRealtimeRates(input, record, rateErr); ok {
				result.FallbackPriced = true
				appendRealtimeBillingIssue(&result, rateErr.Error())
				rates, ratios, rateErr = bound, boundRatios, nil
			}
		}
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
			result.UpperBoundReason = joinReasons(result.UpperBoundReason, ratios.UpperBoundReason)
		}
		// Each record pays its own model's regional surcharge, so the configured
		// group ratio applies to the sum. Compensated summation avoids per-turn
		// floating-point accumulation drift.
		y := cost*input.forReceiptModel(record.Model).residency - correction
		next := total + y
		correction = (next - total) - y
		total = next
	}
	quota, err := realtime.RoundQuota(total, input.configuredGroup, input.Usage.ToolsCost)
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
	// The same resolver as HTTP settlement, so context tier and processing tier
	// scale cache reads and writes exactly like the ordinary rates.
	effective := resolveTokenPricing(probe, cfg, true).effective
	rates.CachedText = bucketPrice(effective.CachedInputRatio, 1, rates.Text)
	rates.CacheWrite = max(effective.CacheWrite5mRatio, 0)
	rates.CacheWriteLong = max(effective.CacheWrite5mRatio, rates.Text) * extendedCacheWriteFactor
	audio, hasAudio := pricing.ResolveAudioPricing(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	if record.Duration {
		if !hasAudio || audio.UsdPerSecond <= 0 {
			return rates, resolved, errors.Wrapf(ErrRealtimePriceUnavailable, "duration for model %q", modelName)
		}
		if err := addDurationRates(&rates, &resolved, audio, record, modelName); err != nil {
			return rates, resolved, errors.WithStack(err)
		}
		return rates, resolved, nil
	}
	durationPriced := hasAudio && durationPricedAudio(audio)
	if rates.Text == 0 {
		// A duration-priced model's zero token ratio is missing pricing, never
		// free: its token receipt stays unpriced unless the group or an
		// explicit flat channel ratio makes it authoritatively free.
		if durationPriced && input.GroupRatio != 0 && (record.Tokens.Input > 0 || record.Tokens.Output > 0) &&
			!input.flatRatioOverride(modelName) {
			return realtime.Rates{}, resolved, errors.Wrap(realtime.ErrInvalidUsage, durationTokenReceiptIssue)
		}
		// Explicit free token pricing must not gain a synthetic reservation fee.
		return realtime.Rates{}, resolved, nil
	}
	if durationPriced {
		return realtime.Rates{}, resolved, errors.Wrap(realtime.ErrInvalidUsage, durationTokenReceiptIssue)
	}
	// A modality without a price of its own is charged at the dearest rate it could
	// have, and labeled: its tokens were used, so they are never free.
	var missing, bounded []string
	if hasUnpricedProcessing(probe, cfg) {
		missing = append(missing, "service tier")
	}
	if hasAudio || record.Tokens.Audio > 0 || record.Tokens.OutputAudio > 0 {
		prices := resolveAudioTokenPrices(probe, textTokenPrices{input: rates.Text, cached: rates.CachedText, output: rates.OutputText})
		rates.Audio, rates.OutputAudio = prices.input, prices.output
		if (record.Tokens.Audio > 0 && prices.inputAssumed) || (record.Tokens.OutputAudio > 0 && prices.outputAssumed) {
			bounded = append(bounded, audioModality)
		}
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
	cachedAudioDiscount, imageRatio, hasSupplement := realtimeSupplement(modelName)
	rates.CachedAudio = rates.Audio * cachedAudioDiscount
	if image, ok := pricing.ResolveImagePricing(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime); ok && image.PromptRatio > 0 {
		imageRatio = image.PromptRatio
	}
	rates.Image = rates.Text * imageRatio
	rates.CachedImage = rates.Image * 0.1
	needsAudioCache := record.Tokens.CachedAudio > 0 || (record.Tokens.CachedUnallocated > 0 && record.Tokens.Audio > 0)
	needsImageCache := record.Tokens.CachedImage > 0 || (record.Tokens.CachedUnallocated > 0 && record.Tokens.Image > 0)
	if needsAudioCache && !hasSupplement {
		rates.CachedAudio = rates.Audio
		bounded = append(bounded, "audio cache")
	}
	if record.Tokens.Image > 0 && rates.Image == 0 {
		rates.Image = max(rates.Text, rates.Audio)
		bounded = append(bounded, "image")
	}
	if needsImageCache && imageRatio <= 0 {
		rates.CachedImage = rates.Image
		bounded = append(bounded, "image cache")
	}
	if record.Tokens.Video > 0 {
		rates.Video = max(rates.Text, rates.Audio, rates.Image)
		rates.CachedVideo = rates.Video
		bounded = append(bounded, "video")
	}
	if len(bounded) > 0 {
		resolved.UpperBoundReason = unpricedModalityUpperBoundPrefix + strings.Join(bounded, ",")
	}
	if len(missing) > 0 {
		return rates, resolved, errors.Wrapf(ErrRealtimePriceUnavailable, "%s for model %q", strings.Join(missing, ", "), modelName)
	}
	return rates, resolved, nil
}

// addDurationRates adds the prices of session seconds to a receipt's rates.
// Parameters: rates and resolved are completed in place, audio is the tariff with a
// positive active price, record the receipt and modelName its model. Returns: an
// error for video seconds without a price; the known active and paused charge is
// then kept as a lower bound and settlement retains the funded estimate.
func addDurationRates(rates *realtime.Rates, resolved *ComputeResult, audio *adaptor.AudioPricingConfig, record realtime.Record, modelName string) error {
	rates.Second = audio.UsdPerSecond * billingratio.QuotaPerUsd
	rates.PausedSecond = audio.PausedUsdPerSecond * billingratio.QuotaPerUsd
	// Zero means the price of a paused (standby) second is unknown, never that
	// paused time is free: it is billed at the active rate, a labelled upper bound.
	if record.PausedSeconds > 0 && audio.PausedUsdPerSecond <= 0 {
		rates.PausedSecond = rates.Second
		resolved.UpperBoundReason = pausedDurationUpperBoundReason
	}
	if record.VideoSeconds > 0 && audio.VideoInputUsdPerSecond <= 0 {
		return errors.Wrapf(errLiveModalityUnpriced, "video input surcharge for model %q", modelName)
	}
	// Video input adds a surcharge to each active second that carries it. The
	// provider reports no video duration, so it covers every active second of a
	// session whose answer accepted video.
	rates.VideoInputSecond = max(audio.VideoInputUsdPerSecond, 0) * billingratio.QuotaPerUsd
	if record.VideoSeconds > 0 {
		resolved.UpperBoundReason = joinReasons(resolved.UpperBoundReason, videoInputUpperBoundReason)
	}
	return nil
}

// boundRealtimeRates prices a receipt that has no tariff of its own at rates that its
// real price does not exceed. Parameters: input is the session pricing, record the
// receipt and cause the error of its own prices. Returns: the rates, the resolution
// labeled as an upper bound, and false when no bound exists: free or unpriced session
// models, malformed usage, and Live modalities whose settlement keeps the funded estimate.
//
// The receipt of another model, such as an input transcription, costs what the same
// usage of the conversation model costs. Seconds without a price per second cost the
// audio tokens that the provider counts for them.
func boundRealtimeRates(input ComputeInput, record realtime.Record, cause error) (realtime.Rates, ComputeResult, bool) {
	if !errors.Is(cause, ErrRealtimePriceUnavailable) || errors.Is(cause, errLiveModalityUnpriced) {
		return realtime.Rates{}, ComputeResult{}, false
	}
	models := []string{""}
	if record.Model != "" {
		models = []string{record.Model, ""}
	}
	for _, name := range models {
		probe := record
		probe.Model = name
		if record.Duration {
			probe.Duration, probe.Tokens = false, realtime.Tokens{Input: 1, Audio: 1}
		} else if name == record.Model {
			continue
		}
		rates, resolved, err := resolveRealtimeRecordRates(input, probe)
		if err != nil || rates.Text <= 0 || (record.Duration && rates.Audio <= 0) {
			continue
		}
		rates.Second = rates.Audio * realtimeAudioTokensPerSecond
		rates.PausedSecond = rates.Second
		resolved.UpperBoundReason = fallbackModelUpperBoundReason
		return rates, resolved, true
	}
	return realtime.Rates{}, ComputeResult{}, false
}

// realtimeRecordProbe builds the token-only Compute input that resolves one
// receipt's text rates at unit group ratio. Parameters: input is the session
// pricing, record the receipt and modelName its billed model. Returns: the
// probe; a receipt of another model resolves that model's own input ratio.
func realtimeRecordProbe(input ComputeInput, record realtime.Record, modelName string) ComputeInput {
	probe := input
	probe.ModelName = modelName
	probe.GroupRatio = 1
	// The record already names the reported tier, or the requested one when the
	// provider reported none.
	probe.ServiceTier = record.ServiceTier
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
