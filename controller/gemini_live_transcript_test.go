package controller

import (
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// liveTranscript returns the frames that gemini-3.5-transcribe-live sent on Vertex AI for one
// sentence on 2026-12-22, which contain no turnComplete. Parameters: audio and text are the
// counts of the receipt. Returns: the frames from the first sign of speech.
func liveTranscript(audio, text int) [][]byte {
	return [][]byte{
		[]byte(`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.280s"}}`),
		[]byte(`{"serverContent":{"interimInputTranscription":{"text":"Stop, please."}}}`),
		fmt.Appendf(nil, `{"serverContent":{"inputTranscription":{"text":"Stop, please. What is two plus two?"}},"usageMetadata":{"promptTokenCount":%d,"candidatesTokenCount":%d,"totalTokenCount":%d,`+
			`"promptTokensDetails":[{"modality":"AUDIO","tokenCount":%d}],"candidatesTokensDetails":[{"modality":"TEXT","tokenCount":%d}]}}`, audio, text, audio+text, audio, text),
		[]byte(`{"serverContent":{"generationComplete":true}}`),
		[]byte(`{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"3s"}}`),
	}
}

// TestGeminiLiveTranscriptBalance settles sessions of a model that only transcribes. Speech
// costs 1.75 and text 10.5 quota per token at 25 tokens of audio per second. Every receipt
// counts the audio since the last one. What none counts is charged as audio and, where the
// provider heard speech or the end is unknown, as if every token of it became text.
func TestGeminiLiveTranscriptBalance(t *testing.T) {
	const setup = `{"setup":{"inputAudioTranscription":{}}}`
	const speech, text, silence = 1.75, 10.5, 128
	say := func(seconds, words int) liveAvatarStep {
		return liveAvatarStep{input: liveAudioInput(seconds), frames: liveTranscript(25*seconds, words)}
	}
	started := liveTranscript(0, 0)[:2]
	broken := []byte(`{"serverContent":{"inputTranscription":{"text":"Stop."}},"usageMetadata":{"promptTokenCount":-1}}`)
	for name, tc := range map[string]struct {
		steps            []liveAvatarStep
		setup            string
		lost             bool
		receipts, bound  float64
		wholeReservation bool
	}{
		"two sentences":       {steps: []liveAvatarStep{say(3, 10), say(5, 10)}, receipts: 200*speech + 20*text},
		"same counts twice":   {steps: []liveAvatarStep{say(3, 10), say(3, 10)}, receipts: 150*speech + 20*text},
		"lost after the bill": {steps: []liveAvatarStep{say(3, 10)}, lost: true, receipts: 75*speech + 10*text},
		"silence at the end":  {steps: []liveAvatarStep{say(3, 10), {input: liveAudioInput(4)}}, receipts: 75*speech + 10*text, bound: 100 * (speech + text)},
		"long silence":        {steps: []liveAvatarStep{say(3, 10), {input: liveAudioInput(20)}}, receipts: 75*speech + 10*text, bound: 500*speech + silence*text},
		"only silence":        {steps: []liveAvatarStep{{input: liveAudioInput(20)}}, bound: 500*speech + silence*text},
		"lost in silence":     {steps: []liveAvatarStep{say(3, 10), {input: liveAudioInput(20)}}, lost: true, receipts: 75*speech + 10*text, bound: 500 * (speech + text)},
		"cut in a sentence":   {steps: []liveAvatarStep{say(3, 10), {input: liveAudioInput(20), frames: started}}, receipts: 75*speech + 10*text, bound: 500 * (speech + text)},
		// The caller sends a recording at once and leaves after its first sentence.
		"recording": {steps: []liveAvatarStep{{input: liveAudioInput(20)}, {frames: liveTranscript(75, 10)}}, receipts: 75*speech + 10*text, bound: 425*speech + silence*text},
		"instructions": {setup: `{"setup":{"inputAudioTranscription":{},"systemInstruction":{"parts":[{"text":"Names: Ada."}]}}}`,
			steps: []liveAvatarStep{{input: liveAudioInput(20)}}, bound: 500*speech + silence*text + float64(len(`{"parts":[{"text":"Names: Ada."}]}`))*speech},
		// A receipt that cannot be read leaves nothing to rely on.
		"broken receipt": {steps: []liveAvatarStep{say(3, 10), {input: liveAudioInput(1), frames: [][]byte{broken}}}, receipts: 75*speech + 10*text, wholeReservation: true},
	} {
		for host, vertex := range map[string]bool{"developer": false, "vertex": true} {
			t.Run(name+"/"+host, func(t *testing.T) {
				options := liveBudgetOptions{Group: 1, NoEntry: true, Vertex: vertex, Model: "gemini-3.5-transcribe-live"}
				outcome := playLiveSession(t, options, !tc.lost, cmp.Or(tc.setup, setup), tc.steps...)
				metadata := outcome.row.Metadata
				if tc.wholeReservation {
					require.EqualValues(t, slices.Max(outcome.held), outcome.charge)
					require.Equal(t, false, metadata["realtime_billing_complete"])
					require.NotContains(t, metadata, "billing_estimate_reason")
					return
				}
				require.InDelta(t, tc.receipts+tc.bound, float64(outcome.charge), 1)
				require.GreaterOrEqual(t, float64(outcome.charge), tc.receipts+tc.bound)
				require.Equal(t, tc.bound == 0, metadata["realtime_billing_complete"])
				if tc.bound == 0 {
					require.NotContains(t, metadata, "billing_estimate_reason")
				} else {
					require.Equal(t, realtime.ReasonTrailingAudio, metadata["billing_estimate_reason"])
				}
			})
		}
	}
}

// TestGeminiLiveTranscriptFunding sends 15 minutes of audio at once. All of it and the text that
// it can become are reserved before the provider reads it, and the first receipt does not
// release the rest.
func TestGeminiLiveTranscriptFunding(t *testing.T) {
	steps := []liveAvatarStep{}
	for range 15 {
		steps = append(steps, liveAvatarStep{input: liveAudioInput(60)})
	}
	steps = append(steps, liveAvatarStep{frames: liveTranscript(75, 10)}, liveAvatarStep{input: liveAudioInput(1)})
	options := liveBudgetOptions{Group: 1, NoEntry: true, Vertex: true, Model: "gemini-3.5-transcribe-live"}
	outcome := playLiveSession(t, options, false, `{"setup":{"inputAudioTranscription":{}}}`, steps...)
	const all = 22_500 * (1.75 + 10.5)
	require.GreaterOrEqual(t, float64(outcome.held[14]), all)
	require.GreaterOrEqual(t, float64(outcome.held[15]), all)
	require.InDelta(t, 75*1.75+10*10.5+(22_500-75+25)*(1.75+10.5), float64(outcome.charge), 2)
}
