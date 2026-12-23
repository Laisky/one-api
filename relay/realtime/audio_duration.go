package realtime

import (
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/one-api/common/helper"
)

const (
	// pcm16BytesPerSecond is one second of 24 kHz mono PCM16, the Realtime default.
	pcm16BytesPerSecond = 48000
	// g711BytesPerSecond is one second of 8 kHz G.711 (audio/pcmu or audio/pcma).
	g711BytesPerSecond = 8000
	// translationFrameBytes is the 200 ms engine frame of a translation session.
	// The provider buffers a shorter remainder and processes it on session.close.
	translationFrameBytes = 9600
	// maxPendingUpdates bounds the session updates a client may send ahead of the
	// provider's answers.
	maxPendingUpdates = 64
)

// Reasons recorded on a duration the gateway measured itself, because the provider
// reported none. They are Record.Estimate values.
const (
	// EstimateTranslatedAudio is the audio of a translation session.
	EstimateTranslatedAudio = "translated_audio_duration"
	// EstimateInterruptedTranslation is a translation session whose provider vanished,
	// charged for at least the time it can have run.
	EstimateInterruptedTranslation = "interrupted_translation_duration"
	// EstimateSourceTranscription is source audio sent while a translation session
	// also transcribed it.
	EstimateSourceTranscription = "source_transcription_duration"
	// EstimateUnreceiptedAudio is transcribed audio without a duration receipt.
	EstimateUnreceiptedAudio = "unreceipted_audio_duration"
)

// DurationBudget funds the work of a session that is billed by audio duration
// before the transport forwards it. Methods are safe for concurrent use.
type DurationBudget interface {
	// EnsureRecords keeps the durable reservation at or above the price of the whole
	// session so far. Parameters: records describe it. Returns: nil when funded, or an
	// error wrapping ErrBudgetExhausted after which every later call also fails.
	EnsureRecords(records []Record) error
	// PricesDuration reports whether model has a positive price per second.
	PricesDuration(model string) bool
}

// Base64Bytes returns the number of bytes encoded holds. Parameters: encoded is
// standard base64 with or without padding. Returns: the decoded length; characters a
// decoder would skip count as data, so the result is never too low.
func Base64Bytes(encoded string) int64 {
	return int64(len(strings.TrimRight(encoded, "="))) * 3 / 4
}

// TranslationMeter measures the audio of one translation session. The provider bills
// the session by audio duration but reports none and does not document whether source
// or translated audio counts, so the longer of the two is charged. Source
// transcription is a second model billed for the same source audio. All methods are
// safe for concurrent use.
type TranslationMeter struct {
	mu            sync.Mutex
	inputBytes    int64
	outputSeconds float64
	// lostSeconds is the running time of a session whose provider vanished, else zero.
	lostSeconds float64
	// transcriber is the source transcriber in effect, empty when it is off.
	transcriber string
	transcribed map[string]int64
	// updates are the forwarded session updates the provider has not answered yet.
	updates []translationUpdate
}

// translationUpdate is one unanswered session update and the source audio that
// followed it, whose transcriber is known once the provider answers.
type translationUpdate struct {
	id    string
	names bool
	model string
	bytes int64
}

// NewTranslationMeter returns a meter for one session. It takes no parameters.
func NewTranslationMeter() *TranslationMeter {
	return &TranslationMeter{transcribed: make(map[string]int64)}
}

// AddInput funds and counts source audio that is about to be forwarded. Parameters:
// bytes is the decoded 24 kHz mono PCM16 length and fund reserves quota for the whole
// session including it. Returns: fund's error, after which the audio is not counted and
// must not be forwarded.
func (m *TranslationMeter) AddInput(bytes int64, fund func([]Record) error) error {
	if bytes <= 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	total, target := &m.inputBytes, (*int64)(nil)
	if last := len(m.updates) - 1; last >= 0 {
		target = &m.updates[last].bytes
	}
	*total = helper.SaturatingAdd(*total, bytes)
	if target != nil {
		*target = helper.SaturatingAdd(*target, bytes)
	} else {
		m.transcribeLocked(m.transcriber, bytes)
	}
	err := fund(m.recordsLocked())
	if err == nil {
		return nil
	}
	*total -= bytes
	if target != nil {
		*target -= bytes
	} else if m.transcriber != "" {
		m.transcribed[m.transcriber] -= bytes
	}
	return errors.Wrap(err, "fund source audio")
}

// AddOutput counts translated audio received from the provider. Parameters: bytes is
// the decoded PCM16 length, channels and sampleRate its format; zero selects the
// documented defaults of one channel and 24 kHz. Returns: none.
func (m *TranslationMeter) AddOutput(bytes, channels, sampleRate int64) {
	if bytes <= 0 {
		return
	}
	if channels <= 0 {
		channels = 1
	}
	if sampleRate <= 0 {
		sampleRate = pcm16BytesPerSecond / 2
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outputSeconds += float64(bytes) / (2 * float64(channels) * float64(sampleRate))
}

// Lose notes that the provider vanished without ending the session. What it translated
// after its last sign of life is unknown, so that time counts as translated audio, and
// the session is charged for at least the time it can have run. A session that never sent
// audio stays free, because the provider had nothing to translate. Parameters: ran is the
// time since the session was opened and missed the time without a sign of life. Returns:
// none.
func (m *TranslationMeter) Lose(ran, missed time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inputBytes > 0 {
		m.outputSeconds += max(missed.Seconds(), 0)
		m.lostSeconds = ran.Seconds()
	}
}

// Update notes a session update that is about to be forwarded. Parameters: id is its
// event id, names reports whether it sets the source transcriber and model is that
// transcriber, empty to turn it off. Returns: false when too many updates are
// unanswered; the update must then not be forwarded.
func (m *TranslationMeter) Update(id string, names bool, model string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.updates) >= maxPendingUpdates {
		return false
	}
	m.updates = append(m.updates, translationUpdate{id: id, names: names, model: model})
	return true
}

// Confirm applies the session state the provider reports. Parameters: answers reports
// whether it answers the oldest client update rather than announcing the new session,
// known whether it names the source transcriber and model that transcriber, empty when
// off. Returns: none.
func (m *TranslationMeter) Confirm(answers, known bool, model string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !answers || len(m.updates) == 0 {
		if known {
			m.transcriber = model
		}
		return
	}
	update := m.updates[0]
	m.updates = m.updates[1:]
	switch {
	case known && (model == "" || !update.names || update.model == ""):
		m.transcriber = model
	case update.names:
		// The provider may report another name for the requested model, such as a dated
		// snapshot; the requested one is the name whose price was checked.
		m.transcriber = update.model
	}
	m.transcribeLocked(m.transcriber, update.bytes)
}

// Reject notes that the provider refused an update, which leaves the transcriber
// unchanged. Parameters: id is the refused event id; an unknown id is ignored, because
// errors also answer other events. Returns: none.
func (m *TranslationMeter) Reject(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == "" || len(m.updates) == 0 || m.updates[0].id != id {
		return
	}
	m.transcribeLocked(m.transcriber, m.updates[0].bytes)
	m.updates = m.updates[1:]
}

// transcribeLocked adds source audio to a transcriber's total. Parameters: model is
// the transcriber, empty when none, and bytes the audio. Returns: none; the caller
// holds m.mu.
func (m *TranslationMeter) transcribeLocked(model string, bytes int64) {
	if model != "" && bytes > 0 {
		m.transcribed[model] = helper.SaturatingAdd(m.transcribed[model], bytes)
	}
}

// Records returns the measured session so far as estimated duration records, the
// session model first. An unanswered update counts as applied, except that turning
// transcription off does not count until the provider confirms it. It takes no
// parameters; a session without audio has no records.
func (m *TranslationMeter) Records() []Record {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recordsLocked()
}

// recordsLocked is Records for a caller that holds m.mu. It takes no parameters.
func (m *TranslationMeter) recordsLocked() []Record {
	var records []Record
	if seconds := max(translationSeconds(m.inputBytes), m.outputSeconds, m.lostSeconds); seconds > 0 {
		estimate := EstimateTranslatedAudio
		if m.lostSeconds > 0 {
			estimate = EstimateInterruptedTranslation
		}
		records = append(records, Record{Duration: true, Seconds: seconds, Estimate: estimate})
	}
	totals, transcriber := maps.Clone(m.transcribed), m.transcriber
	for _, update := range m.updates {
		if update.model != "" {
			transcriber = update.model
		}
		if transcriber != "" && update.bytes > 0 {
			totals[transcriber] = helper.SaturatingAdd(totals[transcriber], update.bytes)
		}
	}
	for _, model := range slices.Sorted(maps.Keys(totals)) {
		if totals[model] <= 0 {
			continue
		}
		records = append(records, Record{Model: model, Duration: true, Seconds: translationSeconds(totals[model]), Estimate: EstimateSourceTranscription})
	}
	return records
}

// translationSeconds converts source audio to billed seconds. Parameters: bytes is the
// PCM16 length. Returns: seconds, with a started 200 ms engine frame counted in full.
func translationSeconds(bytes int64) float64 {
	return math.Ceil(float64(bytes)/translationFrameBytes) * translationFrameBytes / pcm16BytesPerSecond
}
