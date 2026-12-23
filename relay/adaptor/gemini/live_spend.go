package gemini

import (
	"slices"
	"sync"

	"github.com/Laisky/errors/v2"
	glog "github.com/Laisky/go-utils/v7/log"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/realtime"
)

// Close reasons for funding decisions. They are diagnostics, not user payloads.
const (
	liveCloseQuotaExhausted  = "gemini_live_quota_exhausted"
	liveCloseUnpriceableWork = "gemini_live_unpriceable_input"
)

// SetLiveSpendGate attaches the prepaid session budget that every Live
// forwarding decision must consult. Parameters: c is the request context and
// gate is a non-nil controller-owned budget. Returns: none.
func SetLiveSpendGate(c *gin.Context, gate realtime.SpendGate) {
	c.Set(ctxkey.RealtimeSpendGate, gate)
}

// liveSpendGateFrom returns the attached budget. Parameters: c is the request
// context. Returns: nil when no budget is attached; Live then fails closed.
func liveSpendGateFrom(c *gin.Context) realtime.SpendGate {
	value, ok := c.Get(ctxkey.RealtimeSpendGate)
	if !ok {
		return nil
	}
	gate, _ := value.(realtime.SpendGate)
	return gate
}

// liveSpend keeps a session's prepaid reservation ahead of its provider work.
// Gemini Live re-bills the whole conversation context on every turn and streams
// output before the per-turn receipt, so the exposure is modeled per turn:
//   - an in-flight turn costs its context, its inputs, the output streamed so
//     far and an output allowance for hidden thinking and the next frame;
//   - client work forwarded since that turn started can start one more turn,
//     whose context also contains the in-flight turn and its output.
//
// Both socket readers share the tracker; its mutex serializes every funding
// decision so that one reservation can never fund two forwarded frames.
type liveSpend struct {
	mu              sync.Mutex
	lg              glog.Logger
	gate            realtime.SpendGate
	allowance       int64
	carried         int64
	pending         realtime.Estimate
	pendingWork     bool
	inflight        bool
	inflightContext int64
	inflightInput   realtime.Estimate
	inflightOutput  realtime.Estimate
	unreceipted     realtime.Estimate
	exhausted       bool

	// cause is why client work since the in-flight turn may start another one,
	// speaking marks audio in it and continues a function result that is not silent.
	// manual means that the client ends its turns itself, and unseen that a turn may
	// have started without being seen.
	cause               liveTurnCause
	speaking, continues bool
	manual, unseen      bool

	// history means that the first complete content is history that starts no turn, and
	// watching that images can start one like speech.
	history, watching bool

	// trail tells trailing microphone audio from other open work, and speech replaces the
	// turns of a session that only transcribes; it is nil for any other.
	trail  liveTrail
	speech *liveSpeech
	avatar liveAvatar
	// plan holds the provider-run tools, uses reads them from the receipts' collector,
	// openTools ran in the in-flight turn and lostTools in turns without a receipt.
	plan                 *realtime.GeminiToolPlan
	uses                 func() (realtime.HostedUses, realtime.HostedUses)
	openTools, lostTools realtime.HostedUses
}

// newLiveSpend creates the tracker after setup validation. Parameters: gate is
// the session budget, setup the validated, model-pinned setup frame and lg the
// request logger value (it never retains the gin context). Returns: a tracker
// whose first turn re-bills the setup context, or an error wrapping
// realtime.ErrUnpriceableInput for setup content that cannot be bounded or
// priced. The setup's media becomes modality-less context and its response
// modality is produced by every turn, so both must have a price before the
// setup is forwarded; later client operations are priced one by one.
func newLiveSpend(gate realtime.SpendGate, setup []byte, lg glog.Logger) (*liveSpend, error) {
	estimate, err := estimateLiveContent(setup)
	if err != nil {
		return nil, err
	}
	modalities := estimate
	if liveSetupAnswersInAudio(setup) {
		modalities.OutputAudio = max(modalities.OutputAudio, 1)
	} else {
		modalities.OutputText = max(modalities.OutputText, 1)
	}
	avatar := liveSetupAvatar(setup)
	if avatar.enabled {
		modalities.OutputVideo = 1
	}
	if err := gate.Priceable(modalities); err != nil {
		return nil, errors.Wrap(err, "price Live setup modalities")
	}
	starts := liveSetupTurnStarts(setup)
	return &liveSpend{lg: lg, gate: gate, allowance: liveTurnOutputAllowance(setup), carried: estimate.InputTokens(),
		manual: !starts.speech, watching: starts.images, history: starts.history, avatar: avatar,
		trail: liveTrail{reasons: liveReasonsAhead(setup)}}, nil
}

// liveSetupAnswersInAudio reports the response modality of a validated setup.
// Parameters: setup is the frame prepareLiveSetupForResource produced, which
// always names exactly one modality. Returns: true for AUDIO, and also when the
// frame cannot be read, so an unknown modality is priced as the costlier audio. An
// avatar speaks, so VIDEO is audio too.
func liveSetupAnswersInAudio(setup []byte) bool {
	settings, ok := readLiveSetup[struct {
		Generation struct {
			Modalities []string `json:"responseModalities"`
		} `json:"generationConfig"`
	}](setup)
	return !ok || !slices.Equal(settings.Generation.Modalities, []string{"TEXT"})
}

// refuse records why a client operation was not forwarded. Parameters: err is
// the estimation or funding error. Returns: the close reason for the client.
// Budget exhaustion is already logged by the gate with its balances.
func (s *liveSpend) refuse(err error) string {
	reason := liveSpendCloseReason(err)
	if reason != liveCloseQuotaExhausted && s.lg != nil {
		s.lg.Warn("Gemini Live client operation refused before forwarding", zap.String("close_reason", reason), zap.Error(err))
	}
	return reason
}

// exposureLocked returns the funding bound of all unreceipted work. Parameters:
// pending and pendingWork describe client work forwarded since the in-flight
// turn started. Returns: an estimate; the caller holds s.mu.
func (s *liveSpend) exposureLocked(pending realtime.Estimate, pendingWork bool) realtime.Estimate {
	// Turns that ended without a receipt are incurred work no receipt will
	// ever commit, so they stay funded until settlement.
	exposure := s.unreceipted.Add(realtime.Estimate{Tools: s.lostTools})
	nextContext := s.carried
	if s.inflight {
		turn := s.inflightEvidenceLocked().Add(s.reserveLocked(s.openTools))
		exposure = exposure.Add(turn)
		nextContext = liveContextTokens(turn)
	}
	if pendingWork {
		exposure = exposure.Add(pending).Add(s.reserveLocked(realtime.HostedUses{})).Add(realtime.Estimate{Context: nextContext})
	}
	return exposure
}

// admit funds one client operation before it is forwarded. Parameters: input
// bounds the operation's own tokens; controls carry none but may start a turn.
// Returns: nil when funded, or an error wrapping realtime.ErrBudgetExhausted.
// A refused operation leaves the tracker unchanged and must never be forwarded.
func (s *liveSpend) admit(input realtime.Estimate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	pending := s.pending.Add(input)
	if err := s.fundLocked(s.exposureLocked(pending, true), "fund Live client operation"); err != nil {
		return err
	}
	s.pending, s.pendingWork = pending, true
	return nil
}

// record accounts for one trusted server frame before it is forwarded. Parameters: output is
// what the frame adds to the output of the turn, modelWork reports model output or a
// receipt, and receipts are the records the collector committed for this frame. Returns:
// nil while the session remains funded, or an error wrapping realtime.ErrBudgetExhausted;
// the caller must then stop the provider session.
func (s *liveSpend) record(output realtime.Estimate, modelWork bool, receipts []realtime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if modelWork && !s.inflight {
		s.inflight, s.inflightContext, s.inflightInput = true, s.carried, s.pending
		s.inflightOutput, s.pending, s.pendingWork = realtime.Estimate{}, realtime.Estimate{}, false
		s.cause, s.speaking, s.continues = 0, false, false
		s.trail.heard, s.trail.announced = false, false
	}
	if s.inflight {
		s.inflightOutput = s.inflightOutput.Add(output)
	}
	s.readToolsLocked()
	for _, receipt := range receipts {
		s.gate.Commit(receipt)
		// The provider's own counts replace every estimate of this turn. Its
		// prompt and output both re-enter the context of the next turn.
		// Validated receipts guarantee Input+Output does not overflow.
		s.carried = receipt.Tokens.Input + receipt.Tokens.Output - receipt.Tokens.OutputVideo
		s.closeTurnLocked()
		s.trail.receipted = true
	}
	return s.fundLocked(s.exposureLocked(s.pending, s.pendingWork), "fund Live provider work")
}

// fundLocked extends the reservation to cover work. The first refusal is final. Parameters:
// exposure is all work without a receipt and purpose names it in the error. Returns: nil when
// funded, or an error wrapping realtime.ErrBudgetExhausted; the caller holds s.mu.
func (s *liveSpend) fundLocked(exposure realtime.Estimate, purpose string) error {
	if s.exhausted {
		return errors.WithStack(realtime.ErrBudgetExhausted)
	}
	err := s.gate.Ensure(exposure)
	s.exhausted = err != nil
	return errors.Wrap(err, purpose)
}

// closeTurnLocked forgets the in-flight turn, which was charged or moved to unreceipted. It
// takes no parameters; the caller holds s.mu.
func (s *liveSpend) closeTurnLocked() {
	s.inflight, s.inflightContext = false, 0
	s.inflightInput, s.inflightOutput = realtime.Estimate{}, realtime.Estimate{}
}

// rolloverUnreceiptedTurn keeps the evidence of a turn the provider ended
// without a usage receipt when the next turn starts, so a later receipt for
// that next turn cannot erase it. Parameters: none. Returns: none. The ended
// turn's context, inputs and streamed output become permanent evidence and
// the next turn's context.
func (s *liveSpend) rolloverUnreceiptedTurn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inflight {
		return
	}
	turn := s.inflightEvidenceLocked()
	s.unreceipted = s.unreceipted.Add(turn)
	s.carried = liveContextTokens(turn)
	s.closeTurnLocked()
}

// inflightEvidenceLocked returns the work the in-flight turn demonstrably
// incurred: its context, inputs and streamed output, without the allowance.
// Parameters: none. Returns: the estimate; the caller holds s.mu.
func (s *liveSpend) inflightEvidenceLocked() realtime.Estimate {
	return s.inflightInput.Add(realtime.Estimate{Context: s.inflightContext}).Add(s.inflightOutput)
}

// finish reports the unreceipted work the provider demonstrably received.
// Parameters: none. Returns: none. Allowances for turns that never started are
// excluded, unless ended found that one may have started unseen; an in-flight
// turn keeps its context, inputs and streamed output, and turns that ended
// without a receipt keep theirs. Speech that nothing answered adds the first
// moment of a turn that would have, and a session that left nothing else open is
// reported as such.
func (s *liveSpend) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.speech != nil {
		s.settleLocked(s.speech.open(false), s.speech.open(true))
		return
	}
	evidence := s.pending.Add(s.unreceipted).Add(realtime.Estimate{Tools: s.lostTools})
	if s.inflight {
		evidence = evidence.Add(s.inflightEvidenceLocked())
	}
	switch {
	case s.unseen:
		evidence = evidence.Add(s.unseenTurnLocked())
	case s.trail.only || s.cause == liveTurnPossible && !s.inflight:
		evidence = evidence.Add(s.trailingTurnLocked())
	}
	s.settleLocked(evidence, evidence)
}

// settleLocked ends the reservation. Parameters: trailing is the work without a receipt of a
// session that left only audio open, and evidence that of any other. Returns: none; the
// caller holds s.mu.
func (s *liveSpend) settleLocked(trailing, evidence realtime.Estimate) {
	if gate, ok := s.gate.(realtime.TrailingAudioGate); ok && s.trail.only {
		gate.FinishTrailingAudio(trailing)
		return
	}
	s.gate.Finish(evidence)
}

// awaiting reports client work that no turn has answered. Parameters: none.
func (s *liveSpend) awaiting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingWork
}

// isExhausted reports whether a funding decision stopped the session.
// Parameters: none. Returns: true after any refused operation or frame.
func (s *liveSpend) isExhausted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exhausted
}

// liveSpendCloseReason maps a refused operation to a stable close reason.
// Parameters: err is a funding or estimation error. Returns: the reason.
func liveSpendCloseReason(err error) string {
	if errors.Is(err, realtime.ErrUnpriceableInput) {
		return liveCloseUnpriceableWork
	}
	if errors.Is(err, realtime.ErrBudgetExhausted) {
		return liveCloseQuotaExhausted
	}
	return "gemini_live_invalid_client_frame"
}
