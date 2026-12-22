package gemini

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveTurnCause is why the provider may start another turn.
type liveTurnCause int

const (
	// liveTurnPossible is speech whose end the provider detects itself, and
	// liveTurnRequested an operation that asks for an answer. The zero value starts none.
	liveTurnPossible liveTurnCause = iota + 1
	liveTurnRequested

	// liveSilentResult schedules a function result that starts no turn.
	liveSilentResult = "SILENT"
)

// liveSessionEnd describes how a session's provider connection ended.
type liveSessionEnd struct {
	// orderly means that the provider sent a close frame, so it started nothing that it
	// did not report. proved means that it confirmed, after the caller left, to have read
	// everything, so a turn that it would detect itself has shown.
	orderly, proved bool
}

// liveTurnStarts describes what can start a turn in a session.
type liveTurnStarts struct {
	// speech means that the provider ends the user's turns itself, images that it can
	// answer an image without being asked, and history that the first complete content
	// only fills the conversation.
	speech, images, history bool
}

// liveSetupTurnStarts reads what can start a turn. Parameters: setup is the validated
// setup frame. Returns: speech unless automatic activity detection is switched off,
// because it is on by default.
func liveSetupTurnStarts(setup []byte) liveTurnStarts {
	var frame struct {
		Setup struct {
			Proactivity struct {
				Video bool `json:"proactiveVideo"`
			} `json:"proactivity"`
			History struct {
				Initial bool `json:"initialHistoryInClientContent"`
			} `json:"historyConfig"`
			Input struct {
				Detection struct {
					Disabled bool `json:"disabled"`
				} `json:"automaticActivityDetection"`
			} `json:"realtimeInputConfig"`
		} `json:"setup"`
	}
	if json.Unmarshal(setup, &frame) != nil {
		return liveTurnStarts{speech: true, images: true}
	}
	return liveTurnStarts{speech: !frame.Setup.Input.Detection.Disabled, images: frame.Setup.Proactivity.Video, history: frame.Setup.History.Initial}
}

// liveDetectsSpeech reports whether the provider ends the user's turns itself.
// Parameters: setup is the validated setup frame. Returns: false only when automatic
// activity detection is switched off.
func liveDetectsSpeech(setup []byte) bool { return liveSetupTurnStarts(setup).speech }

// asked records whether a client operation can make the provider start a turn. It is
// called before the operation is written. Parameters: data is a validated client frame.
// Returns: a function that takes the record back because the write failed.
func (s *liveSpend) asked(data []byte) func() {
	var frame struct {
		Input *struct {
			Audio json.RawMessage `json:"audio"`
			Media json.RawMessage `json:"mediaChunks"`
			Video json.RawMessage `json:"video"`
			Text  json.RawMessage `json:"text"`
			End   json.RawMessage `json:"activityEnd"`
			Pause json.RawMessage `json:"audioStreamEnd"`
		} `json:"realtimeInput"`
		Content *struct {
			Complete bool `json:"turnComplete"`
		} `json:"clientContent"`
		Tool *struct {
			Results []struct {
				Scheduling string `json:"scheduling"`
				Response   struct {
					Scheduling string `json:"scheduling"`
				} `json:"response"`
			} `json:"functionResponses"`
		} `json:"toolResponse"`
	}
	if json.Unmarshal(data, &frame) != nil {
		return func() {}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cause, speaking, continues, history := s.cause, s.speaking, s.continues, s.history
	if input := frame.Input; input != nil {
		if input.Audio != nil || input.Media != nil {
			s.speaking = true
			if !s.manual {
				s.cause = max(s.cause, liveTurnPossible)
			}
		}
		if s.watching && (input.Video != nil || input.Media != nil) {
			s.cause = max(s.cause, liveTurnPossible)
		}
		if input.Text != nil || (s.speaking && (input.End != nil || input.Pause != nil)) {
			s.cause = liveTurnRequested
		}
	}
	if frame.Content != nil && frame.Content.Complete {
		if !s.history {
			s.cause = liveTurnRequested
		}
		s.history = false
	}
	if frame.Tool != nil {
		for _, result := range frame.Tool.Results {
			// A SILENT result only joins the conversation; any other makes the provider go on.
			silent := result.Scheduling == liveSilentResult || result.Response.Scheduling == liveSilentResult
			s.continues = s.continues || !silent
		}
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cause, s.speaking, s.continues, s.history = min(s.cause, cause), speaking && s.speaking, continues && s.continues, history
	}
}

// ended decides whether a turn may have started that the gateway never saw. Such a turn
// is charged with what was reserved for it. Parameters: end describes the connection's
// end and results reports function results that no receipt covers. Returns: the decision,
// which finish applies.
func (s *liveSpend) ended(end liveSessionEnd, results bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unseen = !end.orderly && (s.cause == liveTurnRequested || !end.proved && (s.cause == liveTurnPossible || results && s.continues))
	return s.unseen
}

// unseenTurnLocked returns what a turn costs beyond its own input when it started
// unseen: the conversation it reads again and its output allowance, exactly as they were
// funded. Its tools are charged as one use of each paid one, which the receipts' collector
// adds (see GeminiLedger.MissTurn). Parameters: none. Returns: the estimate; the caller
// holds s.mu.
func (s *liveSpend) unseenTurnLocked() realtime.Estimate {
	next := s.carried
	if s.inflight {
		next = liveContextTokens(s.inflightEvidenceLocked())
	}
	turn := s.reserveLocked(realtime.HostedUses{}).Add(realtime.Estimate{Context: next})
	turn.Tools = realtime.HostedUses{}
	return turn
}

// liveOrderly reports whether err is a close frame of the provider. Parameters: err ended
// the reads. Returns: false for a connection that was lost.
func liveOrderly(err error) bool {
	var closed *websocket.CloseError
	return errors.As(err, &closed) && closed.Code != websocket.CloseAbnormalClosure
}
