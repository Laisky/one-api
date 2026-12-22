package gemini

import (
	"encoding/json"
	"math"
	"mime"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/realtime"
)

// A session that only transcribes has no turns. Each final transcript carries a receipt of the
// audio since the previous one, silence included, and nothing is read again: on 2026-12-22
// gemini-3.5-transcribe-live reported 93 tokens for the first 3.72 seconds of a Vertex session
// and 127 for the next 5.08. What a receipt has not counted yet is therefore known at any time.
const liveTranscriptTokensPerSecond = 25

// liveSpeech is the balance of a session that only transcribes.
type liveSpeech struct {
	// sent is the forwarded audio in tokens and counted the part of it that receipts contain.
	sent    float64
	counted int64
	// written is the text since the last receipt in bytes, and heard means that the provider
	// detected speech since then.
	written int64
	heard   bool
	// text is input other than audio since the last receipt, and setup are the instructions,
	// which a receipt may count again.
	text, setup int64
}

// transcribe tells the tracker that the session only transcribes. Parameters: setup is the
// validated setup frame. Returns: none. Call it before the first client frame.
func (s *liveSpend) transcribe(setup []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.speech = &liveSpeech{}
	var frame struct {
		Setup map[string]json.RawMessage `json:"setup"`
	}
	if json.Unmarshal(setup, &frame) != nil {
		s.speech.setup = s.carried
		return
	}
	for name, value := range frame.Setup {
		// The settings that every session has are no instructions: receipts of sessions with
		// nothing else count audio only.
		if name != "model" && name != "generationConfig" && name != "sessionResumption" && string(value) != "{}" {
			s.speech.setup += int64(len(value))
		}
	}
}

// admitSpeech is admit for a session that only transcribes. Parameters: data is the frame and
// input its estimate. Returns: nil when funded; a refused frame leaves the balance unchanged.
func (s *liveSpend) admitSpeech(data []byte, input realtime.Estimate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exhausted {
		return errors.WithStack(realtime.ErrBudgetExhausted)
	}
	next := *s.speech
	if tokens, ok := liveAudioTokens(data); ok {
		next.sent += tokens
	} else {
		next.sent += float64(input.Audio)
	}
	next.text += input.InputTokens() - input.Audio
	if err := s.gate.Ensure(next.open(true)); err != nil {
		s.exhausted = true
		return errors.Wrap(err, "fund Live audio")
	}
	*s.speech = next
	return nil
}

// recordSpeech is record for a session that only transcribes. Parameters: written is the text
// of a provider frame in bytes and receipts are the records of the frame. Returns: nil while
// the session is funded.
func (s *liveSpend) recordSpeech(written int64, receipts []realtime.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.speech.written += written
	for _, receipt := range receipts {
		s.gate.Commit(receipt)
		s.speech.counted += receipt.Tokens.Audio
		s.speech.written, s.speech.text, s.speech.heard = 0, 0, false
	}
	if s.exhausted {
		return errors.WithStack(realtime.ErrBudgetExhausted)
	}
	if err := s.gate.Ensure(s.speech.open(true)); err != nil {
		s.exhausted = true
		return errors.Wrap(err, "fund Live transcription")
	}
	return nil
}

// untranscribed decides how a session that only transcribes is settled when its receipts have
// no gap: at what they do not count yet. Parameters: end describes the connection's end.
// Returns: true when there is such audio or text. Speech may be hidden by a connection that
// was lost, and a proved end shows that there was none.
func (s *liveSpend) untranscribed(end liveSessionEnd) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.speech.heard = s.speech.heard || !end.orderly && !end.proved
	s.trail.only = !s.speech.open(false).IsZero()
	return s.trail.only
}

// finishSpeech is finish for a session that only transcribes. The caller holds s.mu.
// Parameters: none. Returns: none.
func (s *liveSpend) finishSpeech() {
	if gate, ok := s.gate.(realtime.TrailingAudioGate); ok && s.trail.only {
		gate.FinishTrailingAudio(s.speech.open(false))
		return
	}
	s.gate.Finish(s.speech.open(true))
}

// open bounds the work that no receipt counts. Parameters: worst assumes speech in all of the
// audio. Returns: the estimate. Speech never has more tokens of text than of audio, of which
// there are 25 for each second. Audio in which the provider heard none costs the first words
// of a transcript at most.
func (l *liveSpeech) open(worst bool) realtime.Estimate {
	audio := max(int64(math.Ceil(min(l.sent, liveMaxContext)-1e-6))-l.counted, 0)
	if audio == 0 && l.written == 0 && l.text == 0 {
		return realtime.Estimate{}
	}
	written := audio
	if !worst && !l.heard {
		written = min(written, liveTrailingOutputTokens)
	}
	return realtime.Estimate{Audio: audio, Text: l.text, Context: l.setup, OutputText: max(written, l.written)}
}

// notice reads whether the provider heard speech. Parameters: activity is its voiceActivity
// and text tells whether the frame has a transcript. Returns: none. The end of an activity
// follows the receipt of its speech and announces nothing.
func (l *liveSpeech) notice(activity json.RawMessage, text bool) {
	var voice struct {
		Type string `json:"type"`
	}
	started := activity != nil && (json.Unmarshal(activity, &voice) != nil || voice.Type != "ACTIVITY_END")
	l.heard = l.heard || started || text
}

// liveAudioTokens returns the exact tokens of the PCM audio in a realtimeInput frame, which
// the estimate of a single frame rounds up. Parameters: data is a validated client frame.
// Returns: false when the frame has other media or cannot be read.
func liveAudioTokens(data []byte) (float64, bool) {
	var frame struct {
		Input *struct {
			Audio  *liveBlob  `json:"audio"`
			Video  *liveBlob  `json:"video"`
			Chunks []liveBlob `json:"mediaChunks"`
		} `json:"realtimeInput"`
	}
	if json.Unmarshal(data, &frame) != nil || frame.Input == nil || frame.Input.Video != nil {
		return 0, false
	}
	blobs := frame.Input.Chunks
	if frame.Input.Audio != nil {
		blobs = append(blobs, *frame.Input.Audio)
	}
	seconds := 0.0
	for _, blob := range blobs {
		kind, params, err := mime.ParseMediaType(blob.mime())
		if err != nil || kind != "audio/pcm" {
			return 0, false
		}
		rate := int64(liveDefaultInputSampleRate)
		if value, ok := params["rate"]; ok {
			if rate, err = strconv.ParseInt(value, 10, 64); err != nil || rate <= 0 {
				return 0, false
			}
		}
		size := len(strings.TrimRight(blob.Data, "=")) * 3 / 4
		seconds += float64(size) / float64(2*rate)
	}
	return seconds * liveTranscriptTokensPerSecond, true
}
