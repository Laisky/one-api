package gemini

import (
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// NativeUsageReceiptKey carries server-only usage across the Claude protocol bridge.
const NativeUsageReceiptKey = "oneapi.native_google_usage_receipt"

// applyNativeGoogleAudioReceipt preserves measured modality counts without
// changing the public prompt total. Parameters: usage receives them, and prompt and
// cache are the reported breakdowns. A breakdown that lists audio in impossible counts
// makes the whole prompt uncertain, and invalid or missing cache evidence makes the
// cached part uncertain; settlement prices both at the dearest possible modality.
func applyNativeGoogleAudioReceipt(usage *model.Usage, prompt, cache []PromptTokensDetails) {
	if usage == nil {
		return
	}
	audio, valid := nativeModalityCount(prompt, "AUDIO", usage.PromptTokens)
	if !valid {
		if slices.ContainsFunc(prompt, func(entry PromptTokensDetails) bool { return strings.EqualFold(entry.Modality, "AUDIO") }) {
			usage.NativeGoogleAudio = &model.NativeGoogleAudioUsage{Unknown: true}
		}
		return
	}
	if audio == 0 {
		return
	}
	cached := 0
	if usage.PromptTokensDetails != nil {
		cached = usage.PromptTokensDetails.CachedTokens
	}
	cacheAudio, cacheValid := nativeModalityCount(cache, "AUDIO", cached)
	known := cached == 0 || (cache != nil && cacheValid)
	if cacheAudio > audio {
		known = false
		cacheAudio = 0
	}
	if usage.PromptTokensDetails == nil {
		usage.PromptTokensDetails = &model.UsagePromptTokensDetails{}
	}
	usage.PromptTokensDetails.AudioTokens = audio
	usage.NativeGoogleAudio = &model.NativeGoogleAudioUsage{Tokens: audio, CachedTokens: cacheAudio, CachedKnown: known}
}

// nativeModalityCount validates bounded aggregate counts before selecting a modality.
func nativeModalityCount(details []PromptTokensDetails, modality string, limit int) (int, bool) {
	remaining, selected := limit, 0
	for _, entry := range details {
		if entry.TokenCount < 0 || entry.TokenCount > remaining {
			return 0, false
		}
		remaining -= entry.TokenCount
		if strings.EqualFold(entry.Modality, modality) {
			selected += entry.TokenCount
		}
	}
	return selected, true
}
