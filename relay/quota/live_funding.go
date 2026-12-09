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
	return LiveFunding{tariff: tariff, schedule: cfg}, nil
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
// across reachable tiers, or an error for invalid or unpriceable work.
func (f LiveFunding) Estimate(e realtime.Estimate, group float64) (int64, error) {
	for _, n := range [...]int64{e.Text, e.Audio, e.Image, e.Video, e.OutputText, e.OutputAudio, e.Context, e.Output} {
		if n < 0 || n > liveEstimateTokenLimit {
			return 0, errors.Wrap(realtime.ErrQuotaOverflow, "Gemini Live estimate exceeds the quota range")
		}
	}
	t := f.tariff
	if (e.Audio > 0 && !t.AudioInput.Priced()) || (e.OutputAudio > 0 && !t.AudioOutput.Priced()) ||
		((e.Image > 0 || e.Video > 0) && !t.VisualInput.Priced()) {
		return 0, errors.Wrap(realtime.ErrUnpriceableInput, "Gemini Live estimate uses an unpriced modality")
	}

	// Counts may fall short of the estimate in either direction. Using the
	// tier at the maximum counts alone under-reserves if a lower tier costs
	// more. Each nonzero scalar the exact resolver can select either comes
	// from minimum usage or from a reachable tier. Bounding these scalars
	// independently avoids an input-by-output threshold grid on every frame.
	inputTokens, outputTokens := e.InputTokens(), e.OutputTokens()
	if inputTokens > math.MaxInt || outputTokens > math.MaxInt {
		return 0, errors.Wrap(realtime.ErrQuotaOverflow, "Gemini Live estimate exceeds token count range")
	}
	minimum := pricing.ResolveEffectivePricingForUsageFromConfig(0, 0, f.schedule)
	input, completion := minimum.InputRatio, t.TextOutput.Multiplier
	for _, tier := range f.schedule.Tiers {
		if pricing.TierApplies(0, 0, tier) || !pricing.TierApplies(int(inputTokens), int(outputTokens), tier) {
			continue
		}
		input = max(input, tier.Ratio)
		completion = max(completion, tier.CompletionRatio)
	}
	inputWeight := float64(e.Text) + float64(e.Audio)*t.AudioInput.Multiplier +
		float64(e.Image+e.Video)*t.VisualInput.Multiplier +
		float64(e.Context)*max(1, t.AudioInput.Multiplier, t.VisualInput.Multiplier)
	outputWeight := float64(e.OutputText)*completion + float64(e.OutputAudio)*t.AudioOutput.Multiplier +
		float64(e.Output)*max(completion, t.AudioOutput.Multiplier)
	hold, err := realtime.RoundQuota(input*(inputWeight+outputWeight), group, 0)
	if err != nil {
		return 0, errors.Wrap(err, "round Live estimate")
	}
	return hold, nil
}
