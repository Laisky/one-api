package realtime

import (
	"cmp"
	"encoding/json"

	"github.com/Laisky/errors/v2"
)

// GeminiLedger collects server-only Live usage snapshots into the shared billing
// ledger. It is single-writer; inspect it only after the upstream reader stops.
// Unlike OpenAI, Google does not publish a response ID on each receipt, so
// duplicate suppression is limited to the current server-delimited turn.
type GeminiLedger struct {
	Ledger     *Ledger
	pending    *Record
	last       *Record
	active     bool
	waiting    bool
	inProgress bool
	invalid    bool
	finished   bool
	unanchored bool
	// transcribes means that the session has no turns, see DeclareTranscription.
	transcribes bool
	// tools counts provider-run tools that are charged besides tokens.
	tools geminiToolMeter
}

// NewGeminiLedger creates an independent collector. Parameters: none. Returns:
// an idle ledger, for which connecting without sending work incurs no charge.
func NewGeminiLedger() *GeminiLedger { return &GeminiLedger{Ledger: NewLedger()} }

// AwaitingReceipt reports whether a turn ended without its usage receipt.
// Parameters: none. Returns: true from that turn boundary until a receipt
// commits it or new model work starts the next turn without one.
func (g *GeminiLedger) AwaitingReceipt() bool { return g.waiting }

// Settled reports whether receipts cover every turn that was seen. Parameters: none.
// Returns: true before Finish while no turn is running and nothing was ever missing. In a
// session that only transcribes, open speech is no gap: the audio sent tells what it can cost.
func (g *GeminiLedger) Settled() bool {
	if g.transcribes {
		return !g.finished && !g.invalid && !g.Ledger.HasUsageGap()
	}
	return !g.finished && !g.active && !g.waiting && !g.inProgress && !g.invalid && !g.unanchored && g.pending == nil && !g.Ledger.HasUsageGap()
}

// DeclareTranscription tells the collector that the session's model only turns speech into
// text. Such a session has no turns and never sends turnComplete: every usageMetadata is the
// receipt of the audio since the previous one (observed with gemini-3.5-transcribe-live on
// Vertex AI, 2026-12-22). Parameters: none. Returns: none. Call it before Observe.
func (g *GeminiLedger) DeclareTranscription() { g.transcribes = true }

// Observe accepts only a trusted upstream JSON frame. Parameters: message is the
// frame. Returns: a classifiable error; valid earlier records remain billable.
// Input/output transcription deltas are never separately tokenized or charged.
func (g *GeminiLedger) Observe(message []byte) error {
	if g.finished || g.Ledger.stopped {
		return errors.WithStack(ErrLedgerLimit)
	}
	if err := ValidateGeminiJSON(message); err != nil {
		return g.MarkIncomplete("invalid or ambiguous Gemini server JSON")
	}
	var event struct {
		Usage   json.RawMessage `json:"usageMetadata"`
		Content struct {
			Model       json.RawMessage `json:"modelTurn"`
			Input       json.RawMessage `json:"inputTranscription"`
			Interim     json.RawMessage `json:"interimInputTranscription"`
			Output      json.RawMessage `json:"outputTranscription"`
			Complete    bool            `json:"turnComplete"`
			Interrupted bool            `json:"interrupted"`
			Status      string          `json:"interactionStatus"`
		} `json:"serverContent"`
		Tool   json.RawMessage `json:"toolCall"`
		Status string          `json:"interactionStatus"`
	}
	if err := json.Unmarshal(message, &event); err != nil {
		return g.MarkIncomplete("invalid Gemini server event")
	}
	content := event.Content
	if g.transcribes {
		return g.observeTranscript(event.Usage, content.Input != nil || content.Interim != nil)
	}
	if !g.active && (event.Tool != nil || content.Model != nil) {
		g.beginTurn()
	}
	wasInProgress, status := g.inProgress, cmp.Or(content.Status, event.Status)
	g.inProgress = status == "IN_PROGRESS" || wasInProgress && status != "IDLE"
	if (content.Input != nil || content.Output != nil || content.Interim != nil || content.Interrupted) && g.last == nil && !g.waiting {
		// Transcriptions can arrive out of order. They indicate work, but not a
		// new charge or a turn boundary. The provider's TEXT receipt pays them.
		// A turn that ended without usage stays waiting: activating here would
		// let the next turn's receipt pass as the ended turn's late receipt.
		g.active = true
	}
	g.tools.observe(message, !g.active)
	// An independent IDLE event, without a second spoken turnComplete, also
	// ends Extended Thinking background work. Repeated idle notifications do
	// not create phantom turns. A later receipt can fill the waiting boundary.
	terminal := content.Complete && !g.inProgress || status == "IDLE" && wasInProgress
	// An invalid final receipt must reach the transport's stop-on-metering-error
	// boundary, also when earlier valid usage is committed below.
	var receiptErr error
	if event.Usage != nil {
		record, err := DecodeGeminiUsage(event.Usage)
		g.invalid = err != nil
		if err != nil {
			receiptErr = g.Ledger.recordIssue(err)
		} else {
			if g.last != nil && !g.active && !g.waiting && !terminal {
				// Do not globally deduplicate equal token counts. Stage the
				// snapshot until a new turn boundary identifies its scope.
				g.unanchored = true
			}
			if g.pending != nil && !geminiSnapshotExtends(g.pending.Tokens, record.Tokens) {
				return g.MarkIncomplete("Gemini usage regressed within a turn")
			}
			g.pending = &record
			if g.waiting {
				return g.commit()
			}
		}
	}
	if !terminal {
		return receiptErr
	}
	if g.pending == nil {
		g.waiting, g.active = true, false
		return receiptErr
	}
	if err := g.commit(); err != nil {
		return err
	}
	return receiptErr
}

// beginTurn starts a new deduplication scope, because equal token counts of two different
// turns are both chargeable. It takes no parameters and returns nothing.
func (g *GeminiLedger) beginTurn() {
	if g.unanchored {
		g.pending, g.unanchored = nil, false
		_ = g.MarkIncomplete("Gemini usage snapshot had no attributable turn")
	}
	if g.waiting {
		_ = g.MarkIncomplete("Gemini turn ended without usage")
		g.tools.miss()
	}
	g.tools.begin()
	g.last, g.waiting, g.active = nil, false, true
}

// observeTranscript records a frame of a session that only transcribes. Parameters: usage is
// the frame's usageMetadata, nil without one, and text tells whether it has a transcript.
// Returns: an error for a receipt that cannot be read, whose audio stays a usage gap, or at
// the ledger's capacity. Every receipt is charged, also one that repeats the last counts.
func (g *GeminiLedger) observeTranscript(usage json.RawMessage, text bool) error {
	g.active = g.active || text
	if usage == nil {
		return nil
	}
	record, err := DecodeGeminiUsage(usage)
	if err != nil {
		_ = g.MarkIncomplete("Gemini transcript came with a rejected usage receipt")
		return g.Ledger.recordIssue(err)
	}
	g.pending = &record
	return g.commit()
}

// geminiSnapshotExtends checks cumulative refinements within one turn only.
// Parameters: old and next are validated counters. Returns: true for monotonic
// partitions, including exact duplicate snapshots. Context shrink across turns
// is intentionally not subject to this check.
func geminiSnapshotExtends(old, next Tokens) bool {
	return next.Input >= old.Input && next.Output >= old.Output &&
		next.Text >= old.Text && next.Audio >= old.Audio && next.Image >= old.Image && next.Video >= old.Video &&
		next.OutputText >= old.OutputText && next.OutputAudio >= old.OutputAudio && next.ReasoningTokens >= old.ReasoningTokens &&
		next.OutputVideo >= old.OutputVideo
}

// commit records the pending receipt of the current turn once. Parameters: none. Returns: an
// error at the ledger capacity; the final accepted receipt is retained before stopping.
func (g *GeminiLedger) commit() error {
	record := *g.pending
	record.Tools = g.tools.uses(&g.tools.open, false).Counts()
	if err := g.Ledger.appendRecord(record); err != nil {
		return err
	}
	g.tools.take()
	if g.invalid {
		// A valid snapshot in a later turn cannot repair this rejected final
		// receipt. Keep measured work, but preserve its reconciliation gap.
		_ = g.MarkIncomplete("Gemini turn committed with a rejected usage receipt")
		g.invalid = false
	}
	g.last, g.pending = g.pending, nil
	g.active, g.waiting, g.unanchored = false, false, false
	if len(g.Ledger.Records) >= MaxRecords {
		return g.Ledger.stop()
	}
	return nil
}

// MarkIncomplete records a payload-free reconciliation diagnostic. Parameters:
// reason is an internal diagnostic, never provider text. Returns: the issue.
func (g *GeminiLedger) MarkIncomplete(reason string) error { return g.Ledger.gap(reason) }

// Finish seals the collector after both socket pumps join. Parameters: pendingInput
// reports client work sent after the last observed final turn. Returns: the
// shared receipt ledger. Missing evidence keeps the existing reservation floor;
// partial measured work is not discarded, and an explicit idle session is free.
func (g *GeminiLedger) Finish(pendingInput bool) *Ledger {
	if g.finished {
		return g.Ledger
	}
	g.finished = true
	if g.unanchored {
		g.pending = nil
		_ = g.MarkIncomplete("Gemini usage snapshot had no attributable final turn")
	}
	if g.pending != nil {
		_ = g.commit()
		_ = g.MarkIncomplete("Gemini connection ended before final turn boundary")
	}
	if g.active || g.waiting || g.inProgress || g.invalid || pendingInput {
		_ = g.MarkIncomplete("Gemini connection ended with unresolved work")
	}
	g.finishTools(g.active || g.waiting || g.inProgress)
	return g.Ledger
}
