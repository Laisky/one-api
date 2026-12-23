// Package realtime accounts for authoritative Realtime server usage, independently
// of WebSocket transport, provider pricing, and database settlement.
package realtime

import (
	"math"

	"github.com/Laisky/errors/v2"
)

// Sentinel errors let transport, settlement and tests distinguish recoverable
// pricing ambiguity from missing evidence, invalid data and a required stop.
var (
	ErrInvalidUsage    = errors.New("invalid realtime usage")
	ErrInvalidPrice    = errors.New("invalid realtime price")
	ErrQuotaOverflow   = errors.New("realtime quota overflow")
	ErrIncompleteUsage = errors.New("incomplete realtime usage")
	ErrAmbiguousCache  = errors.New("mixed realtime cache lacks modality split")
	ErrLedgerLimit     = errors.New("realtime billing ledger capacity reached")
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
	// CacheWrite and CacheWriteLong are the text input tokens written to a
	// provider cache with the default and the extended lifetime. They are
	// disjoint from each other and from CachedText, and priced at their own rates.
	CacheWrite     int64 `json:"cache_write_tokens,omitempty"`
	CacheWriteLong int64 `json:"cache_write_long_tokens,omitempty"`
	Text           int64 `json:"text_tokens"`
	Audio          int64 `json:"audio_tokens"`
	Image          int64 `json:"image_tokens"`
	// Unallocated counts input tokens the provider included in its aggregate but
	// attributed to no modality. It preserves the receipt exactly instead of
	// inventing a split, and Cost charges it at the dearest input modality so an
	// unexplained remainder is never charged below its real price.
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
	// ServiceTier is the provider-reported processing tier of a delegated
	// response; empty means the standard tier.
	ServiceTier string `json:"service_tier,omitempty"`
	// Tools counts the provider-hosted tool work of a delegated response by
	// canonical tool name; each is priced by the channel's tool tariff.
	Tools map[string]int64 `json:"tools,omitempty"`
	// Estimate names why this record is a conservative estimate instead of a
	// provider receipt; empty for receipts.
	Estimate string `json:"estimate,omitempty"`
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
	// CacheWrite and CacheWriteLong price text cache writes of the default and
	// the extended lifetime. Zero means the tariff names no write price, and
	// writes then cost ordinary text input.
	CacheWrite, CacheWriteLong float64
}

// Cost returns the unrounded cost of record using rates. For tokens or cache reads
// without a reported modality it returns the maximum cost consistent with the reported
// totals, not a guessed exact split. The original record stays unchanged for
// reconciliation. Invalid prices and overflowing results are rejected, never converted to
// negative debits. Explicit VIDEO output uses rates.OutputVideo when priced; otherwise it
// is charged with the rest of the unallocated output.
func Cost(record Record, rates Rates) (float64, error) {
	for _, rate := range []float64{rates.Text, rates.Audio, rates.Image, rates.CachedText,
		rates.CachedAudio, rates.CachedImage, rates.OutputText, rates.OutputAudio, rates.Second, rates.Video, rates.CachedVideo,
		rates.OutputVideo, rates.PausedSecond, rates.VideoInputSecond, rates.CacheWrite, rates.CacheWriteLong} {
		if !finite(rate) {
			return 0, errors.WithStack(ErrInvalidPrice)
		}
	}
	var cost float64
	if record.Duration {
		if !finite(record.Seconds) || !finite(record.PausedSeconds) || !finite(record.VideoSeconds) {
			return 0, errors.Wrap(ErrInvalidUsage, "invalid realtime duration")
		}
		if record.VideoSeconds > record.Seconds {
			return 0, errors.Wrap(ErrInvalidUsage, "realtime video duration exceeds active duration")
		}
		cost = record.Seconds*rates.Second + record.PausedSeconds*rates.PausedSecond + record.VideoSeconds*rates.VideoInputSecond
	} else {
		if err := record.Tokens.Validate(); err != nil {
			return 0, err
		}
		cost = tokenCost(maximumCostCacheAllocation(record.Tokens, rates), rates)
	}
	if !finite(cost) || cost >= float64(math.MaxInt64) {
		return 0, errors.Wrap(ErrQuotaOverflow, "realtime cost exceeds quota range")
	}
	return cost, nil
}

// tokenCost returns the cost of validated tokens whose cache reads all have a modality.
// Tokens without one cost the dearest rate that they could have, so they are never charged
// below their real price.
func tokenCost(t Tokens, rates Rates) float64 {
	// Tokens the provider attributed to VIDEO get its rate; without one they are
	// charged with the unattributed remainder and pricing flags the receipt.
	var outputVideo int64
	if rates.OutputVideo > 0 {
		outputVideo = t.OutputVideo
	}
	write, writeLong := rates.CacheWrite, rates.CacheWriteLong
	if write == 0 {
		write = rates.Text
	}
	if writeLong == 0 {
		writeLong = max(write, rates.Text)
	}
	return float64(t.Text-t.CachedText-t.CacheWrite-t.CacheWriteLong)*rates.Text + float64(t.CachedText)*rates.CachedText +
		float64(t.CacheWrite)*write + float64(t.CacheWriteLong)*writeLong +
		float64(t.Audio-t.CachedAudio)*rates.Audio + float64(t.CachedAudio)*rates.CachedAudio +
		float64(t.Image-t.CachedImage)*rates.Image + float64(t.CachedImage)*rates.CachedImage +
		float64(t.Video-t.CachedVideo)*rates.Video + float64(t.CachedVideo)*rates.CachedVideo +
		float64(t.OutputText)*rates.OutputText + float64(t.OutputAudio)*rates.OutputAudio +
		float64(outputVideo)*rates.OutputVideo +
		float64(t.Unallocated)*max(rates.Text, rates.Audio, rates.Image, rates.Video) +
		float64(t.OutputUnallocated-outputVideo)*max(rates.OutputText, rates.OutputAudio, rates.OutputVideo)
}

// maximumCostCacheAllocation assigns the cached tokens of validated t whose modality
// the provider did not report to the modalities where the cache saves least, so no split
// consistent with the receipt costs more. Validate guarantees enough capacity.
// Parameters: t is a validated receipt and rates its prices. Returns: t with
// CachedUnallocated distributed.
func maximumCostCacheAllocation(t Tokens, rates Rates) Tokens {
	modalities := []struct {
		count  int64
		cached *int64
		saving float64
	}{
		{t.Text - t.CacheWrite - t.CacheWriteLong, &t.CachedText, rates.Text - rates.CachedText},
		{t.Audio, &t.CachedAudio, rates.Audio - rates.CachedAudio},
		{t.Image, &t.CachedImage, rates.Image - rates.CachedImage},
		{t.Video, &t.CachedVideo, rates.Video - rates.CachedVideo},
	}
	for t.CachedUnallocated > 0 {
		least := -1
		for i, m := range modalities {
			if m.count > *m.cached && (least < 0 || m.saving < modalities[least].saving) {
				least = i
			}
		}
		n := min(t.CachedUnallocated, modalities[least].count-*modalities[least].cached)
		*modalities[least].cached += n
		t.CachedUnallocated -= n
	}
	return t
}

// Validate verifies the disjoint token partitions of t and returns an error for
// negative counts, overflow, or a cached subset exceeding its parent modality.
func (t Tokens) Validate() error {
	if min(t.Input, t.Output, t.Text, t.Audio, t.Image, t.CachedText, t.CachedAudio, t.CachedImage, t.CachedUnallocated,
		t.OutputText, t.OutputAudio, t.Video, t.CachedVideo, t.ReasoningTokens, t.Unallocated, t.OutputUnallocated,
		t.OutputVideo, t.CacheWrite, t.CacheWriteLong) < 0 {
		return errors.Wrap(ErrInvalidUsage, "negative realtime token count")
	}
	if video, ok := remainder(t.Input, t.Text, t.Audio, t.Image, t.Unallocated); !ok || video != t.Video {
		return errors.Wrap(ErrInvalidUsage, "inconsistent realtime input modalities")
	}
	if audio, ok := remainder(t.Output, t.OutputText, t.OutputUnallocated); !ok || audio != t.OutputAudio ||
		t.ReasoningTokens > t.OutputText || t.OutputVideo > t.OutputUnallocated {
		return errors.Wrap(ErrInvalidUsage, "inconsistent realtime output modalities")
	}
	if _, ok := remainder(t.Text, t.CacheWrite, t.CacheWriteLong, t.CachedText); !ok {
		return errors.Wrap(ErrInvalidUsage, "realtime cache writes exceed uncached text")
	}
	// Unallocated input has no modality, so a cached subset can never be assigned
	// to it; keeping it outside the cache capacity preserves the guarantee that
	// maximumCostCacheAllocation always finds a modality with spare capacity.
	if _, ok := remainder(t.Input-t.Unallocated, t.CacheWrite, t.CacheWriteLong, t.CachedText, t.CachedAudio, t.CachedImage,
		t.CachedVideo, t.CachedUnallocated); !ok || t.CachedAudio > t.Audio || t.CachedImage > t.Image || t.CachedVideo > t.Video {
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
	if !finite(cost) || !finite(group) || tools < 0 {
		return 0, errors.Wrap(ErrInvalidUsage, "invalid realtime settlement amount")
	}
	value := cost * group
	if value >= 1<<53 {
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
