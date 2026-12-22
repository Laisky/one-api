package quota

import (
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/pricing"
	"github.com/Laisky/one-api/relay/realtime"
)

// errLiveModalityUnpriced marks a native Live receipt (Gemini Live, or a
// GPT-Live session with video input but no video-input surcharge price) that
// reports usage in a modality its tariff cannot price. The Gemini Live session
// budget refuses such work before forwarding, so only provider-initiated usage
// reaches settlement, which then keeps the funded estimate instead of a lower
// bound.
var errLiveModalityUnpriced = errors.Wrap(ErrRealtimePriceUnavailable, "Live usage in an unpriced modality")

// resolveGeminiLiveRecordRates prices one native Live receipt with the tariff
// ResolveLiveTariff also gives admission and the session budget. Parameters:
// input is the session pricing, record the receipt and modelName its model.
// Returns: absolute rates, the text-rate resolution (with UpperBoundReason set
// when a conservative modality price was charged) and an error for unpriced
// usage. Text input is the shared token resolver's tier- and window-resolved
// rate; it is never zero, so missing pricing can never settle as free.
func resolveGeminiLiveRecordRates(input ComputeInput, record realtime.Record, modelName string) (realtime.Rates, ComputeResult, error) {
	tariff, cfg, err := resolveLiveSchedule(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime)
	if err != nil {
		return realtime.Rates{}, ComputeResult{}, errors.Wrapf(err, "model %q", modelName)
	}
	if record.Duration {
		return realtime.Rates{}, ComputeResult{}, errors.Wrapf(ErrRealtimePriceUnavailable, "duration receipt for Live model %q", modelName)
	}
	text, completion, textBound := liveTextRates(cfg, tariff.TextOutput, int(record.Tokens.Input), int(record.Tokens.Output))
	if !validLivePrice(text) || text <= 0 {
		return realtime.Rates{}, ComputeResult{}, errors.Wrapf(errLiveModalityUnpriced, "text input for model %q", modelName)
	}
	rates := realtime.Rates{Text: text, OutputText: text * completion}
	resolved := ComputeResult{UsedModelRatio: text, UsedCompletionRatio: completion}
	if tariff.AudioInput.Priced() {
		rates.Audio = text * tariff.AudioInput.Multiplier
	}
	if tariff.AudioOutput.Priced() {
		rates.OutputAudio = text * tariff.AudioOutput.Multiplier
	}
	if tariff.VisualInput.Priced() {
		rates.Image = text * tariff.VisualInput.Multiplier
		rates.Video = rates.Image
	}
	// No Live model publishes a context-cache price. A cached token is never
	// billed below fresh input of its modality; the receipt stays flagged.
	rates.CachedText, rates.CachedAudio, rates.CachedImage, rates.CachedVideo = rates.Text, rates.Audio, rates.Image, rates.Video
	t := record.Tokens
	var missing, bounded []string
	if t.Audio > 0 && rates.Audio == 0 {
		missing = append(missing, "audio input")
	}
	if t.OutputAudio > 0 && rates.OutputAudio == 0 {
		missing = append(missing, "audio output")
	}
	if t.Image+t.Video > 0 && rates.Image == 0 {
		missing = append(missing, "image/video input")
	}
	if t.OutputText > 0 && textBound != "" {
		bounded = append(bounded, LiveModalityTextOutput+"<"+textBound)
	}
	if t.Image+t.Video > 0 && tariff.VisualInput.Source == LiveRateUpperBound {
		bounded = append(bounded, LiveModalityVisualInput+"<"+tariff.VisualInput.Basis)
	}
	resolved.UpperBoundReason = liveUpperBoundReason(bounded)
	if len(missing) > 0 {
		return rates, resolved, errors.Wrapf(errLiveModalityUnpriced, "%s for model %q", strings.Join(missing, ", "), modelName)
	}
	// Vertex lists "Output: video (avatar)" separately. The operator prices it
	// with video.output_token_ratio, relative to the effective text input rate.
	// Without that field those tokens keep their unallocated-output charge, so
	// the receipt is never cheaper than before, but it is flagged unpriced.
	var gaps []string
	if t.OutputVideo > 0 {
		if videoRatio, ok := pricing.ResolveRealtimeVideoOutputRatio(modelName, input.ChannelModelConfigs, input.PricingAdaptor, input.RequestTime); ok {
			rates.OutputVideo = text * videoRatio
		} else {
			gaps = append(gaps, "video output")
		}
	}
	// The receipt decoder already refuses cached receipts; never borrow
	// another provider's cache discount for one that gets here.
	if t.CachedText > 0 || t.CachedAudio > 0 || t.CachedImage > 0 || t.CachedVideo > 0 || t.CachedUnallocated > 0 {
		gaps = append(gaps, "Gemini Live cache")
	}
	if len(gaps) > 0 {
		return rates, resolved, errors.Wrap(ErrRealtimePriceUnavailable, strings.Join(gaps, ", "))
	}
	return rates, resolved, nil
}
