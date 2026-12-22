package quota

import (
	"math"
	"slices"

	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/pricing"
)

const (
	// audioDurationUnknownReason labels recordings sold by the second whose duration
	// neither the receipt nor the request states.
	audioDurationUnknownReason = "audio_duration_unknown_at_longest_recording"
	// longestRecordingSeconds bounds a recording of a model without a context limit.
	longestRecordingSeconds = 60 * 60
	// textModality is the catalog's name of the modality.
	textModality = "text"
)

// durationAudioCharge prices the recordings of a prompt whose tariff sells them by the
// second next to text sold by the token. Parameters: input is the settlement or
// admission input, text the prices of its text tokens and prompt the audio part of its
// receipt, empty before dispatch. Returns: what the prompt costs above a price that
// treats all of it as text, the label of an upper bound, and whether the tariff applies.
// The receipt's audio tokens are the same recordings, so they are not charged again. A
// sold second has no cheaper cached price.
func durationAudioCharge(input ComputeInput, text textTokenPrices, prompt audioPrompt) (float64, string, bool) {
	usage := input.Usage
	if text.scale <= 0 || usage.RealtimeUnsettled != nil || (!input.RequestAudio.Input && usage.PromptAudioSeconds <= 0) {
		return 0, "", false
	}
	tariff, _ := pricing.ResolveAudioPricing(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	price := pricing.AudioSecondPrice(tariff)
	if price == 0 {
		return 0, "", false
	}
	catalog, _ := pricing.ResolveModelMetadata(input.ModelName, input.PricingAdaptor, input.RequestTime)
	if text.input == 0 && text.output == 0 {
		if hasModelRatioFlatOverride(input.ModelName, input.ChannelModelRatio, input.ChannelModelConfigs) {
			return 0, "", false // the operator serves the model free
		}
	} else if len(catalog.InputModalities) > 0 && !slices.Contains(catalog.InputModalities, textModality) {
		// The token price of a model that only hears is its converted duration price.
		return 0, "", false
	}

	rate := tariff.PromptTokensPerSecond
	if rate <= 0 {
		if inherited, _ := pricing.ResolveAudioPricing(input.ModelName, nil, input.PricingAdaptor, input.RequestTime); inherited != nil {
			rate = inherited.PromptTokensPerSecond
		}
	}
	if rate <= 0 {
		rate = pricing.DefaultAudioPromptTokensPerSecond
	}
	seconds, reason := recordedSeconds(input, prompt.tokens, rate, float64(catalog.ContextLength))
	cached := min(prompt.tokens, prompt.cached)
	if prompt.cachedKnown {
		cached = min(max(prompt.cachedAudio, 0), cached)
	}
	cost := pricing.BillableAudioSeconds(tariff, seconds) * (price * billingratio.QuotaPerUsd) * text.scale
	// A price per minute has no exact price per second. The charge is rounded up later, so
	// that error would cost one more quota.
	cost = math.Round(cost*1e6) / 1e6
	return cost - float64(prompt.tokens-cached)*text.input - float64(cached)*text.cached, reason, true
}

// recordedSeconds returns the duration of a prompt's recordings. Parameters: input
// carries the receipt and the request's audio, tokens are the receipt's audio tokens,
// rate the audio tokens per second and context the context limit in tokens, zero when
// unknown. Returns: the seconds and the label of a duration that nobody stated. Each
// receipt that omits its duration has heard the recordings of the request. Without a
// measurement the audio tokens bound the duration, and otherwise the context does.
func recordedSeconds(input ComputeInput, tokens int, rate, context float64) (float64, string) {
	usage := input.Usage
	reported := float64(usage.PromptAudioSeconds)
	if math.IsNaN(reported) || math.IsInf(reported, 0) || reported < 0 {
		reported = 0
	}
	missing := usage.AudioSecondsMissing
	if reported == 0 {
		missing = max(missing, 1)
	}
	if missing <= 0 {
		return reported, ""
	}
	measured := input.RequestAudio.InputSeconds
	if measured > 0 && !input.RequestAudio.DurationUnknown {
		return reported + float64(missing)*measured, ""
	}
	if reported == 0 && tokens > 0 {
		return float64(tokens) / rate, audioDurationUnknownReason
	}
	longest := float64(longestRecordingSeconds)
	if context > 0 {
		longest = context / rate
	}
	return reported + float64(missing)*max(longest, measured), audioDurationUnknownReason
}
