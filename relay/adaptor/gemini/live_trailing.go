package gemini

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/one-api/relay/realtime"
)

// A microphone that stays open sends audio after the last receipt of nearly every session.
// Google counts only the speech that it detects: twenty seconds of silence before a sentence
// added nothing to the receipt of a Vertex session on 2026-12-22. A session in which nothing
// but such audio is open therefore costs its receipts and one turn that could have begun
// without being seen, whose output is bounded here instead of by a whole answer.
//
// The provider shows a turn at once, and the gateway still reads for a moment after the
// caller has left, so only the thinking before the first frame can stay hidden. The receipts
// of that day's sessions report 29 to 63 thinking tokens for each turn.
const (
	liveTrailingOutputTokens = 128
	liveTrailingVideoSeconds = 1
)

// liveTrail remembers what is open besides microphone audio since the last receipt.
type liveTrail struct {
	// receipted means that the provider has reported a turn, heard that it detected speech
	// which no turn has answered, and announced that it opened a turn.
	receipted, heard, announced bool
	// reasons means that the model may think for any time before it is heard.
	reasons bool
	// only is the decision of trailing, which finish applies.
	only bool
}

// liveReasonsAhead reports whether a session's model can think in the background for longer
// than a moment. Parameters: setup is the validated, model-pinned setup frame. Returns: true
// for Extended Thinking, for thinking settings other than the minimal level and for a frame
// that cannot be read.
func liveReasonsAhead(setup []byte) bool {
	var frame struct {
		Setup struct {
			Model      string `json:"model"`
			Generation struct {
				Thinking *struct {
					Level string `json:"thinkingLevel"`
				} `json:"thinkingConfig"`
			} `json:"generationConfig"`
		} `json:"setup"`
	}
	if json.Unmarshal(setup, &frame) != nil || strings.Contains(frame.Setup.Model, "extended-thinking") {
		return true
	}
	thinking := frame.Setup.Generation.Thinking
	return thinking != nil && !strings.EqualFold(thinking.Level, "MINIMAL")
}

// notice reads the signs of a coming turn from a provider frame without model output.
// Parameters: data is the frame. Returns: none. Detected speech, its text and an
// interruption need an answer. An empty serverContent precedes the frames of a turn. The
// turn that begins next settles all of them.
func (s *liveSpend) notice(data []byte) {
	var event struct {
		Voice   json.RawMessage            `json:"voiceActivity"`
		Signal  json.RawMessage            `json:"voiceActivityDetectionSignal"`
		Content map[string]json.RawMessage `json:"serverContent"`
	}
	if json.Unmarshal(data, &event) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.speech != nil {
		s.speech.notice(event.Voice, event.Content["inputTranscription"] != nil || event.Content["interimInputTranscription"] != nil)
		return
	}
	if event.Voice != nil || event.Signal != nil || string(event.Content["interrupted"]) == "true" {
		s.trail.heard = true
	}
	if s.inflight {
		return
	}
	if event.Content["inputTranscription"] != nil || event.Content["interimInputTranscription"] != nil {
		s.trail.heard = true
	}
	s.trail.announced = s.trail.announced || event.Content != nil && len(event.Content) == 0
}

// trailing decides whether microphone audio is all that a session left open. It follows
// ended. Parameters: end describes the connection's end, settled means that receipts cover
// every turn that was seen and results reports function results that no receipt covers.
// Returns: the decision, which finish applies. It is false when anything else can still
// cost something: detected speech, an announced turn, a request, a picture or a connection
// that was lost.
func (s *liveSpend) trailing(end liveSessionEnd, settled, results bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := end.orderly || end.proved
	audio := s.pending.Audio > 0 && s.pending == realtime.Estimate{Audio: s.pending.Audio}
	lost := s.unseen || s.inflight || !s.unreceipted.IsZero() || !s.lostTools.IsZero()
	asked := s.cause == liveTurnRequested || s.continues || results
	s.trail.only = seen && settled && audio && !lost && !asked && s.trail.receipted && !s.trail.heard && !s.trail.announced
	return s.trail.only
}

// trailingTurnLocked returns what a turn costs beyond its own input when it began to answer
// trailing audio unseen: the conversation that it reads again and its first output.
// Parameters: none. Returns: the estimate; the caller holds s.mu. No paid tool is included,
// because a turn uses one only after it was announced.
func (s *liveSpend) trailingTurnLocked() realtime.Estimate {
	turn := realtime.Estimate{Context: s.carried, Output: s.allowance}
	if !s.trail.reasons {
		turn.Output = min(turn.Output, liveTrailingOutputTokens)
	}
	if s.avatar.enabled {
		turn.OutputVideo = liveTrailingVideoSeconds * liveVideoTokensPerSecond
	}
	return turn
}
