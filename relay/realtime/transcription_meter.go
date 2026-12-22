package realtime

import (
	"encoding/json"
	"math"
	"strings"
	"sync"

	"github.com/Laisky/errors/v2"
)

// committedTurnTranscribers start work only after input_audio_buffer.commit, so audio
// that was never committed costs nothing. Every other model is assumed to transcribe
// audio as it arrives, which gpt-realtime-whisper and gpt-live-transcribe do.
var committedTurnTranscribers = []string{"gpt-transcribe", "whisper-1", "gpt-4o-transcribe", "gpt-4o-mini-transcribe"}

// TranscriptionMeter measures the audio of a transcription session that is billed by
// duration. The provider's receipts stay authoritative; the meter only supplies the
// audio they do not cover, so a lost or unusable receipt is still charged and the
// session can be funded before its receipts arrive. All methods are safe for
// concurrent use.
type TranscriptionMeter struct {
	mu sync.Mutex
	// immediate reports that the model transcribes audio before it is committed.
	immediate bool
	// bytesPerSecond is the confirmed input format; unanswered updates may only lower
	// it, which can overstate but never understate the audio that follows.
	bytesPerSecond float64
	updates        int
	// segmented reports that the provider's turn detection commits the audio.
	segmented bool
	forwarded float64
	// open is audio after the last commit, commits the audio of forwarded commits the
	// provider has not answered, and items the audio of committed items that still lack
	// a receipt. cleared is discarded audio that was already transcribed.
	open, cleared float64
	commits       []float64
	items         map[string]float64
	receipted     float64
	seenRecords   int
}

// transcriptionSession is the part of a session object that decides how audio is
// measured, in its current nested and its earlier flat form.
type transcriptionSession struct {
	Format        json.RawMessage `json:"input_audio_format"`
	TurnDetection json.RawMessage `json:"turn_detection"`
	Audio         struct {
		Input struct {
			Format        json.RawMessage `json:"format"`
			TurnDetection json.RawMessage `json:"turn_detection"`
		} `json:"input"`
	} `json:"audio"`
}

// NewTranscriptionMeter returns a meter for one session. Parameters: model is the
// upstream transcription model bound to the session.
func NewTranscriptionMeter(model string) *TranscriptionMeter {
	immediate := true
	for _, name := range committedTurnTranscribers {
		if model == name || strings.HasPrefix(model, name+"-") {
			immediate = false
		}
	}
	return &TranscriptionMeter{immediate: immediate, bytesPerSecond: pcm16BytesPerSecond, items: make(map[string]float64)}
}

// ObserveClient applies one client event that is about to be forwarded, and funds its
// audio. Parameters: message is a client frame whose billing keys were checked for
// duplicates and fund reserves quota for the whole session including it. Returns:
// fund's error, after which the audio is not counted and must not be forwarded, or an
// ErrInvalidUsage error for an event that cannot be read or that commits too far ahead.
func (m *TranscriptionMeter) ObserveClient(message []byte, fund func([]Record) error) error {
	var event struct {
		Type    string               `json:"type"`
		Audio   string               `json:"audio"`
		Session transcriptionSession `json:"session"`
	}
	if err := json.Unmarshal(message, &event); err != nil {
		return errors.Wrap(ErrInvalidUsage, "the event is not valid JSON")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch event.Type {
	case "input_audio_buffer.append":
		open, forwarded := m.open, m.forwarded
		seconds := float64(Base64Bytes(event.Audio)) / m.bytesPerSecond
		m.open, m.forwarded = open+seconds, forwarded+seconds
		if records := m.recordsLocked(); len(records) > 0 {
			if err := fund(records); err != nil {
				m.open, m.forwarded = open, forwarded
				return errors.Wrap(err, "fund transcription audio")
			}
		}
	case "input_audio_buffer.commit":
		if len(m.commits) >= maxPendingUpdates {
			return errors.Wrap(ErrInvalidUsage, "too many commits are waiting for the provider")
		}
		m.commits = append(m.commits, m.open)
		m.open = 0
	case "session.update", "transcription_session.update":
		m.updates++
		format, detection := event.Session.settings()
		if rate := audioBytesPerSecond(format); rate > 0 {
			m.bytesPerSecond = min(m.bytesPerSecond, rate)
		}
		if string(detection) == "null" {
			m.segmented = false
		}
	}
	return nil
}

// ObserveServer applies one provider event after ledger observed it. Parameters:
// message is the server frame and ledger the session's receipts. Returns: none.
func (m *TranscriptionMeter) ObserveServer(message []byte, ledger *Ledger) {
	var event struct {
		Type    string               `json:"type"`
		ItemID  string               `json:"item_id"`
		Session transcriptionSession `json:"session"`
		Error   struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(message, &event); err != nil {
		// The ledger has already recorded the unreadable event as a usage gap.
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for ; m.seenRecords < len(ledger.Records); m.seenRecords++ {
		m.receipted += ledger.Records[m.seenRecords].Seconds
	}
	switch event.Type {
	case "session.created", "session.updated", "transcription_session.created", "transcription_session.updated":
		m.confirmLocked(event.Session, strings.HasSuffix(event.Type, ".updated"))
	case "input_audio_buffer.committed":
		seconds := m.open
		if len(m.commits) > 0 {
			seconds, m.commits = m.commits[0], m.commits[1:]
		} else {
			m.open = 0
		}
		m.items[event.ItemID] += seconds
	case "input_audio_buffer.cleared":
		if m.immediate {
			m.cleared += m.open
		}
		m.open = 0
	case "conversation.item.input_audio_transcription.completed":
		if _, pending := ledger.pendingTranscriptions[event.ItemID]; !pending {
			delete(m.items, event.ItemID)
		}
	case "conversation.item.input_audio_transcription.failed":
		delete(m.items, event.ItemID)
	case "error":
		// The provider refuses to commit a nearly empty buffer and keeps the audio.
		if event.Error.Code == "input_audio_buffer_commit_empty" && len(m.commits) > 0 {
			m.open += m.commits[0]
			m.commits = m.commits[1:]
		}
	}
}

// confirmLocked applies the session the provider reports. Parameters: session is its
// state and answered whether it answers a client update. Returns: none; the caller
// holds m.mu.
func (m *TranscriptionMeter) confirmLocked(session transcriptionSession, answered bool) {
	if answered && m.updates > 0 {
		m.updates--
	}
	format, detection := session.settings()
	if rate := audioBytesPerSecond(format); rate > 0 {
		if m.updates == 0 {
			m.bytesPerSecond = rate
		} else {
			m.bytesPerSecond = min(m.bytesPerSecond, rate)
		}
	}
	if len(detection) > 0 {
		m.segmented = string(detection) != "null"
	}
}

// uncoveredLocked returns the seconds of audio the provider bills without a receipt so
// far. Parameters: gap reports receipts that cannot be matched to an item. The caller
// holds m.mu.
func (m *TranscriptionMeter) uncoveredLocked(gap bool) float64 {
	seconds := m.cleared
	for _, item := range m.items {
		seconds += item
	}
	for _, commit := range m.commits {
		seconds += commit
	}
	if m.immediate && !m.segmented {
		seconds += m.open
	}
	if gap {
		seconds = max(seconds, m.forwarded-m.receipted)
	}
	return seconds
}

// Records returns the session so far for funding: received receipts plus all audio
// that may still be billed. It takes no parameters; an idle session has no records.
func (m *TranscriptionMeter) Records() []Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recordsLocked()
}

// recordsLocked is Records for a caller that holds m.mu. It takes no parameters.
func (m *TranscriptionMeter) recordsLocked() []Record {
	if seconds := m.receipted + max(m.uncoveredLocked(false), 0); seconds > 0 {
		return []Record{{Duration: true, Seconds: seconds, Estimate: EstimateUnreceiptedAudio}}
	}
	return nil
}

// Finish adds the audio no receipt covers to ledger as one estimated record. A session
// whose receipts are complete is unchanged and stays exact. Parameters: ledger is the
// finished ledger. Returns: none.
func (m *TranscriptionMeter) Finish(ledger *Ledger) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seconds := m.uncoveredLocked(ledger.unkeyedUsageGap || ledger.stopped)
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return
	}
	ledger.Records = append(ledger.Records, Record{Duration: true, Seconds: seconds, Estimate: EstimateUnreceiptedAudio})
}

// settings returns the raw input format and turn detection of a session, preferring
// the nested form. It takes no parameters; an absent member is empty.
func (s transcriptionSession) settings() (format, detection json.RawMessage) {
	format, detection = s.Audio.Input.Format, s.Audio.Input.TurnDetection
	if len(format) == 0 {
		format = s.Format
	}
	if len(detection) == 0 {
		detection = s.TurnDetection
	}
	return format, detection
}

// audioBytesPerSecond returns the data rate of a session's input format. Parameters:
// raw is the format object ({"type":"audio/pcm","rate":24000}) or its earlier name
// ("pcm16", "g711_ulaw", "g711_alaw"). Returns: bytes per second, or zero when the
// format is absent or unknown.
func audioBytesPerSecond(raw json.RawMessage) float64 {
	var name string
	var rate float64
	if err := json.Unmarshal(raw, &name); err != nil {
		var format struct {
			Type string  `json:"type"`
			Rate float64 `json:"rate"`
		}
		if err := json.Unmarshal(raw, &format); err != nil {
			return 0
		}
		name, rate = format.Type, format.Rate
	}
	switch name {
	case "audio/pcm", "pcm16":
		if rate > 0 {
			return 2 * rate
		}
		return pcm16BytesPerSecond
	case "audio/pcmu", "audio/pcma", "g711_ulaw", "g711_alaw":
		return g711BytesPerSecond
	default:
		return 0
	}
}
