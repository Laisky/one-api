package controller

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

const (
	// liveAvatarSetup asks for an avatar with the bitrate that Google chooses.
	liveAvatarSetup = `{"setup":{"model":"` + liveBudgetModel + `","generationConfig":{"responseModalities":["VIDEO"]},"avatarConfig":{"avatarName":"Kira"}}}`
	// liveAvatarTurnQuota is the receipt of the captured turn: 26 text and 249 audio input
	// tokens at 0.375 and 1.5 quota, 2+29 text output tokens at 2.25, 27 audio tokens at 6
	// and 10,320 video tokens, which are 1.67 seconds, at 0.5.
	liveAvatarTurnQuota = 9.75 + 373.5 + 69.75 + 162 + 5160
	// liveAvatarSecondQuota is one second of the avatar: 6,192 video tokens at 0.5 quota
	// and at most 32 audio tokens at 6.
	liveAvatarSecondQuota = 6192/2 + 32*6
)

// liveAvatarCapture holds the frames of one real turn of a Vertex avatar session, whose
// media bytes are fake: the video before the request, from the request to the first sign of
// the turn, the turn without its receipt, the receipt and the video after it.
type liveAvatarCapture struct {
	idle, thinking, turn [][]byte
	receipt              []byte
	after                [][]byte
}

// readLiveAvatarCapture loads the captured frames. Parameters: t fails on a bad fixture.
// Returns: the frames.
func readLiveAvatarCapture(t *testing.T) (capture liveAvatarCapture) {
	t.Helper()
	data, err := os.ReadFile("../relay/adaptor/gemini/testdata/live_avatar_turn.jsonl")
	require.NoError(t, err)
	stage := &capture.idle
	for line := range bytes.Lines(data) {
		var step struct {
			Sent  string          `json:"sent"`
			Frame json.RawMessage `json:"m"`
		}
		require.NoError(t, json.Unmarshal(line, &step))
		switch {
		case step.Sent != "":
			stage = &capture.thinking
			continue
		case bytes.Equal(step.Frame, []byte(`{"serverContent":{}}`)):
			stage = &capture.turn
		case bytes.Contains(step.Frame, []byte(`"usageMetadata"`)):
			capture.receipt, stage = step.Frame, &capture.after
			continue
		}
		*stage = append(*stage, step.Frame)
	}
	require.NotEmpty(t, capture.idle)
	require.NotEmpty(t, capture.thinking)
	require.NotEmpty(t, capture.turn)
	require.NotEmpty(t, capture.after)
	return capture
}

// quiet returns idle video. Parameters: seconds is its approximate length. Returns: the
// frames, about 47 a second.
func (c liveAvatarCapture) quiet(seconds int) (frames [][]byte) {
	for len(frames) < 47*seconds {
		frames = append(frames, c.after...)
	}
	return frames[:47*seconds]
}

// liveAvatarStep is one step of a scripted avatar session: frames of the provider, which
// the caller reads, or one frame of the caller, which the provider reads.
type liveAvatarStep struct {
	frames [][]byte
	input  string
}

// liveAvatarOutcome is the settled outcome of a scripted avatar session. held is the quota
// that was reserved when the provider read each frame of the caller.
type liveAvatarOutcome struct {
	charge int64
	held   []int64
	row    model.Log
}

// playLiveAvatar plays one Vertex session, after which the caller leaves. Parameters: t
// owns the sockets, setup is the caller's first frame and steps is the script. Returns: the
// settled outcome.
func playLiveAvatar(t *testing.T, setup string, steps ...liveAvatarStep) liveAvatarOutcome {
	t.Helper()
	return playLiveSession(t, liveBudgetOptions{Group: 1, Vertex: true, NoEntry: true}, true, setup, steps...)
}

// playLiveSession is playLiveAvatar for any channel. Parameters: options describe the
// channel, proves means that the provider answers the gateway's last ping instead of
// vanishing at it, and the others are those of playLiveAvatar. Returns: the outcome.
func playLiveSession(t *testing.T, options liveBudgetOptions, proves bool, setup string, steps ...liveAvatarStep) liveAvatarOutcome {
	t.Helper()
	const balance = int64(100_000_000)
	options.UserQuota, options.TokenQuota = balance, balance
	recorder := newLiveRecorder(balance, balance, nil)
	arrived := make(chan struct{})
	env := newLiveBudgetEnv(t, options, func(conn *websocket.Conn) error {
		// The gateway's last ping follows everything that the caller sent. The provider then
		// goes away, so that the test does not wait for late receipts.
		conn.SetPingHandler(func(data string) error {
			last := data == "session.close"
			if last {
				time.AfterFunc(20*time.Millisecond, func() { _ = conn.Close() })
			}
			if last && !proves {
				return nil
			}
			return errors.WithStack(conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second)))
		})
		reader := make(chan error, 1)
		go func() {
			for {
				if err := recorder.record(conn); err != nil {
					reader <- err
					return
				}
				arrived <- struct{}{}
			}
		}()
		for _, step := range steps {
			if step.input != "" {
				<-arrived
			}
			for _, frame := range step.frames {
				if err := conn.WriteMessage(websocket.TextMessage, frame); err != nil {
					return errors.Wrap(err, "send a frame of the avatar")
				}
			}
		}
		<-reader
		return nil
	})
	conn := env.connectSetup(setup)
	for _, step := range steps {
		if step.input != "" {
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(step.input)))
		}
		for _, frame := range step.frames {
			_, got, err := conn.ReadMessage()
			require.NoError(t, err, "the session is not cut")
			require.Equal(t, string(frame), string(got), "every frame reaches the caller")
		}
	}
	require.NoError(t, conn.Close())
	env.finish()
	outcome := liveAvatarOutcome{}
	frames, errs := recorder.snapshot()
	require.Empty(t, errs)
	for _, frame := range frames {
		outcome.held = append(outcome.held, frame.UserDebit)
	}
	user, token := env.balances()
	require.Equal(t, user, token)
	outcome.charge = balance - user
	for _, rows := range env.consumeLogs() {
		require.Len(t, rows, 1, "a session settles once")
		outcome.row = rows[0]
	}
	require.EqualValues(t, outcome.charge, outcome.row.Quota)
	return outcome
}

// say returns the frames of a turn up to its end. Parameters: times repeats the 39 pictures
// of the captured speech, 1.625 seconds. Returns: the frames from the first sign of the turn.
func (c liveAvatarCapture) say(times int) [][]byte {
	media := c.turn[1 : len(c.turn)-1]
	return slices.Concat(c.turn[:1], slices.Repeat(media, times))
}

// answer returns a complete captured turn after the caller's request. Parameters: none.
func (c liveAvatarCapture) answer() [][]byte {
	return slices.Concat(c.thinking, c.turn, [][]byte{c.receipt})
}

// playBesideIdleVideo plays a session twice, without and with half a minute of idle video
// after each step, and requires the same reservations, charge and completeness. Parameters:
// as playLiveAvatar. Returns: the outcome with the idle video.
func playBesideIdleVideo(t *testing.T, steps ...liveAvatarStep) liveAvatarOutcome {
	t.Helper()
	capture := readLiveAvatarCapture(t)
	silent := slices.Clone(steps)
	steps = slices.Clone(steps)
	silent[0].frames = slices.Concat(capture.idle, silent[0].frames)
	steps[0].frames = slices.Concat(capture.idle, steps[0].frames)
	for i := range steps {
		// Google sends some video before the next turn, which proves that silence is heard.
		silent[i].frames = slices.Concat(silent[i].frames, capture.quiet(1))
		steps[i].frames = slices.Concat(steps[i].frames, capture.quiet(30))
	}
	var want, got liveAvatarOutcome
	t.Run("without_idle_video", func(t *testing.T) { want = playLiveAvatar(t, liveAvatarSetup, silent...) })
	t.Run("with_idle_video", func(t *testing.T) { got = playLiveAvatar(t, liveAvatarSetup, steps...) })
	require.Equal(t, want.charge, got.charge)
	require.Equal(t, want.held, got.held, "idle video reserves nothing")
	require.Equal(t, want.row.Metadata["realtime_budget_reserved"], got.row.Metadata["realtime_budget_reserved"])
	require.Equal(t, want.row.Metadata["realtime_billing_complete"], got.row.Metadata["realtime_billing_complete"])
	return got
}

// TestGeminiLiveAvatarIdleVideoIsFree replays a captured turn between stretches of idle
// avatar video, which Google streams all the time and never charges. The receipts are the
// whole charge, and the billing is complete.
func TestGeminiLiveAvatarIdleVideoIsFree(t *testing.T) {
	capture := readLiveAvatarCapture(t)
	ask := liveAvatarStep{input: liveTextInput("Say yes."), frames: capture.answer()}
	outcome := playBesideIdleVideo(t, liveAvatarStep{}, ask, ask, ask)
	require.EqualValues(t, 3*liveAvatarTurnQuota, outcome.charge)
	require.Equal(t, true, outcome.row.Metadata["realtime_billing_complete"])
	require.GreaterOrEqual(t, outcome.held[2], int64(2*liveAvatarTurnQuota+3000*6+10*6192/2), "3,000 tokens and ten seconds are funded ahead")

	// Nobody asked anything: the avatar only looked on.
	free := playBesideIdleVideo(t, liveAvatarStep{})
	require.Zero(t, free.charge)
	require.Equal(t, true, free.row.Metadata["realtime_billing_complete"])
}

// TestGeminiLiveAvatarInputDuringIdleVideo streams a microphone while the avatar looks on.
// The input is funded and the video is not; the receipt of the turn that heard it covers it.
func TestGeminiLiveAvatarInputDuringIdleVideo(t *testing.T) {
	capture := readLiveAvatarCapture(t)
	mic := liveAvatarStep{input: liveAudioInput(1)}
	heard := playBesideIdleVideo(t, liveAvatarStep{}, mic, mic, liveAvatarStep{input: liveAudioInput(1), frames: capture.answer()})
	require.EqualValues(t, liveAvatarTurnQuota, heard.charge)
	require.Equal(t, true, heard.row.Metadata["realtime_billing_complete"])

	// Nothing answers the last input, so it is charged as an estimate, as without an avatar.
	unheard := playBesideIdleVideo(t, liveAvatarStep{}, liveAvatarStep{input: liveTextInput("Say yes."), frames: capture.answer()}, mic, mic)
	require.Equal(t, false, unheard.row.Metadata["realtime_billing_complete"])
	require.LessOrEqual(t, unheard.charge, int64(22_500), "the reservation of any Live session")
}

// requireLiveAvatarSeconds checks an estimated charge. Parameters: outcome is the session's,
// known the quota of its receipts and seconds the generated video that no receipt covers.
// Returns: none. The estimate may add a little text, input and the edges of the turn.
func requireLiveAvatarSeconds(t *testing.T, outcome liveAvatarOutcome, known, seconds float64) {
	t.Helper()
	require.Equal(t, false, outcome.row.Metadata["realtime_billing_complete"])
	require.GreaterOrEqual(t, float64(outcome.charge), known+seconds*liveAvatarSecondQuota)
	require.LessOrEqual(t, float64(outcome.charge), known+seconds*liveAvatarSecondQuota*1.02+1000)
}

// TestGeminiLiveAvatarTurnWithoutReceipt cuts sessions while the avatar speaks for 19.5
// seconds, after a turn that ended without its receipt, and after an interruption without
// one. The video of the turn is charged, and the idle video after it is not.
func TestGeminiLiveAvatarTurnWithoutReceipt(t *testing.T) {
	capture := readLiveAvatarCapture(t)
	speech := slices.Concat(capture.thinking, capture.say(12))
	done := []byte(`{"serverContent":{"turnComplete":true}}`)
	interrupted := []byte(`{"serverContent":{"interrupted":true}}`)
	paid := liveAvatarStep{input: liveTextInput("Say yes."), frames: capture.answer()}

	cut := playLiveAvatar(t, liveAvatarSetup, liveAvatarStep{frames: capture.idle}, paid, liveAvatarStep{input: liveTextInput("Count."), frames: speech})
	requireLiveAvatarSeconds(t, cut, liveAvatarTurnQuota, 19.5)

	for name, end := range map[string][]byte{"no_receipt": done, "interrupted": interrupted} {
		t.Run(name, func(t *testing.T) {
			outcome := playBesideIdleVideo(t, paid, liveAvatarStep{input: liveTextInput("Count."), frames: slices.Concat(speech, [][]byte{end})})
			requireLiveAvatarSeconds(t, outcome, liveAvatarTurnQuota, 19.5)
		})
	}

	// The next turn has a receipt, and the first keeps its video.
	next := playBesideIdleVideo(t, liveAvatarStep{input: liveTextInput("Count."), frames: slices.Concat(speech, [][]byte{done})}, paid)
	requireLiveAvatarSeconds(t, next, liveAvatarTurnQuota, 19.5)
}

// TestGeminiLiveAvatarBargeIn interrupts the avatar. Google reports the cut turn, and the
// caller goes on at once: both receipts are the whole charge.
func TestGeminiLiveAvatarBargeIn(t *testing.T) {
	capture := readLiveAvatarCapture(t)
	cut := slices.Concat(capture.thinking, capture.say(3), [][]byte{[]byte(`{"serverContent":{"interrupted":true}}`)}, capture.quiet(1), [][]byte{capture.receipt})
	outcome := playBesideIdleVideo(t, liveAvatarStep{},
		liveAvatarStep{input: liveTextInput("Count."), frames: cut},
		liveAvatarStep{input: liveAudioInput(1), frames: capture.answer()})
	require.EqualValues(t, 2*liveAvatarTurnQuota, outcome.charge)
	require.Equal(t, true, outcome.row.Metadata["realtime_billing_complete"])
}

// TestGeminiLiveAvatarSpeaksUnasked lets the avatar speak without input, with and without
// Google's empty first frame and text.
func TestGeminiLiveAvatarSpeaksUnasked(t *testing.T) {
	capture := readLiveAvatarCapture(t)
	unannounced := func(frames [][]byte) [][]byte {
		return slices.DeleteFunc(slices.Clone(frames), func(frame []byte) bool { return !bytes.Contains(frame, []byte("video/mp4")) })
	}
	for name, speech := range map[string][][]byte{"announced": capture.say(12), "unannounced": unannounced(capture.say(12))} {
		t.Run(name, func(t *testing.T) {
			paid := playBesideIdleVideo(t, liveAvatarStep{}, liveAvatarStep{frames: slices.Concat(speech, [][]byte{capture.receipt})})
			require.EqualValues(t, liveAvatarTurnQuota, paid.charge)
			require.Equal(t, true, paid.row.Metadata["realtime_billing_complete"])
			// Without an announcement the turn begins with its first sound, 0.1 s later.
			requireLiveAvatarSeconds(t, playLiveAvatar(t, liveAvatarSetup, liveAvatarStep{frames: slices.Concat(capture.idle, capture.quiet(2), speech)}), 0, 19.4)
		})
	}
}

// TestGeminiLiveAvatarWaitsForAFunction answers a blocking function call while the avatar
// looks on. The receipt covers the result once the avatar has spoken again. Its picture alone
// does not prove that the result was read, so without speech the result is charged as well.
func TestGeminiLiveAvatarWaitsForAFunction(t *testing.T) {
	const setup = `{"setup":{"model":"` + liveBudgetModel + `","generationConfig":{"responseModalities":["VIDEO"]},"avatarConfig":{"avatarName":"Kira"},` +
		`"tools":[{"functionDeclarations":[{"name":"lookup","behavior":"BLOCKING"}]}]}}`
	capture := readLiveAvatarCapture(t)
	call := []byte(`{"toolCall":{"functionCalls":[{"id":"call-1","name":"lookup","args":{}}]}}`)
	// 40,000 bytes of text are at most 15,000 quota.
	result := liveToolResponse(`"response":{"result":"` + string(bytes.Repeat([]byte("x"), 40_000)) + `"}`)
	play := func(answer [][]byte) liveAvatarOutcome {
		return playLiveAvatar(t, setup, liveAvatarStep{frames: capture.idle},
			liveAvatarStep{input: liveTextInput("Weather?"), frames: slices.Concat(capture.thinking, capture.say(1), [][]byte{call}, capture.quiet(3))},
			liveAvatarStep{input: result, frames: slices.Concat(answer, [][]byte{capture.receipt})})
	}
	spoken := play(capture.say(1))
	require.EqualValues(t, liveAvatarTurnQuota, spoken.charge)
	require.Equal(t, true, spoken.row.Metadata["realtime_billing_complete"])
	mute := play(capture.quiet(3))
	require.Greater(t, mute.charge, int64(liveAvatarTurnQuota+15_000))
	require.Equal(t, false, mute.row.Metadata["realtime_billing_complete"])
}
