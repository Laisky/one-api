package gemini

import (
	"github.com/Laisky/one-api/relay/realtime"
)

// Bounds of what one turn can cost besides its context, its input and its ordinary
// output. Receipts replace them; until then they must be funded. Sources, read
// 2026-12-22: https://cloud.google.com/vertex-ai/generative-ai/pricing (6,192 tokens per
// second of avatar video, see live_avatar.go) and
// https://ai.google.dev/gemini-api/docs/live-api/session-management (128k tokens of context).
const (
	// liveToolResultTokens bounds what the model reads from one search or one program.
	liveToolResultTokens = 8192
	// liveURLContextTokens is a full context window: a page can fill it.
	liveURLContextTokens = 131_072
)

// continueFrom adds a resumed conversation to the context that the first turn reads.
// Parameters: handle is the resumed session, nil for a new one. Returns: none.
func (s *liveSpend) continueFrom(handle *liveHandle) {
	if handle == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.carried += min(handle.Context, liveMaxContext)
}

// liveMaxContext keeps the arithmetic of a corrupted count far from overflowing.
const liveMaxContext = 1 << 32

// conversation bounds the tokens that the next turn reads again. Parameters: none.
func (s *liveSpend) conversation() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	context := s.carried
	if s.inflight {
		context = liveContextTokens(s.inflightEvidenceLocked())
	}
	return min(context+s.pending.InputTokens(), liveMaxContext)
}

// liveContextTokens returns the part of a turn that later turns read again. Parameters:
// turn is its estimate. Returns: all tokens except generated video, a second of which
// would alone take a twentieth of the largest context window.
func liveContextTokens(turn realtime.Estimate) int64 { return turn.TotalTokens() - turn.OutputVideo }

// useTools connects the provider-run tools of the session. Parameters: plan holds the
// declared tools and uses returns those of the running turn and of turns without a
// receipt; it is only called while a server frame is observed. Returns: none.
func (s *liveSpend) useTools(plan *realtime.GeminiToolPlan, uses func() (realtime.HostedUses, realtime.HostedUses)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.plan, s.uses = plan, uses
}

// readToolsLocked takes over what the last server frame proved. Parameters: none.
// Returns: none; the caller holds s.mu.
func (s *liveSpend) readToolsLocked() {
	if s.uses != nil {
		s.openTools, s.lostTools = s.uses()
	}
}

// closeTools records the uses of the whole session that no receipt contains. Parameters:
// lost are the final uses. Returns: none.
func (s *liveSpend) closeTools(lost realtime.HostedUses) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uses, s.openTools, s.lostTools = nil, realtime.HostedUses{}, lost
}

// reserveLocked returns what one turn may still add to its known work: output that has
// not arrived, results that tools give to the model and the charge of the tools.
// Parameters: open are uses that the turn already proved. Returns: the estimate; the
// caller holds s.mu.
func (s *liveSpend) reserveLocked(open realtime.HostedUses) realtime.Estimate {
	reserve := realtime.Estimate{Output: s.allowance}
	if s.avatar.enabled {
		reserve.OutputVideo = liveVideoReserveSeconds * liveVideoTokensPerSecond
	}
	declared := s.plan.Declared()
	if declared.IsZero() && open.IsZero() {
		return reserve
	}
	reserve.Text = liveToolResultTokens*(declared.Search+declared.Enterprise+declared.Maps+declared.Retrieval+declared.Code) +
		liveURLContextTokens*declared.URL
	reserve.Tools = s.plan.Reserve().Max(open)
	return reserve
}
