package quota

import (
	"math"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/realtime"
)

// LiveFunding quotes unmeasured work with an upper bound from the same
// request-time tariff that prices actual Live receipts. It does not select a
// receipt's exact tier or participate in measured settlement.
type LiveFunding struct {
	tariff   LiveTariff
	schedule adaptor.ModelConfig
	minInput float64
	// videoOutput prices generated video relative to text input; zero means unpriced.
	videoOutput float64
	// A field written by an unconditional tier is no longer observable
	// from any earlier tier. The bounds scan can skip those overwritten values.
	unconditionalInput, unconditionalCompletion int
}

// NewLiveFunding prepares a session funding quote. Parameters: name, configs,
// provider and at identify the session's mapped model and pinned tariff.
// Returns: the quote, or the same refusal as channel pricing readiness.
func NewLiveFunding(name string, configs map[string]model.ModelConfigLocal, provider adaptor.Adaptor, at time.Time) (LiveFunding, error) {
	tariff, cfg, err := resolveLiveSchedule(name, configs, provider, at)
	if err != nil {
		return LiveFunding{}, errors.Wrap(err, "prepare Live funding")
	}
	if err := validateLiveSessionModality(name, tariff); err != nil {
		return LiveFunding{}, errors.Wrap(err, "validate the Live session output")
	}
	funding := LiveFunding{
		tariff: tariff, schedule: cfg,
		minInput:           pricing.ResolveEffectivePricingForUsageFromConfig(0, 0, cfg).InputRatio,
		unconditionalInput: -1, unconditionalCompletion: -1,
	}
	funding.videoOutput, _ = pricing.ResolveRealtimeVideoOutputRatio(name, configs, provider, at)
	for i, tier := range cfg.Tiers {
		if !pricing.TierApplies(0, 0, tier) {
			continue
		}
		if tier.Ratio > 0 {
			funding.unconditionalInput = i
		}
		if tier.CompletionRatio > 0 {
			funding.unconditionalCompletion = i
		}
	}
	return funding, nil
}

// validateLiveSessionModality checks whether the tariff can price mandatory
// audio responses. Parameters: name is the mapped model and tariff its prices.
// Returns: a readiness refusal for an audio-only model without audio pricing.
func validateLiveSessionModality(name string, tariff LiveTariff) error {
	if realtime.RequiresAudioResponse(name) && !tariff.AudioOutput.Priced() {
		return errors.Wrap(ErrRealtimePriceUnavailable, "this Live model answers only in audio; configure audio prompt_ratio and completion_ratio")
	}
	return nil
}

// Initial prices a short admission allowance. Parameters: tokens is the
// allowance in each direction and group the group quota multiplier. Returns:
// the quota hold or a pricing error. Flat tariffs retain the standard audio
// allowance when audio is priced; tiered tariffs cannot assume a modality.
func (f LiveFunding) Initial(tokens int64, group float64) (int64, error) {
	var e realtime.Estimate
	if len(f.schedule.Tiers) > 0 {
		e.Context, e.Output = tokens, tokens
	} else {
		e.Text, e.OutputText = tokens, tokens
		if f.tariff.AudioInput.Priced() {
			e.Text, e.Audio = 0, tokens
		}
		if f.tariff.AudioOutput.Priced() {
			e.OutputText, e.OutputAudio = 0, tokens
		}
	}
	hold, err := f.Estimate(e, group)
	if err != nil {
		return 0, errors.Wrap(err, "price the initial Live allowance")
	}
	return hold, nil
}

// liveEstimateTokenLimit bounds a single estimate bucket at 2^40 tokens, far
// more than a session can carry, and bounds additions before converting to int.
const liveEstimateTokenLimit = 1 << 40

// Estimate prices known modalities and uses the most costly priced modality for
// unattributed allowances. Parameters: e supplies conservative token bounds
// and group the group quota multiplier. Returns: an upper bound on quota
// across reachable tiers, or an error for invalid or unpriceable work. Tools have their
// own prices, which do not depend on the tariff, and are not included.
func (f LiveFunding) Estimate(e realtime.Estimate, group float64) (int64, error) {
	for _, n := range [...]int64{e.Text, e.Audio, e.Image, e.Video, e.OutputText, e.OutputAudio, e.OutputVideo, e.Context, e.Output} {
		if n < 0 || n > liveEstimateTokenLimit {
			return 0, errors.Wrap(realtime.ErrQuotaOverflow, "Gemini Live estimate exceeds the quota range")
		}
	}
	t := f.tariff
	if (e.Audio > 0 && !t.AudioInput.Priced()) || (e.OutputAudio > 0 && !t.AudioOutput.Priced()) ||
		((e.Image > 0 || e.Video > 0) && !t.VisualInput.Priced()) || (e.OutputVideo > 0 && f.videoOutput <= 0) {
		return 0, errors.Wrap(realtime.ErrUnpriceableInput, "Gemini Live estimate uses an unpriced modality")
	}

	inputTokens, outputTokens := e.InputTokens(), e.OutputTokens()
	if inputTokens > math.MaxInt || outputTokens > math.MaxInt {
		return 0, errors.Wrap(realtime.ErrQuotaOverflow, "Gemini Live estimate exceeds token count range")
	}
	input, textOutput := f.rateBounds(int(inputTokens), int(outputTokens))
	inputWeight := float64(e.Text) + float64(e.Audio)*t.AudioInput.Multiplier +
		float64(e.Image+e.Video)*t.VisualInput.Multiplier +
		float64(e.Context)*max(1, t.AudioInput.Multiplier, t.VisualInput.Multiplier)
	audioOutput := input * t.AudioOutput.Multiplier
	outputCost := float64(e.OutputText)*textOutput + float64(e.OutputAudio)*audioOutput + float64(e.OutputVideo)*input*f.videoOutput +
		float64(e.Output)*max(textOutput, audioOutput)
	hold, err := realtime.RoundQuota(input*inputWeight+outputCost, group, 0)
	if err != nil {
		return 0, errors.Wrap(err, "round Live estimate")
	}
	return hold, nil
}

// rateBounds returns bounds across any receipt no larger than the estimate in
// either direction. Parameters: inputTokens and outputTokens are the upper
// counts. Returns: highest possible text input and absolute output rate bounds.
func (f LiveFunding) rateBounds(inputTokens, outputTokens int) (float64, float64) {
	input, completion := f.minInput, f.tariff.TextOutput.Multiplier
	output := input * completion
	for i, tier := range f.schedule.Tiers {
		if pricing.TierApplies(0, 0, tier) || !pricing.TierApplies(inputTokens, outputTokens, tier) {
			continue
		}
		rate, multiplier := tier.Ratio, tier.CompletionRatio
		if i <= f.unconditionalInput {
			rate = 0
		}
		if i <= f.unconditionalCompletion {
			multiplier = 0
		}
		if rate == 0 && multiplier == 0 {
			continue
		}
		// Consider the last applicable tier that changes either field. If
		// this tier writes both, it's their pair, not a product of unrelated
		// maxima. For a sparse tier, bound its inherited field from the
		// previously reachable values. This stays linear even with overlapping
		// input/output thresholds and decreasing prices.
		maxRate, maxMultiplier := rate, multiplier
		if maxRate == 0 {
			maxRate = input
		}
		if maxMultiplier == 0 {
			maxMultiplier = completion
		}
		output = max(output, maxRate*maxMultiplier)
		input, completion = max(input, rate), max(completion, multiplier)
	}
	return input, output
}
