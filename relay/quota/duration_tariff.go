package quota

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/pricing"
)

// durationTokenReceiptIssue labels a token receipt for a model whose only
// tariff is a session-duration price.
const durationTokenReceiptIssue = "token receipt for duration-priced model"

// durationPricedTokenReceipt reports whether a token-path settlement would
// otherwise treat a duration-priced model's missing token price as free. A
// model priced only per session second (audio usd_per_second or
// paused_usd_per_second or video_input_usd_per_second, no token ratio) has no
// token tariff: its zero ratio
// is missing pricing, never an authoritative free price. Parameters: input is
// the settlement input and usedModelRatio the resolved token input ratio.
// Returns: true when the receipt carries tokens, no token ratio applies, the
// group is not authoritatively free, no explicit flat channel ratio was set,
// and the resolved audio tariff is duration-priced.
func durationPricedTokenReceipt(input ComputeInput, usedModelRatio float64) bool {
	if usedModelRatio != 0 || input.GroupRatio == 0 || input.Usage == nil {
		return false
	}
	if input.Usage.PromptTokens <= 0 && input.Usage.CompletionTokens <= 0 {
		return false
	}
	// An explicit legacy flat channel ratio of zero is an operator decision to
	// serve this model's tokens free; it is not a missing tariff.
	if hasModelRatioFlatOverride(input.ModelName, input.ChannelModelRatio, input.ChannelModelConfigs) {
		return false
	}
	audio, ok := pricing.ResolveAudioPricing(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	return ok && durationPricedAudio(audio)
}

// durationPricedAudio reports whether audio prices usage by duration rather
// than by tokens. Parameters: audio is a resolved audio tariff and may be nil.
// Returns: true when an active, paused or video-input per-second price is
// positive.
func durationPricedAudio(audio *adaptor.AudioPricingConfig) bool {
	return audio != nil && (audio.UsdPerSecond > 0 || audio.PausedUsdPerSecond > 0 || audio.VideoInputUsdPerSecond > 0)
}
