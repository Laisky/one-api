package realtime

import (
	"encoding/json"
)

// DeclareTranscription tells the collector that the session's model only turns speech into
// text. Such a session has no turns and never sends turnComplete: every usageMetadata is the
// receipt of the audio since the previous one (observed with gemini-3.5-transcribe-live on
// Vertex AI, 2026-12-22). Parameters: none. Returns: none. Call it before Observe.
func (g *GeminiLedger) DeclareTranscription() { g.transcribes = true }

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
