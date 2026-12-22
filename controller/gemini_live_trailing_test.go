package controller

import (
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

const (
	// liveVoiceQuota is the receipt of liveVoiceTurn: 70 audio and 16 text input tokens at
	// 1.5 and 0.375 quota, 60 text and thinking tokens at 2.25 and 44 audio tokens at 6.
	liveVoiceQuota = 105 + 6 + 135 + 264
	// liveVoiceContext is what the next turn reads again: the 190 tokens of that receipt, at
	// most as audio.
	liveVoiceContext = 190 * 1.5
	// liveSilenceQuota is six seconds of microphone audio: 193 tokens, because the length of
	// base64 data only bounds that of the audio, at 1.5 quota.
	liveSilenceQuota = 193 * 1.5
	// liveUnseenQuota is the first output of a turn that nobody saw: 128 tokens at 6 quota.
	liveUnseenQuota = 128 * 6
	// liveInitialQuota is what every session of these models reserves at its start.
	liveInitialQuota = 22_500
)

// liveVoiceSetup starts a plain voice session.
const liveVoiceSetup = `{"setup":{"model":"` + liveBudgetModel + `"}}`

// Frames that Google sends beside the output of a turn, as captured on Vertex.
var (
	liveSpeechStart = []byte(`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"20.320s"}}`)
	liveSpeechEnd   = []byte(`{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"23.160s"}}`)
	liveSpeechText  = []byte(`{"serverContent":{"inputTranscription":{"text":"What is 2 + 2?"}}}`)
	liveAnnounced   = []byte(`{"serverContent":{}}`)
	liveInterrupted = []byte(`{"serverContent":{"interrupted":true}}`)
	liveVoiceBill   = []byte(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":86,"responseTokenCount":56,"thoughtsTokenCount":48,"totalTokenCount":190,` +
		`"promptTokensDetails":[{"modality":"AUDIO","tokenCount":70},{"modality":"TEXT","tokenCount":16}],"responseTokensDetails":[{"modality":"TEXT","tokenCount":12},{"modality":"AUDIO","tokenCount":44}]}}`)
)

// liveVoiceTurn returns the frames of one spoken question and its answer. Parameters: vad
// adds the voice activity signals, which not every endpoint sends.
func liveVoiceTurn(vad bool) (frames [][]byte) {
	if vad {
		frames = append(frames, liveSpeechStart, liveSpeechText, liveSpeechEnd, liveAnnounced)
	}
	return append(frames, liveSays, []byte(`{"serverContent":{"generationComplete":true}}`), liveVoiceBill)
}

// requireTrailingAudio checks a session that only left microphone audio open. Parameters:
// outcome is the session's, known the quota of its receipts and bound that of the rest.
// Returns: none.
func requireTrailingAudio(t *testing.T, outcome liveAvatarOutcome, known, bound float64) {
	t.Helper()
	require.EqualValues(t, math.Ceil(known)+math.Ceil(bound), outcome.charge)
	require.Equal(t, realtime.ReasonTrailingAudio, outcome.row.Metadata["billing_estimate_reason"])
	require.Equal(t, true, outcome.row.Metadata["billing_estimated"])
	require.Equal(t, false, outcome.row.Metadata["realtime_billing_complete"])
	require.EqualValues(t, math.Ceil(known), outcome.row.Metadata["realtime_observed_quota"])
}

// TestGeminiLiveTrailingAudio ends voice sessions after six seconds of silence. They cost
// their receipts and the first moment of one turn that could have begun to answer the
// audio, instead of the whole initial reservation.
func TestGeminiLiveTrailingAudio(t *testing.T) {
	silence := liveAvatarStep{input: liveAudioInput(6)}
	const bound = liveSilenceQuota + liveVoiceContext + liveUnseenQuota
	for name, tc := range map[string]struct {
		developer    bool
		steps        []liveAvatarStep
		setup        string
		known, bound float64
	}{
		"one_question": {steps: []liveAvatarStep{{input: liveAudioInput(3), frames: liveVoiceTurn(true)}, silence}, known: liveVoiceQuota, bound: bound},
		// The Developer API may not say when it hears speech.
		"without_voice_activity": {developer: true, steps: []liveAvatarStep{{input: liveAudioInput(3), frames: liveVoiceTurn(false)}, silence}, known: liveVoiceQuota, bound: bound},
		// The speech that interrupts a turn is answered by the next one.
		"after_a_barge_in": {steps: []liveAvatarStep{{input: liveTextInput("Count."), frames: [][]byte{liveAnnounced, liveSays}},
			{input: liveAudioInput(1), frames: slices.Concat([][]byte{liveSpeechStart, liveInterrupted, liveVoiceBill, liveSpeechText, liveSpeechEnd}, liveVoiceTurn(false))}, silence},
			known: 2 * liveVoiceQuota, bound: bound},
		// Audio that arrives while the model speaks is not covered by the receipt of that turn.
		"microphone_open_during_the_answer": {steps: []liveAvatarStep{{input: liveTextInput("Count."), frames: [][]byte{liveSays}},
			{input: liveAudioInput(6), frames: [][]byte{liveVoiceBill}}}, known: liveVoiceQuota, bound: bound},
		// The caller limits a whole answer to 50 tokens.
		"short_answers": {setup: `{"setup":{"generationConfig":{"maxOutputTokens":50}}}`,
			steps: []liveAvatarStep{{input: liveAudioInput(3), frames: liveVoiceTurn(true)}, silence}, known: liveVoiceQuota, bound: bound - 78*6},
		// Fast thinking is what the model does without the setting; deeper thinking can hide a
		// whole answer of 3,000 tokens.
		"extended_thinking": {developer: true, setup: `{"setup":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}}`,
			steps: []liveAvatarStep{{input: liveAudioInput(3), frames: liveVoiceTurn(true)}, silence}, known: liveVoiceQuota, bound: bound + 2872*6},
	} {
		t.Run(name, func(t *testing.T) {
			options := liveBudgetOptions{Group: 1, Vertex: !tc.developer, NoEntry: true}
			setup := tc.setup
			if setup == "" {
				setup = liveVoiceSetup
			}
			if name == "extended_thinking" {
				options.Model = "gemini-3.8-live-extended-thinking"
			}
			outcome := playLiveSession(t, options, true, setup, tc.steps...)
			requireTrailingAudio(t, outcome, tc.known, tc.bound)
		})
	}

	// Two receipts of 30,000 quota exceed the initial reservation, and the bound is added
	// to them as well: 20,000 tokens of context, the audio and the first output.
	long := liveAvatarStep{input: liveAudioInput(1), frames: [][]byte{liveReceiptFrame(8000, 0, 0, 12000, 0, 0)}}
	vertex := liveBudgetOptions{Group: 1, Vertex: true, NoEntry: true}
	quiet := playLiveSession(t, vertex, true, liveVoiceSetup, long, long, silence)
	requireTrailingAudio(t, quiet, 60_000, 30_000+liveSilenceQuota+liveUnseenQuota)

	// Speech that Google heard and nothing answered never costs less than silence.
	spoken := playLiveSession(t, vertex, true, liveVoiceSetup, long, long, liveAvatarStep{input: silence.input, frames: [][]byte{liveSpeechStart}})
	require.Equal(t, quiet.charge, spoken.charge)
	require.NotContains(t, spoken.row.Metadata, "billing_estimate_reason")

	// A free group pays nothing, and nothing is called an estimate.
	free := playLiveSession(t, liveBudgetOptions{Vertex: true, NoEntry: true}, true, liveVoiceSetup, liveAvatarStep{input: liveAudioInput(3), frames: liveVoiceTurn(true)}, silence)
	require.Zero(t, free.charge)
	require.NotContains(t, free.row.Metadata, "billing_estimate_reason")
}

// TestGeminiLiveTrailingAudioOfAnAvatar adds one second of video to the turn that could have
// begun, and none for the idle video.
func TestGeminiLiveTrailingAudioOfAnAvatar(t *testing.T) {
	capture := readLiveAvatarCapture(t)
	outcome := playBesideIdleVideo(t, liveAvatarStep{}, liveAvatarStep{input: liveTextInput("Say yes."), frames: capture.answer()},
		liveAvatarStep{input: liveAudioInput(6)})
	// The next turn reads the 275 input and 58 output tokens again, but not the video.
	requireTrailingAudio(t, outcome, liveAvatarTurnQuota, liveSilenceQuota+(275+58)*1.5+liveUnseenQuota+6192/2)
}

// TestGeminiLiveOpenWorkKeepsItsReservation leaves something besides silence open after a
// paid turn. A turn can then have begun or be owed, so the initial reservation is kept.
func TestGeminiLiveOpenWorkKeepsItsReservation(t *testing.T) {
	const function = `{"setup":{"model":"` + liveBudgetModel + `","tools":[{"functionDeclarations":[{"name":"lookup"}]}]}}`
	question := liveAvatarStep{input: liveAudioInput(3), frames: liveVoiceTurn(true)}
	silence := liveAvatarStep{input: liveAudioInput(6)}
	hears := func(frames ...[]byte) liveAvatarStep { return liveAvatarStep{input: liveAudioInput(6), frames: frames} }
	call := []byte(`{"toolCall":{"functionCalls":[{"id":"call-1","name":"lookup","args":{}}]}}`)
	for name, tc := range map[string]struct {
		setup string
		lost  bool
		steps []liveAvatarStep
	}{
		"speech_detected":            {steps: []liveAvatarStep{question, hears(liveSpeechStart)}},
		"speech_ended":               {steps: []liveAvatarStep{question, hears(liveSpeechStart, liveSpeechEnd)}},
		"speech_transcribed":         {steps: []liveAvatarStep{question, hears(liveSpeechText)}},
		"speech_partly_transcribed":  {steps: []liveAvatarStep{question, hears([]byte(`{"serverContent":{"interimInputTranscription":{"text":"What"}}}`))}},
		"allowlisted_signal":         {steps: []liveAvatarStep{question, hears([]byte(`{"voiceActivityDetectionSignal":{"vadSignalType":"VAD_SIGNAL_TYPE_SOS"}}`))}},
		"turn_announced":             {steps: []liveAvatarStep{question, hears(liveAnnounced)}},
		"turn_begun":                 {steps: []liveAvatarStep{question, hears(liveAnnounced, liveSays)}},
		"background_work_announced":  {steps: []liveAvatarStep{question, hears([]byte(`{"interactionStatus":"IN_PROGRESS"}`))}},
		"interrupted_and_unanswered": {steps: []liveAvatarStep{{input: liveTextInput("Count."), frames: [][]byte{liveSays}}, hears(liveSpeechStart, liveInterrupted, liveVoiceBill)}},
		"interrupted_unannounced":    {steps: []liveAvatarStep{{input: liveTextInput("Count."), frames: [][]byte{liveSays}}, hears(liveInterrupted, liveVoiceBill)}},
		"text":                       {steps: []liveAvatarStep{question, silence, {input: `{"clientContent":{"turns":[{"role":"user","parts":[{"text":"note"}]}]}}`}}},
		"picture":                    {steps: []liveAvatarStep{question, silence, {input: liveVideoFrameInput(64, 64)}}},
		"end_of_the_microphone":      {steps: []liveAvatarStep{question, silence, {input: `{"realtimeInput":{"audioStreamEnd":true}}`}}},
		"function_result": {setup: function, steps: []liveAvatarStep{
			{input: liveAudioInput(3), frames: [][]byte{call, liveVoiceBill}}, {input: liveToolResponse(`"response":{"scheduling":"SILENT"}`)}, silence}},
		"earlier_turn_without_receipt": {steps: []liveAvatarStep{{input: liveTextInput("Count."), frames: [][]byte{liveSays, []byte(`{"serverContent":{"turnComplete":true}}`)}}, question, silence}},
		"provider_lost":                {lost: true, steps: []liveAvatarStep{question, silence}},
		"no_receipt_at_all":            {steps: []liveAvatarStep{silence}},
	} {
		t.Run(name, func(t *testing.T) {
			setup := tc.setup
			if setup == "" {
				setup = liveVoiceSetup
			}
			outcome := playLiveSession(t, liveBudgetOptions{Group: 1, Vertex: true, NoEntry: true}, !tc.lost, setup, tc.steps...)
			require.EqualValues(t, liveInitialQuota, outcome.charge)
			require.Equal(t, false, outcome.row.Metadata["realtime_billing_complete"])
			require.NotContains(t, outcome.row.Metadata, "billing_estimate_reason")
		})
	}
}
