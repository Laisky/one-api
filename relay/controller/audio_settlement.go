package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"unicode"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// Labels (billing_estimate_reason) of audio charges that no provider count confirms.
const (
	audioUsageMissingReason     = "audio_usage_not_reported"
	audioUsageIncompleteReason  = "audio_usage_incomplete"
	audioUnitUnknownReason      = "audio_unit_unknown_at_highest_price"
	audioResponseRejectedReason = "audio_response_rejected"
)

// errAudioPerGeneration refuses a model that is sold per generated song, a unit that the
// audio endpoints do not bill. It is a mistake of the request and not of the channel.
var errAudioPerGeneration = errors.New("the audio endpoints do not serve models that are priced per generation")

const (
	// speechLettersPerSecond, speechDigitsPerSecond and speechIdeographsPerSecond
	// are slow speaking rates. A reservation, or a charge for speech whose length is
	// unknown, assumes them so that it covers what the provider can bill. Ordinary
	// narration speaks about 15 letters per second.
	speechLettersPerSecond    = 10.0
	speechDigitsPerSecond     = 3.0
	speechIdeographsPerSecond = 4.0
	// speechMinimumSeconds covers the silence around a very short utterance.
	speechMinimumSeconds = 2.0
	// speakerReferenceSeconds is the longest known_speaker_references recording
	// (https://developers.openai.com/api/docs/guides/speech-to-text).
	speakerReferenceSeconds = 10.0
)

// audioPlan is the tariff and the measurable input of one audio request. The
// reservation and the settlement both price it, so they cannot disagree about the
// billing unit.
type audioPlan struct {
	mode int
	// tokens prices token receipts.
	tokens          quotautil.ComputeInput
	tariff          *adaptor.AudioPricingConfig
	ratioOverride   bool
	tokensPerSecond float64
	modelRatio      float64
	// group is the group ratio with the regional surcharge.
	group float64
	// outputTokensPerSecond estimates the output of a model that is billed per
	// token; zero marks a model billed per character, byte or second.
	outputTokensPerSecond float64

	// azure is the Azure Speech request that replaces the text of the client.
	azure              *azure.SpeechRequest
	text, instructions string
	speed              float64

	seconds    float64
	prompt     string
	references int
}

// audioCharge is the price of one audio request.
type audioCharge struct {
	quota int64
	// unit names what was counted, for the consume log.
	unit string
	// usage holds the provider's token counts, nil when it reported none.
	usage *relaymodel.Usage
	// estimate labels a charge that no provider count confirms.
	estimate string
}

// newAudioPlan resolves the tariff of an audio request. Parameters: mode is the relay
// mode, input names the model with its provider, channel prices and request time, and
// group is the group ratio with the regional surcharge. Returns: the plan, whose
// measurable input the caller loads next.
func newAudioPlan(mode int, input quotautil.ComputeInput, group float64) audioPlan {
	tariff, _ := pricing.ResolveAudioPricing(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	plan := audioPlan{mode: mode, tokens: input, tariff: tariff, tokensPerSecond: pricing.DefaultAudioPromptTokensPerSecond,
		modelRatio: input.ModelRatio, group: group, speed: 1,
		// The same rule pricing.ResolveTariff reports as AudioRatioOverride.
		ratioOverride: pricing.AudioRatioOverride(input.ModelName, input.ChannelModelConfigs, input.PricingAdaptor)}
	if tariff != nil && tariff.PromptTokensPerSecond > 0 {
		plan.tokensPerSecond = tariff.PromptTokensPerSecond
	}
	plan.outputTokensPerSecond = audioOutputTokensPerSecond(tariff, input)
	return plan
}

// loadSpeech reads the metered fields of a speech request. Parameter wire is the
// normalized provider body, which already includes extra_body. Returns: an error
// for a body that cannot be decoded.
func (p *audioPlan) loadSpeech(wire []byte) error {
	var request struct {
		Input        string   `json:"input"`
		Instructions string   `json:"instructions"`
		Speed        *float64 `json:"speed"`
	}
	if err := json.Unmarshal(wire, &request); err != nil {
		return errors.Wrap(err, "decode metered speech fields")
	}
	p.text, p.instructions, p.speed = request.Input, request.Instructions, 1
	if request.Speed != nil {
		p.speed = *request.Speed
	}
	return nil
}

// loadTranscription reads the metered fields of a transcription upload. Parameters:
// request holds the parsed form and seconds is the duration of its recording.
func (p *audioPlan) loadTranscription(request *http.Request, seconds float64) {
	p.seconds = seconds
	if request.MultipartForm == nil {
		return
	}
	for _, prompt := range request.MultipartForm.Value["prompt"] {
		p.prompt += prompt
	}
	for _, name := range []string{"known_speaker_references", "known_speaker_references[]"} {
		p.references += len(request.MultipartForm.Value[name])
	}
}

// audioOutputTokensPerSecond returns the rate that estimates the output tokens of a
// model whose audio requests are billed per token. Parameters: tariff is the
// resolved audio price, and modelName, provider and input select the catalog entry
// that a price without the rate inherits it from. Returns: the rate, or zero for a
// model with a character, byte or duration price and for one without a rate.
func audioOutputTokensPerSecond(tariff *adaptor.AudioPricingConfig, input quotautil.ComputeInput) float64 {
	if hasAudioUnit(tariff) {
		return 0
	}
	if tariff != nil && tariff.CompletionTokensPerSecond > 0 {
		return tariff.CompletionTokensPerSecond
	}
	inherited, _ := pricing.ResolveAudioPricing(input.ModelName, nil, input.PricingAdaptor, input.RequestTime)
	if inherited == nil || hasAudioUnit(inherited) {
		return 0
	}
	return max(inherited.CompletionTokensPerSecond, 0)
}

// hasAudioUnit reports whether tariff prices a unit other than tokens. Parameter
// tariff may be nil.
func hasAudioUnit(tariff *adaptor.AudioPricingConfig) bool {
	return tariff != nil && (tariff.InputUnit != "" || tariff.UsdPerSecond > 0)
}

// speechBySecond reports whether the request generates speech that is sold by its
// duration. It takes no parameters. A price per character or byte comes first, and an
// operator's flat ratio replaces both.
func (p audioPlan) speechBySecond() bool {
	return p.mode == relaymode.AudioSpeech && p.azure == nil && p.tariff != nil && !p.ratioOverride &&
		(p.tariff.InputUnit == "seconds" || (p.tariff.InputUnit == "" && p.tariff.UsdPerSecond > 0))
}

// quote prices the request before dispatch. It takes no parameters. Returns: what the
// reservation must cover, or an error for an unusable tariff. A model without any price
// is refused with adaptor.RequestPricingNotConfigured, because its work would be free.
func (p audioPlan) quote() (audioCharge, error) {
	if p.azure != nil {
		quota, err := quoteAzureSpeech(*p.azure, p.tariff, p.group)
		return audioCharge{quota: quota, unit: "Azure Speech billable characters"}, err
	}
	var charge audioCharge
	var err error
	switch {
	case p.outputTokensPerSecond > 0:
		charge = p.tokenCharge(audioReceipt{})
	case p.speechBySecond():
		charge, err = p.speechSecondsCharge(audioReceipt{})
	default:
		charge.quota, charge.unit, err = quoteAudioInput(p.mode, p.text, p.seconds, p.tokensPerSecond, p.modelRatio, p.group, p.tariff, p.ratioOverride)
	}
	if err != nil {
		return charge, err
	}
	// Every quota is rounded up, so zero means that no price applies. A tariff states a
	// free model as a unit that costs nothing.
	statedFree := p.tariff != nil && p.tariff.InputUnit != "" && !p.ratioOverride
	if charge.quota == 0 && p.group > 0 && !statedFree {
		if _, perGeneration, _ := pricing.ResolveGenerationTariff(p.tokens.ModelName, p.tokens.ChannelModelConfigs, p.tokens.PricingAdaptor, p.tokens.RequestTime); perGeneration {
			// The model has a price, but not for what this endpoint generates.
			return charge, errors.Wrapf(errAudioPerGeneration, "model %s", p.tokens.ModelName)
		}
		return charge, adaptor.RequestPricingNotConfigured(errors.Errorf("audio model %s has no price", p.tokens.ModelName))
	}
	if p.ratioOverride && hasAudioUnit(p.tariff) {
		// A ratio meant for another unit is far too cheap, so the log shows the difference.
		catalogue := p
		catalogue.ratioOverride = false
		if published, err := catalogue.quote(); err == nil && published.quota > charge.quota {
			charge.unit += fmt.Sprintf(", cheaper than the catalogue price of %d quota", published.quota)
		}
	}
	return charge, nil
}

// speechSecondsCharge prices generated speech by its duration. Parameter receipt is what
// the response measures, zero before dispatch. Returns: the charge, or an error for an
// unusable tariff. Speech that cannot be measured completely is charged as slow speech
// of the whole text, or as what was measured if that is longer, and the charge says so.
func (p audioPlan) speechSecondsCharge(receipt audioReceipt) (audioCharge, error) {
	seconds, estimate := receipt.speechSeconds, ""
	if seconds <= 0 || !receipt.complete {
		seconds, estimate = max(seconds, estimatedSpeechSeconds(p.text, p.speed)), audioUsageMissingReason
	}
	quota, unit, err := quoteAudioSeconds(seconds, p.tokensPerSecond, p.modelRatio, p.group, p.tariff, p.ratioOverride)
	return audioCharge{quota: quota, unit: unit + " of generated speech", usage: receipt.usage, estimate: estimate}, err
}

// settle prices the request after the provider answered. Parameter receipt is what
// the response states and measures. Returns: the charge, or an error for an
// unusable tariff, which quote has reported before dispatch.
func (p audioPlan) settle(receipt audioReceipt) (audioCharge, error) {
	if p.outputTokensPerSecond > 0 {
		return p.tokenCharge(receipt), nil
	}
	if p.speechBySecond() {
		return p.speechSecondsCharge(receipt)
	}
	if receipt.seconds > 0 && p.mode != relaymode.AudioSpeech {
		p.seconds = receipt.seconds
	}
	charge, err := p.quote()
	if err != nil || receipt.usage == nil || (hasAudioUnit(p.tariff) && !p.ratioOverride) {
		return charge, err
	}
	// The provider counts tokens, but the tariff does not say that its price is one.
	usage, _ := receipt.reported()
	input := p.tokens
	input.Usage = &usage
	charge.usage = receipt.usage
	if quota := quotautil.Compute(input).TotalQuota; quota > charge.quota {
		charge.quota, charge.unit, charge.estimate = quota, "provider tokens", audioUnitUnknownReason
	}
	return charge, nil
}

// tokenCharge prices the request per token. Parameter receipt is what the response
// states and measures, zero before dispatch. Returns: the charge at the prices of
// text input, audio input, text output and audio output. Counts that the provider
// does not report are estimated at the upper end, and the charge says so.
func (p audioPlan) tokenCharge(receipt audioReceipt) audioCharge {
	charge := audioCharge{unit: "provider tokens", usage: receipt.usage}
	var usage relaymodel.Usage
	if p.mode == relaymode.AudioSpeech {
		usage, charge.estimate = p.speechUsage(receipt)
	} else {
		usage, charge.estimate = p.transcriptionUsage(receipt)
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	input := p.tokens
	input.Usage = &usage
	input.RequestAudio = relaymodel.RequestAudio{Input: p.mode != relaymode.AudioSpeech, Output: p.mode == relaymode.AudioSpeech}
	result := quotautil.Compute(input)
	charge.quota = result.TotalQuota
	if charge.estimate != "" {
		charge.unit = fmt.Sprintf("tokens, estimated %d input and %d output", usage.PromptTokens, usage.CompletionTokens)
	} else {
		charge.estimate = result.UpperBoundReason
	}
	return charge
}

// speechUsage returns the tokens of a speech request. Parameter receipt is what the
// response states and measures. Returns: the usage, with all output as audio, and
// the label of a count that the provider did not report.
func (p audioPlan) speechUsage(receipt audioReceipt) (relaymodel.Usage, string) {
	usage, estimate := receipt.reported()
	if usage.PromptTokens <= 0 {
		usage.PromptTokens = openai.CountTokenText(p.text, p.tokens.ModelName) + openai.CountTokenText(p.instructions, p.tokens.ModelName)
		usage.PromptTokensDetails = nil
	}
	if usage.CompletionTokens <= 0 {
		seconds := receipt.speechSeconds
		if seconds <= 0 || !receipt.complete {
			seconds = max(seconds, estimatedSpeechSeconds(p.text, p.speed))
		}
		usage.CompletionTokens = audioTokensFor(seconds, p.outputTokensPerSecond)
		if estimate == "" {
			estimate = audioUsageIncompleteReason
		}
	}
	usage.CompletionTokensDetails = &relaymodel.UsageCompletionTokensDetails{AudioTokens: usage.CompletionTokens}
	return usage, estimate
}

// transcriptionUsage returns the tokens of a transcription. Parameter receipt is
// what the response states and measures. Returns: the usage, with all output as
// text, and the label of a count that the provider did not report.
func (p audioPlan) transcriptionUsage(receipt audioReceipt) (relaymodel.Usage, string) {
	usage, estimate := receipt.reported()
	if usage.PromptTokens > 0 && estimate == "" {
		return usage, ""
	}
	seconds := max(p.seconds, receipt.seconds)
	if usage.PromptTokens <= 0 {
		recording := audioTokensFor(seconds+float64(p.references)*speakerReferenceSeconds, p.tokensPerSecond)
		text := openai.CountTokenText(p.prompt, p.tokens.ModelName)
		usage.PromptTokens = recording + text
		usage.PromptTokensDetails = &relaymodel.UsagePromptTokensDetails{AudioTokens: recording, TextTokens: text}
		if estimate == "" {
			estimate = audioUsageIncompleteReason
		}
	}
	if usage.CompletionTokens <= 0 {
		usage.CompletionTokens = max(audioTokensFor(seconds, p.outputTokensPerSecond), openai.CountTokenText(receipt.transcript, p.tokens.ModelName))
	}
	return usage, estimate
}

// audioTokensFor converts a duration to tokens, rounded up. Parameters: seconds is
// the duration and rate the tokens per second. Returns: the count, never negative.
func audioTokensFor(seconds, rate float64) int {
	tokens := math.Ceil(seconds*rate - 1e-9)
	if math.IsNaN(tokens) || tokens <= 0 {
		return 0
	}
	return int(min(tokens, math.MaxInt32))
}

// estimatedSpeechSeconds returns how long slow speech of a text lasts. Parameters:
// text is the spoken text and speed the requested playback speed, of which only a
// slower one changes the estimate. Returns: the duration in seconds.
func estimatedSpeechSeconds(text string, speed float64) float64 {
	seconds := 0.0
	for _, char := range text {
		switch {
		case unicode.IsDigit(char):
			seconds += 1 / speechDigitsPerSecond
		case unicode.In(char, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Bopomofo):
			seconds += 1 / speechIdeographsPerSecond
		default:
			seconds += 1 / speechLettersPerSecond
		}
	}
	seconds = max(seconds, speechMinimumSeconds)
	if speed > 0 && speed < 1 {
		seconds /= speed
	}
	return seconds
}

// failAudioAttempt closes the books of an audio attempt without a successful
// response. Parameters: c is the request context, tokenID the debited token, held
// the reservation, owed what the provider may have earned of it, zero when it did not
// work, and reason names the failure. A refundable hold is returned at once. A
// retained one is refunded when another channel takes the request over
// (ResetPerAttemptBillingForRetry) and becomes a labelled charge of owed when none
// does (SettleTerminalRetainedReservation), like every other relay handler.
func failAudioAttempt(c *gin.Context, tokenID int, held, owed int64, reason string) {
	lg := gmw.GetLogger(c)
	if err := model.UpdateUserRequestCostQuotaByRequestID(c.GetInt(ctxkey.Id), c.GetString(ctxkey.RequestId), 0); err != nil {
		lg.Warn("reconcile failed audio request cost", zap.Error(err))
	}
	markBillingReconciled(c)
	if held <= 0 {
		return
	}
	if owed > 0 {
		lg.Info("retaining the reservation of an audio request the provider may have worked on",
			zap.Int64("held_quota", held), zap.Int64("owed_quota", owed), zap.String("reason", reason))
		c.Set(retainedReservationChargeKey, owed)
		markRetainedReservationPending(c, reason)
		return
	}
	if provisional := c.GetInt(ctxkey.ProvisionalLogId); provisional > 0 {
		if err := model.ReconcileConsumeLog(detachForBilling(c), provisional, 0, "audio request failed, refunded", 0, 0, 0, nil); err != nil {
			lg.Warn("reconcile failed audio consume log", zap.Error(err))
		}
	}
	goAudioRollbackPreConsumed(c, tokenID, held)
}

// audioTransportFailure reports a failed audio round trip. Parameters: c is the
// request context, channelID the attempted channel, err the transport error and
// written whether the provider received the whole request. Returns: the relay error
// and whether the provider may have worked. A request that was never fully sent did
// not reach it, so its marker is cleared.
func audioTransportFailure(c *gin.Context, channelID int, err error, written bool) (*relaymodel.ErrorWithStatusCode, bool) {
	if !written {
		c.Set(ctxkey.UpstreamRequestPossiblyForwarded, false)
	}
	return openai.ErrorWrapper(errors.Wrapf(adaptor.SanitizeRequestURLError(err), "upstream audio request failed for channel %d", channelID),
		"do_request_failed", http.StatusInternalServerError), written
}

// statusClientClosedRequest is the nginx code for a client that left before the answer.
const statusClientClosedRequest = 499

// audioAnswerMayHaveCost records the provider's error status for the refund and retry
// rules and reports whether paid work may precede it. Only a client error that refuses
// the request proves that there was none: 408 and 499 cut the processing off, with 409
// the same work may already run, and 424 says that the model itself failed. Parameters:
// c is the attempt's context and status the HTTP status. Returns: true when the
// reservation must be kept.
func audioAnswerMayHaveCost(c *gin.Context, status int) bool {
	recordUpstreamClientRejection(c, status)
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusFailedDependency, statusClientClosedRequest:
		// A kept reservation marked as refused would not be returned on a retry.
		c.Set(upstreamClientRejectionKey, false)
	}
	return !c.GetBool(upstreamClientRejectionKey)
}

// settleAudioWork prices finished audio work and completes its consume log.
// Parameters: ctx is a detached billing context, plan prices the request, meter
// holds the response, rejected labels a response that the client did not get, held
// is the reservation and entry the log, whose counts and metadata are set. Returns:
// the charge, which is the reservation when the tariff fails here.
func settleAudioWork(ctx context.Context, plan audioPlan, meter *audioResponseMeter, rejected bool, held int64, entry *model.Log) audioCharge {
	charge, err := plan.settle(meter.receipt(ctx, plan))
	if err != nil {
		gmw.GetLogger(ctx).Error("price audio work failed; keeping the reservation", zap.Error(err))
		charge = audioCharge{quota: held, unit: "retained reservation", estimate: "audio_settlement_failed"}
	}
	if charge.estimate == "" && rejected {
		charge.estimate = audioResponseRejectedReason
	}
	if charge.usage != nil {
		entry.PromptTokens, entry.CompletionTokens = charge.usage.PromptTokens, charge.usage.CompletionTokens
	}
	entry.Metadata = billingEstimateMetadata(entry.Metadata, charge.estimate)
	return charge
}
