// Package realtime accounts for authoritative Realtime server usage, independently
// of WebSocket transport, provider pricing, and database settlement.
package realtime

import (
	"math"

	"github.com/Laisky/errors/v2"
)

// Tokens contains inclusive input/output counts. Cached tokens are subsets of
// their respective input modalities, never additional input tokens.
type Tokens struct {
	Video       int64 `json:"video_tokens,omitempty"`
	CachedVideo int64 `json:"cached_video_tokens,omitempty"`
	// ReasoningTokens is a subset of OutputText, not an additional charge.
	ReasoningTokens int64 `json:"reasoning_tokens,omitempty"`
	Input           int64 `json:"input_tokens"`
	Output          int64 `json:"output_tokens"`
	Text            int64 `json:"text_tokens"`
	Audio           int64 `json:"audio_tokens"`
	Image           int64 `json:"image_tokens"`
	// Unallocated counts input tokens the provider included in its aggregate but
	// attributed to no modality. It preserves the receipt exactly instead of
	// inventing a split, and Cost charges it at the cheapest chargeable input
	// modality so an unexplained remainder can never overcharge a caller.
	Unallocated       int64 `json:"unallocated_tokens,omitempty"`
	CachedText        int64 `json:"cached_text_tokens"`
	CachedAudio       int64 `json:"cached_audio_tokens"`
	CachedImage       int64 `json:"cached_image_tokens"`
	CachedUnallocated int64 `json:"cached_unallocated_tokens,omitempty"`
	OutputText        int64 `json:"output_text_tokens"`
	OutputAudio       int64 `json:"output_audio_tokens"`
	// OutputUnallocated is the output-side counterpart of Unallocated.
	OutputUnallocated int64 `json:"output_unallocated_tokens,omitempty"`
	// OutputVideo is the subset of OutputUnallocated that the provider
	// explicitly attributed to VIDEO output (a Gemini Live avatar). Cost charges
	// it at Rates.OutputVideo when the tariff sets video.output_token_ratio;
	// otherwise it stays unallocated output and pricing flags the receipt as
	// unpriced instead of exact.
	OutputVideo int64 `json:"output_video_tokens,omitempty"`
}

// Record describes one final response, one independent input transcription,
// or one session-duration receipt. Model is empty for the channel-bound
// conversation model. Seconds is used only for authoritative duration usage;
// transcript length is never a duration proxy. PausedSeconds is the part of a
// duration receipt the provider bills at its paused (standby) rate, reported
// separately from Seconds rather than included in it. VideoSeconds is the
// subset of Seconds that also carries the video-input surcharge.
type Record struct {
	Model         string  `json:"model,omitempty"`
	Tokens        Tokens  `json:"tokens"`
	Seconds       float64 `json:"seconds,omitempty"`
	PausedSeconds float64 `json:"paused_seconds,omitempty"`
	VideoSeconds  float64 `json:"video_seconds,omitempty"`
	Duration      bool    `json:"duration,omitempty"`
}

// Rates contains final, ungrouped quota-per-token rates, plus quota per second.
// All modality rates are absolute, not completion or cache multipliers.
// OutputVideo zero means video output is unpriced, never free. PausedSecond is
// the quota per paused (standby) session second, and VideoInputSecond the
// surcharge per active second with video input.
type Rates struct {
	Video, CachedVideo                   float64
	Text, Audio, Image                   float64
	CachedText, CachedAudio, CachedImage float64
	OutputText, OutputAudio, Second      float64
	OutputVideo, PausedSecond            float64
	VideoInputSecond                     float64
}

// Cost returns the unrounded cost of record using rates. For unallocated cache
// it returns the minimum cost consistent with the reported totals, not a guessed
// exact split. The original record stays unchanged for reconciliation. Invalid
// prices and overflowing results are rejected, never converted to negative debits.
// Explicit VIDEO output uses rates.OutputVideo when priced; otherwise it is
// charged with the rest of the unallocated output, exactly as before that rate.
func Cost(record Record, rates Rates) (float64, error) {
	values := []float64{rates.Text, rates.Audio, rates.Image, rates.CachedText,
		rates.CachedAudio, rates.CachedImage, rates.OutputText, rates.OutputAudio, rates.Second, rates.Video, rates.CachedVideo,
		rates.OutputVideo, rates.PausedSecond, rates.VideoInputSecond}
	for _, value := range values {
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return 0, errors.WithStack(ErrInvalidPrice)
		}
	}
	t := record.Tokens
	var cost float64
	if record.Duration {
		for _, seconds := range []float64{record.Seconds, record.PausedSeconds, record.VideoSeconds} {
			if seconds < 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
				return 0, errors.Wrap(ErrInvalidUsage, "invalid realtime duration")
			}
		}
		if record.VideoSeconds > record.Seconds {
			return 0, errors.Wrap(ErrInvalidUsage, "realtime video duration exceeds active duration")
		}
		cost = record.Seconds*rates.Second + record.PausedSeconds*rates.PausedSecond + record.VideoSeconds*rates.VideoInputSecond
	} else {
		if err := t.Validate(); err != nil {
			return 0, err
		}
		t = minimumCostCacheAllocation(t, rates)
		// Video output is never a candidate for the unattributed remainder:
		// only tokens the provider explicitly attributed to VIDEO get its rate.
		var outputVideo int64
		if rates.OutputVideo > 0 {
			outputVideo = t.OutputVideo
		}
		cost = float64(t.Text-t.CachedText)*rates.Text + float64(t.CachedText)*rates.CachedText +
			float64(t.Audio-t.CachedAudio)*rates.Audio + float64(t.CachedAudio)*rates.CachedAudio +
			float64(t.Image-t.CachedImage)*rates.Image + float64(t.CachedImage)*rates.CachedImage +
			float64(t.Video-t.CachedVideo)*rates.Video + float64(t.CachedVideo)*rates.CachedVideo +
			float64(t.OutputText)*rates.OutputText + float64(t.OutputAudio)*rates.OutputAudio +
			float64(outputVideo)*rates.OutputVideo +
			float64(t.Unallocated)*cheapestRate(rates.Text, rates.Audio, rates.Image, rates.Video) +
			float64(t.OutputUnallocated-outputVideo)*cheapestRate(rates.OutputText, rates.OutputAudio)
	}
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost >= float64(math.MaxInt64) {
		return 0, errors.Wrap(ErrQuotaOverflow, "realtime cost exceeds quota range")
	}
	return cost, nil
}

// cheapestRate returns the lowest chargeable rate among candidates, ignoring the
// zeros that mark an unresolved bucket. Parameters: candidates are the modality
// rates a receipt could plausibly hide an unattributed token in. Returns: that
// minimum, or zero when no candidate is priced, so an unexplained remainder is
// always billed at the lowest price consistent with the provider's own receipt.
func cheapestRate(candidates ...float64) float64 {
	cheapest := 0.0
	for _, rate := range candidates {
		if rate > 0 && (cheapest == 0 || rate < cheapest) {
			cheapest = rate
		}
	}
	return cheapest
}

// minimumCostCacheAllocation allocates only the unknown subset of validated t
// to available modalities in descending discount order. This solves the bounded
// four-bucket linear minimum without inventing a provider-reported cache split.
func minimumCostCacheAllocation(t Tokens, rates Rates) Tokens {
	remaining := t.CachedUnallocated
	counts := [4]int64{t.Text, t.Audio, t.Image, t.Video}
	cached := [4]int64{t.CachedText, t.CachedAudio, t.CachedImage, t.CachedVideo}
	savings := [4]float64{rates.Text - rates.CachedText, rates.Audio - rates.CachedAudio, rates.Image - rates.CachedImage, rates.Video - rates.CachedVideo}
	for remaining > 0 {
		best := -1
		for i := range counts {
			if counts[i] > cached[i] && (best < 0 || savings[i] > savings[best]) {
				best = i
			}
		}
		// Validate guarantees enough capacity, including when a cache rate is
		// higher than its ordinary rate; all reported cached tokens still count.
		n := min(remaining, counts[best]-cached[best])
		cached[best] += n
		remaining -= n
	}
	t.CachedText, t.CachedAudio, t.CachedImage = cached[0], cached[1], cached[2]
	t.CachedVideo = cached[3]
	t.CachedUnallocated = 0
	return t
}

// Validate verifies the disjoint token partitions of t and returns an error for
// negative counts, overflow, or a cached subset exceeding its parent modality.
func (t Tokens) Validate() error {
	values := []int64{t.Input, t.Output, t.Text, t.Audio, t.Image, t.CachedText,
		t.CachedAudio, t.CachedImage, t.CachedUnallocated, t.OutputText, t.OutputAudio, t.Video, t.CachedVideo,
		t.ReasoningTokens, t.Unallocated, t.OutputUnallocated, t.OutputVideo}
	for _, value := range values {
		if value < 0 {
			return errors.Wrap(ErrInvalidUsage, "negative realtime token count")
		}
	}
	if t.Text > t.Input || t.Audio > t.Input-t.Text || t.Image > t.Input-t.Text-t.Audio ||
		t.Unallocated > t.Input-t.Text-t.Audio-t.Image || t.Video != t.Input-t.Text-t.Audio-t.Image-t.Unallocated {
		return errors.Wrap(ErrInvalidUsage, "inconsistent realtime input modalities")
	}
	if t.ReasoningTokens > t.OutputText || t.OutputText > t.Output ||
		t.OutputUnallocated > t.Output-t.OutputText || t.OutputAudio != t.Output-t.OutputText-t.OutputUnallocated ||
		t.OutputVideo > t.OutputUnallocated {
		return errors.Wrap(ErrInvalidUsage, "inconsistent realtime output modalities")
	}
	// Unallocated input has no modality, so a cached subset can never be assigned
	// to it; keeping it outside the cache capacity preserves the guarantee that
	// minimumCostCacheAllocation always finds a modality with spare capacity.
	if t.CachedText > t.Text || t.CachedAudio > t.Audio || t.CachedImage > t.Image || t.CachedVideo > t.Video ||
		t.CachedUnallocated > t.Input-t.Unallocated-t.CachedText-t.CachedAudio-t.CachedImage-t.CachedVideo {
		return errors.Wrap(ErrInvalidUsage, "realtime cache exceeds parent modality")
	}
	if t.Input > math.MaxInt64-t.Output {
		return errors.Wrap(ErrQuotaOverflow, "realtime token count overflow")
	}
	return nil
}

// RoundQuota applies the group multiplier once, rounds a session's total once,
// and adds already-grouped tool quota once. Floating arithmetic within four ULPs
// of an integer is normalized so an exact monetary boundary does not gain a
// spurious quota unit. Results outside exact float integer precision are rejected.
func RoundQuota(cost, group float64, tools int64) (int64, error) {
	if cost < 0 || group < 0 || tools < 0 || math.IsNaN(cost) || math.IsNaN(group) || math.IsInf(cost, 0) || math.IsInf(group, 0) {
		return 0, errors.Wrap(ErrInvalidUsage, "invalid realtime settlement amount")
	}
	value := cost * group
	if math.IsNaN(value) || math.IsInf(value, 0) || value >= 1<<53 {
		return 0, errors.Wrap(ErrQuotaOverflow, "realtime settlement exceeds exact quota range")
	}
	nearest := math.Round(value)
	tolerance := 4 * (math.Nextafter(value, math.Inf(1)) - value)
	if nearest > 0 && math.Abs(value-nearest) <= tolerance {
		value = nearest
	}
	rounded := int64(math.Ceil(value))
	if rounded > math.MaxInt64-tools {
		return 0, errors.Wrap(ErrQuotaOverflow, "realtime tool quota overflow")
	}
	return rounded + tools, nil
}
