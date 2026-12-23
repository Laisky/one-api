package realtime

import (
	"encoding/json"
	"math"
)

// sessionInput holds the audio input settings of a session object in the current nested
// layout and in the earlier flat one.
type sessionInput struct {
	Format        json.RawMessage `json:"input_audio_format"`
	TurnDetection json.RawMessage `json:"turn_detection"`
	Transcription json.RawMessage `json:"input_audio_transcription"`
	Audio         struct {
		Input struct {
			Format        json.RawMessage `json:"format"`
			TurnDetection json.RawMessage `json:"turn_detection"`
			Transcription json.RawMessage `json:"transcription"`
		} `json:"input"`
	} `json:"audio"`
}

// format returns the raw input format, empty when the session names none. It takes no
// parameters.
func (s sessionInput) format() json.RawMessage { return stated(s.Audio.Input.Format, s.Format) }

// turnDetection returns the raw voice detection, empty when the session names none. It takes
// no parameters.
func (s sessionInput) turnDetection() json.RawMessage {
	return stated(s.Audio.Input.TurnDetection, s.TurnDetection)
}

// transcription returns the raw input transcription, empty when the session names none. It
// takes no parameters.
func (s sessionInput) transcription() json.RawMessage {
	return stated(s.Audio.Input.Transcription, s.Transcription)
}

// stated returns current, or legacy when current is absent. An explicit null is stated.
func stated(current, legacy json.RawMessage) json.RawMessage {
	if len(current) > 0 {
		return current
	}
	return legacy
}

// turnDetection is what a session's voice detection does.
type turnDetection struct {
	// enabled commits turns by itself, responds starts a response for each of them and
	// interrupts does so while another response runs.
	enabled, responds, interrupts bool
}

// sessionTurnDetection reads the voice detection of a session object. Parameters: raw is
// the object. Returns: the setting and whether the object names one; null switches it off,
// and responses are on unless it says otherwise.
func sessionTurnDetection(raw json.RawMessage) (turnDetection, bool) {
	var session sessionInput
	var setting *struct {
		Type       string `json:"type"`
		Responds   *bool  `json:"create_response"`
		Interrupts *bool  `json:"interrupt_response"`
	}
	// An absent setting is empty and does not decode either.
	if json.Unmarshal(raw, &session) != nil || json.Unmarshal(session.turnDetection(), &setting) != nil {
		return turnDetection{}, false
	}
	if setting == nil || setting.Type == "none" || setting.Type == "client_vad" {
		return turnDetection{}, true
	}
	return turnDetection{enabled: true, responds: setting.Responds == nil || *setting.Responds,
		interrupts: setting.Interrupts == nil || *setting.Interrupts}, true
}

// audioBytesPerSecond returns the data rate of a session's input format. Parameters:
// raw is the format object ({"type":"audio/pcm","rate":24000}) or its earlier name
// ("pcm16", "g711_ulaw", "g711_alaw"). Returns: bytes per second, or zero when the
// format is absent or unknown.
func audioBytesPerSecond(raw json.RawMessage) float64 {
	var format struct {
		Type string  `json:"type"`
		Rate float64 `json:"rate"`
	}
	if json.Unmarshal(raw, &format.Type) != nil && json.Unmarshal(raw, &format) != nil {
		return 0
	}
	switch format.Type {
	case "audio/pcm", "pcm16":
		if format.Rate > 0 {
			return 2 * format.Rate
		}
		return pcm16BytesPerSecond
	case "audio/pcmu", "audio/pcma", "g711_ulaw", "g711_alaw":
		return g711BytesPerSecond
	default:
		return 0
	}
}

// finite reports whether v is a finite number that is not negative, as every price and
// duration must be.
func finite(v float64) bool { return v >= 0 && !math.IsInf(v, 1) }

// remainder splits total into parts. Returns: what they leave of it, and false when a part
// is negative or they exceed total.
func remainder(total int64, parts ...int64) (int64, bool) {
	for _, part := range parts {
		if part < 0 || part > total {
			return 0, false
		}
		total -= part
	}
	return total, true
}
