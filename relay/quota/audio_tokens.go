package quota

import (
	"math"
	"slices"

	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
)

const (
	// audioUnattributedReason labels receipt tokens without a modality that the
	// request's audio could explain; they are charged at the audio price.
	audioUnattributedReason = "unattributed_tokens_at_audio_price"
	// audioCacheSplitReason labels cached tokens that the receipt does not divide
	// between audio and text; the costliest possible division is charged.
	audioCacheSplitReason = "audio_cache_split_unknown_at_highest_price"
	// unpricedAudioReason and unpricedCachedAudioReason label audio tokens of a
	// tariff that states no audio price, like the Realtime settlement does.
	unpricedAudioReason       = unpricedModalityUpperBoundPrefix + "audio"
	unpricedCachedAudioReason = unpricedModalityUpperBoundPrefix + "audio cache"

	// audioModality is the catalog's name of the modality.
	audioModality = "audio"
	// spokenReplyAllowanceTokens reserves one minute of speech for a request that
	// asks for audio output without an output limit. OpenAI counts one output
	// token per 50 ms of assistant audio
	// (https://developers.openai.com/api/docs/guides/realtime-costs).
	spokenReplyAllowanceTokens = 60 * 20
)

// textTokenPrices holds the group-adjusted prices per token that a receipt pays
// when all of its tokens are text.
type textTokenPrices struct {
	input, cached, output float64
	// scale is the group ratio and the processing multiplier that the prices include.
	scale float64
}

// audioTokenPrices holds the group-adjusted prices per audio token. The assumed
// flags mark prices that no tariff layer states.
type audioTokenPrices struct {
	input, cached, output                      float64
	inputAssumed, cachedAssumed, outputAssumed bool
	// replyTextFree reports that the text of a reply with audio costs nothing.
	replyTextFree bool
}

// resolveAudioTokenPrices returns what audio tokens cost next to text. Parameters:
// input selects the tariff and text holds the prices of the same receipt's text
// tokens, so tiers, processing and the group apply to audio alike. Returns: the
// audio prices. A tariff states audio input as a multiple of text input and audio
// output as a multiple of audio input. Without a stated price, a catalog entry
// that lists audio input prices it like text, and one whose only output is audio
// states its output price for it. Any other model pays the default audio ratios, and
// at least its dearest text price, as an assumption. Cached audio has no price of its
// own in a tariff: it costs the cached text price where audio costs as much as text or
// the tariff has no cache discount, the documented multiple of cached text on a native
// Google receipt, the documented price of the gpt-realtime family, and the full audio
// price, assumed, otherwise.
func resolveAudioTokenPrices(input ComputeInput, text textTokenPrices) audioTokenPrices {
	tariff, _ := pricing.ResolveAudioPricing(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	promptRatio, completionRatio := 0.0, 0.0
	if tariff != nil {
		promptRatio, completionRatio = statedAudioRatio(tariff.PromptRatio), statedAudioRatio(tariff.CompletionRatio)
	}
	outputBase, assumedBase := promptRatio, promptRatio
	if promptRatio == 0 {
		outputBase, assumedBase = 1, pricing.DefaultAudioPromptRatio
	}
	prices := audioTokenPrices{replyTextFree: tariff != nil && tariff.SpokenReplyTextFree}
	catalog, _ := pricing.ResolveModelMetadata(input.ModelName, input.PricingAdaptor, input.RequestTime)
	if promptRatio == 0 {
		if slices.Contains(catalog.InputModalities, audioModality) {
			promptRatio = 1
		} else {
			promptRatio, prices.inputAssumed = pricing.DefaultAudioPromptRatio, true
		}
	}
	prices.input = text.input * promptRatio
	if prices.inputAssumed {
		prices.input = max(prices.input, text.output)
	}
	switch {
	case completionRatio > 0:
		prices.output = text.input * outputBase * completionRatio
		if local, ok := input.ChannelModelConfigs[input.ModelName]; !ok || local.Audio == nil {
			// Some catalog entries state speech as the ordinary output price.
			prices.output = max(prices.output, text.output)
		}
	case len(catalog.OutputModalities) == 1 && catalog.OutputModalities[0] == audioModality:
		prices.output = text.output
	default:
		prices.output = max(text.input*assumedBase*pricing.DefaultAudioCompletionRatio, text.output)
		prices.outputAssumed = true
	}
	cacheDiscount, _, hasCacheDiscount := realtimeSupplement(input.ModelName)
	switch {
	case promptRatio == 1 || text.cached == 0:
		prices.cached = text.cached
	case text.cached == text.input:
		prices.cached = prices.input
	case input.Usage != nil && input.Usage.NativeGoogleAudio != nil:
		// https://ai.google.dev/gemini-api/docs/pricing applies one multiple to
		// ordinary and cached audio.
		prices.cached = text.cached * promptRatio
	case hasCacheDiscount && !prices.inputAssumed:
		prices.cached = prices.input * cacheDiscount
	default:
		prices.cached, prices.cachedAssumed = prices.input, true
	}
	return prices
}

// statedAudioRatio returns a usable audio multiplier. Parameter ratio is a
// configured value. Returns: ratio, or 0 for a missing or invalid one.
func statedAudioRatio(ratio float64) float64 {
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 {
		return 0
	}
	return ratio
}

// audioPrompt is the audio part of one receipt's prompt.
type audioPrompt struct {
	// total counts every prompt token, cached ones included, and tokens the audio.
	total, tokens int
	// unattributed counts prompt tokens that may be audio but that the receipt
	// does not attribute; tokens excludes them.
	unattributed int
	// cached counts the prompt tokens read from a cache and cachedAudio how many
	// of them are audio, when cachedKnown.
	cached, cachedAudio int
	cachedKnown         bool
}

// surcharge returns what the prompt costs above a price that treats all of it as
// text. Parameters: text and audio are the prices. Returns: the difference and the
// label of a price that is an upper bound, empty for a measured one.
func (p audioPrompt) surcharge(text textTokenPrices, audio audioTokenPrices) (float64, string) {
	reason := ""
	tokens := p.tokens
	if p.unattributed > 0 && audio.input > text.input {
		tokens += p.unattributed
		reason = audioUnattributedReason
	}
	tokens = min(tokens, p.total)
	if tokens <= 0 {
		return 0, ""
	}
	if audio.inputAssumed && audio.input != text.input {
		reason = unpricedAudioReason
	}
	cost := func(cachedAudio int) float64 {
		return float64(tokens-cachedAudio)*(audio.input-text.input) + float64(cachedAudio)*(audio.cached-text.cached)
	}
	// The cached audio can neither exceed the cache nor leave more cached text
	// than the prompt has text.
	lowest, highest := max(p.cached-(p.total-tokens), 0), min(p.cached, tokens)
	cachedAudio := p.cachedAudio
	if !p.cachedKnown || cachedAudio < lowest || cachedAudio > highest {
		least, most := cost(lowest), cost(highest)
		cachedAudio = highest
		if least > most {
			cachedAudio = lowest
		}
		if least != most && reason == "" {
			reason = audioCacheSplitReason
		}
	}
	if cachedAudio > 0 && audio.cachedAssumed && reason == "" {
		reason = unpricedCachedAudioReason
	}
	return cost(cachedAudio), reason
}

// receiptAudioPrompt reads the audio part of a prompt from a receipt. Parameters:
// usage is the receipt, total the number of prompt tokens that settlement prices,
// cached how many of them it prices as cache reads, and requested tells whether the
// prompt carried a recording. Returns: the audio part. A provider that states only
// audio_tokens documents them as the audio in the prompt, so the rest is text; a
// breakdown that also counts text or images but misses the total leaves tokens of an
// unknown modality. A usage that sums several receipts carries its own count of them.
func receiptAudioPrompt(usage *relaymodel.Usage, total, cached int, requested bool) audioPrompt {
	prompt := audioPrompt{total: total, cached: cached}
	if native := usage.NativeGoogleAudio; native != nil {
		prompt.tokens = native.Tokens
		if native.Unknown || native.Tokens < 0 || native.Tokens > prompt.total {
			prompt.tokens, prompt.unattributed = 0, prompt.total
		}
		prompt.cachedAudio, prompt.cachedKnown = native.CachedTokens, native.CachedKnown
		return prompt
	}
	details := usage.PromptTokensDetails
	if details == nil {
		details = &relaymodel.UsagePromptTokensDetails{}
	}
	prompt.tokens = min(max(details.AudioTokens, 0), prompt.total)
	others := max(details.TextTokens, 0) + max(details.ImageTokens, 0) + max(details.VideoTokens, 0) + max(details.DocumentTokens, 0)
	if usage.Unattributed != nil {
		prompt.unattributed = min(max(usage.Unattributed.Prompt, 0), prompt.total-prompt.tokens)
	} else if (prompt.tokens > 0 && others > 0) || (prompt.tokens == 0 && requested) {
		prompt.unattributed = max(prompt.total-prompt.tokens-others, 0)
	}
	if split := details.CachedTokensDetails; split != nil {
		prompt.cachedAudio, prompt.cachedKnown = split.AudioTokens, true
	}
	return prompt
}

// audioCompletionSurcharge returns what the output costs above a price that treats
// all of it as text. Parameters: usage is the receipt, requested tells whether the
// client asked for speech, and text and audio are the prices. Returns: the
// difference, negative for a short reply whose text is free, and the label of a price
// that is an upper bound.
func audioCompletionSurcharge(usage *relaymodel.Usage, requested bool, text textTokenPrices, audio audioTokenPrices) (float64, string) {
	total := max(usage.CompletionTokens-max(usage.ImageTokensBilledSeparately, 0), 0)
	details := usage.CompletionTokensDetails
	if details == nil {
		details = &relaymodel.UsageCompletionTokensDetails{}
	}
	tokens, unattributed, reason := min(max(details.AudioTokens, 0), total), 0, ""
	if usage.Unattributed != nil {
		unattributed = min(max(usage.Unattributed.Completion, 0), total-tokens)
	} else if (tokens > 0 && details.TextTokens > 0) || (tokens == 0 && requested) {
		unattributed = max(total-tokens-max(details.TextTokens, 0)-max(details.ReasoningTokens, 0), 0)
	}
	if unattributed > 0 && audio.output > text.output {
		tokens += unattributed
		reason = audioUnattributedReason
	}
	if tokens == 0 {
		return 0, ""
	}
	if audio.outputAssumed && audio.output != text.output {
		reason = unpricedAudioReason
	}
	cost := float64(tokens) * (audio.output - text.output)
	if audio.replyTextFree {
		cost -= float64(min(usage.TextOfSpokenReply(), total-tokens)) * text.output
	}
	return cost, reason
}

// audioTokenSurcharge returns what a receipt's audio costs above the text price that
// settlement charges for every token. It is the one place that prices audio of
// token-billed requests, whatever the client's or the provider's format.
// Parameters: input is the settlement input, text the prices of its text tokens,
// total and cached the prompt tokens of settlement and the cache reads among them,
// and promptPriced tells that an embedding tariff already priced the prompt by
// modality. Returns: the difference, which is negative only for an operator's
// cheaper audio price, and the label of an upper bound.
func audioTokenSurcharge(input ComputeInput, text textTokenPrices, total, cached int, promptPriced bool) (float64, string) {
	usage := input.Usage
	prompt, timed := audioPrompt{}, false
	cost, reason := 0.0, ""
	if !promptPriced && usage.EmbeddingMedia == nil {
		prompt = receiptAudioPrompt(usage, total, cached, input.RequestAudio.Input)
		cost, reason, timed = durationAudioCharge(input, text, prompt)
	}
	sellsTokens := text.input != 0 || text.output != 0
	heard := sellsTokens && !timed && (prompt.tokens > 0 || prompt.unattributed > 0)
	spoken := sellsTokens && (input.RequestAudio.Output || (usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.AudioTokens > 0))
	var audio audioTokenPrices
	if heard || spoken {
		audio = resolveAudioTokenPrices(input, text)
	}
	if heard {
		cost, reason = prompt.surcharge(text, audio)
	}
	if spoken {
		output, outputReason := audioCompletionSurcharge(usage, input.RequestAudio.Output, text, audio)
		cost += output
		if reason == "" {
			reason = outputReason
		}
	}
	if reason != "" {
		if _, reported := reportedCostFloorQuota(input); reported {
			// The provider states what the request cost, and settlement never charges
			// less. That is exact, so an upper bound must not replace it.
			return 0, ""
		}
	}
	return cost, reason
}

// admissionAudioSurcharge returns what a reservation must add to a quote that
// prices every token as text. Parameters: input carries the estimated prompt with
// its audio tokens and the requested audio, text the prices of the quote and
// output the output tokens it covers. Returns: the addition, never negative.
func admissionAudioSurcharge(input ComputeInput, text textTokenPrices, output int) float64 {
	usage := input.Usage
	cost, _, timed := durationAudioCharge(input, text, audioPrompt{})
	prompt := receiptAudioPrompt(usage, max(usage.PromptTokens, 0), 0, input.RequestAudio.Input)
	if prompt.tokens == 0 && input.RequestAudio.InputTokens > 0 {
		// The gateway counted the recording itself, so the rest of its estimate is text.
		prompt.tokens, prompt.unattributed = min(input.RequestAudio.InputTokens, prompt.total), 0
	}
	if (timed || (prompt.tokens <= 0 && prompt.unattributed <= 0)) && !input.RequestAudio.Output {
		return cost
	}
	audio := resolveAudioTokenPrices(input, text)
	if !timed {
		cost, _ = prompt.surcharge(text, audio)
	}
	if input.RequestAudio.Output {
		cost += float64(output) * max(audio.output-text.output, 0)
	}
	return max(cost, 0)
}

// AdmissionAudioQuota returns the quota that a flat token reservation must add for
// audio, which costs more than the text it is estimated as. Parameters: input
// carries the estimated prompt, its audio tokens and the requested audio, and
// maxOutput is the output limit of the whole request, zero without one. A flat
// quote covers no output then, so the addition pays for one minute of speech.
// Returns: the addition, rounded up, saturating at the largest quota.
func AdmissionAudioQuota(input ComputeInput, maxOutput int) int64 {
	if input.Usage == nil || input.GroupRatio <= 0 {
		return 0
	}
	input = input.withResidency()
	cfg, known := pricing.ResolveModelConfigRatioOnly(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	prices := resolveTokenPricing(input, cfg, known)
	normal := prices.input * input.GroupRatio
	text := textTokenPrices{input: normal, cached: normal, output: normal * prices.completion, scale: input.GroupRatio * prices.processing}
	output, uncovered := maxOutput, 0.0
	if input.RequestAudio.Output && maxOutput <= 0 {
		output = spokenReplyAllowanceTokens
		uncovered = float64(output) * text.output
	}
	cost := math.Ceil(admissionAudioSurcharge(input, text, output) + uncovered)
	if math.IsNaN(cost) || cost >= math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(cost)
}
