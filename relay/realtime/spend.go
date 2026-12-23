package realtime

import (
	"github.com/Laisky/errors/v2"
	"github.com/Laisky/one-api/common/helper"
)

// ErrBudgetExhausted reports that a session's prepaid reservation cannot fund
// more provider work. Transports must stop forwarding when they receive it.
var ErrBudgetExhausted = errors.New("realtime session budget exhausted")

// ErrUnpriceableInput reports client work whose cost cannot be bounded before
// forwarding, such as a provider-fetched file reference or an unknown media type.
var ErrUnpriceableInput = errors.New("realtime input cannot be priced before forwarding")

// Estimate is a conservative token-level upper bound of session work that has
// no authoritative receipt yet. Modality-specific fields hold work whose kind is
// known from the wire; Context holds re-billed conversation input and Output
// holds output allowances whose modality is unknown, so a SpendGate prices them
// at the session's most expensive input and output rates respectively. OutputVideo is
// generated video, which costs less per token than speech and is never part of Output.
// Tools counts uses of provider-run tools that are charged besides tokens.
type Estimate struct {
	Text, Audio, Image, Video            int64
	OutputText, OutputAudio, OutputVideo int64
	Context, Output                      int64
	Tools                                HostedUses
}

// Add returns the saturating sum of e and other. Parameters: other is a second
// nonnegative estimate. Returns: the combined estimate; values never wrap.
func (e Estimate) Add(other Estimate) Estimate {
	return Estimate{
		Text: helper.SaturatingAdd(e.Text, other.Text), Audio: helper.SaturatingAdd(e.Audio, other.Audio),
		Image: helper.SaturatingAdd(e.Image, other.Image), Video: helper.SaturatingAdd(e.Video, other.Video),
		OutputText:  helper.SaturatingAdd(e.OutputText, other.OutputText),
		OutputAudio: helper.SaturatingAdd(e.OutputAudio, other.OutputAudio),
		OutputVideo: helper.SaturatingAdd(e.OutputVideo, other.OutputVideo),
		Tools:       e.Tools.Add(other.Tools),
		Context:     helper.SaturatingAdd(e.Context, other.Context), Output: helper.SaturatingAdd(e.Output, other.Output),
	}
}

// InputTokens returns every input token of e, including context. Parameters:
// none. Returns: the saturating total.
func (e Estimate) InputTokens() int64 {
	return helper.SaturatingAdd(helper.SaturatingAdd(helper.SaturatingAdd(e.Text, e.Audio), helper.SaturatingAdd(e.Image, e.Video)), e.Context)
}

// OutputTokens returns every output token of e, including allowances.
// Parameters: none. Returns: the saturating total.
func (e Estimate) OutputTokens() int64 {
	return helper.SaturatingAdd(helper.SaturatingAdd(helper.SaturatingAdd(e.OutputText, e.OutputAudio), e.OutputVideo), e.Output)
}

// TotalTokens returns every input and output token of e. Parameters: none.
// Returns: the saturating total.
func (e Estimate) TotalTokens() int64 { return helper.SaturatingAdd(e.InputTokens(), e.OutputTokens()) }

// IsZero reports whether e describes no work. Parameters: none. Returns: true
// when every bucket is zero.
func (e Estimate) IsZero() bool { return e == Estimate{} }

// SpendGate funds provider work before a transport forwards it and keeps the
// session's prepaid reservation ahead of observed and estimated spend. All
// methods must be safe for concurrent use by a session's two socket readers.
type SpendGate interface {
	// Commit adds one authoritative receipt to observed spend. Parameters:
	// record is a decoded provider receipt. Returns: none; pricing gaps remain
	// visible to settlement, which reprices the complete ledger.
	Commit(record Record)
	// Ensure atomically reserves enough durable quota for observed spend plus
	// pending, the bound of all unreceipted work including any work about to be
	// forwarded. Parameters: pending is that bound. Returns: nil when funded,
	// or an error wrapping ErrBudgetExhausted (no quota) or ErrUnpriceableInput
	// (a bucket of pending has no price); the caller must not forward.
	Ensure(pending Estimate) error
	// Priceable reports, without funding anything, whether every modality
	// bucket of e has a price. A transport calls it before enabling work whose
	// modality later estimates cannot name, such as a session's response
	// modality or setup media that becomes context. Parameters: e names those
	// modalities. Returns: nil, or an error wrapping ErrUnpriceableInput.
	Priceable(e Estimate) error
	// Finish records the unreceipted work the provider demonstrably received
	// once both readers have joined. Parameters: evidence excludes allowances
	// for turns that never started, but contains the whole estimate of a turn
	// that may have started unseen. Returns: none.
	Finish(evidence Estimate)
}

// ReasonTrailingAudio labels the charge of a session that only left microphone audio open:
// its receipts and an upper bound of the one turn that could have begun to answer it.
const ReasonTrailingAudio = "trailing_microphone_audio"

// TrailingAudioGate is a SpendGate that settles such a session at that bound instead of
// keeping its initial reservation. Without it the ordinary Finish applies.
type TrailingAudioGate interface {
	// FinishTrailingAudio replaces Finish. Parameters: evidence is the audio since the last
	// receipt and the bound of the turn. Returns: none.
	FinishTrailingAudio(evidence Estimate)
}
