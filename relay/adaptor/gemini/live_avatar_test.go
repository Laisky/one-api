package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// movieBox encodes an ISO base media box. Parameters: kind is its type and content its
// parts, numbers as 32-bit words. Returns: the box.
func movieBox(kind string, content ...any) []byte {
	var body []byte
	for _, part := range content {
		switch value := part.(type) {
		case int:
			body = binary.BigEndian.AppendUint32(body, uint32(value))
		case string:
			body = append(body, value...)
		case []byte:
			body = append(body, value...)
		}
	}
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), []byte(kind), body)
}

// movieTrack encodes a track with 64-bit times. Parameters: id is its number, handler its
// kind and scale its ticks per second. Returns: the box.
func movieTrack(id int, handler string, scale int) []byte {
	const version1 = 1 << 24
	return movieBox("trak", movieBox("tkhd", version1, 0, 0, 0, 0, id, 0),
		movieBox("mdia", movieBox("mdhd", version1, 0, 0, 0, 0, scale, 0, 0), movieBox("hdlr", 0, 0, handler, 0, 0, 0)))
}

// movieHeader is the description of a video track 7 and a sound track 9 whose samples have
// the default duration of 1/50 and 1/25 second.
var movieHeader = slices.Concat(movieBox("ftyp", "iso6", 0), movieBox("moov", movieTrack(7, "vide", 1000), movieTrack(9, "soun", 100),
	movieBox("mvex", movieBox("trex", 0, 7, 1, 20, 0, 0), movieBox("trex", 0, 9, 1, 4, 100, 0))))

// movieSounds are 100 bytes of digital silence and of speech.
var movieSilence, movieSpeech = bytes.Repeat([]byte{0x2d}, 100), func() (speech []byte) {
	for i := range 100 {
		speech = append(speech, byte(i*37))
	}
	return speech
}()

// movieSample returns a fragment of one second: 50 pictures and 25 sounds in one box.
// Parameters: sound is the content of each sound. Returns: the bytes.
func movieSample(sound []byte) []byte {
	const placed = 0x1
	build := func(offset int) []byte {
		return movieBox("moof", movieBox("mfhd", 0, 1),
			movieBox("traf", movieBox("tfhd", 0, 7), movieBox("trun", 0, 50)),
			movieBox("traf", movieBox("tfhd", 0x20000, 9), movieBox("trun", placed, 25, offset)))
	}
	media := movieBox("mdat", make([]byte, 30), bytes.Repeat(sound, 25))
	return slices.Concat(build(len(build(0))+8+30), media)
}

// videoFrame returns a server frame that holds only video. Parameters: parts are its pieces.
func videoFrame(parts ...[]byte) []byte {
	list := make([]string, 0, len(parts))
	for _, part := range parts {
		list = append(list, `{"inlineData":{"mimeType":"video/mp4","data":"`+base64.StdEncoding.EncodeToString(part)+`"}}`)
	}
	return []byte(`{"serverContent":{"modelTurn":{"parts":[` + strings.Join(list, ",") + `]}}}`)
}

// avatarProbe drives one stream with a clock that only moves when it is told to.
type avatarProbe struct {
	*liveAvatarStream
	clock time.Time
	total realtime.Estimate
}

// newAvatarProbe creates a stream. Parameters: setup is the content of avatarConfig.
func newAvatarProbe(t *testing.T, setup string) *avatarProbe {
	t.Helper()
	probe := &avatarProbe{liveAvatarStream: newLiveAvatarStream(liveSetupAvatar([]byte(`{"setup":{"avatarConfig":` + setup + `}}`))), clock: time.Unix(0, 0)}
	require.NotNil(t, probe.liveAvatarStream)
	probe.now = func() time.Time { return probe.clock }
	return probe
}

// see reads frames without an outstanding request. Parameters: frames are server frames.
// Returns: what the last one means.
func (p *avatarProbe) see(frames ...[]byte) (last liveAvatarFrame) {
	for _, frame := range frames {
		last = p.read(frame, false)
		p.total = p.total.Add(last.output)
	}
	return last
}

// seconds returns the length of the video that turns have generated so far.
func (p *avatarProbe) seconds() float64 {
	return float64(p.total.OutputVideo) / liveVideoTokensPerSecond
}

var (
	avatarMarker   = []byte(`{"serverContent":{}}`)
	avatarText     = []byte(`{"serverContent":{"outputTranscription":{"text":"Yes."}}}`)
	avatarQuiet    = videoFrame(movieSample(movieSilence))
	avatarSpeaking = videoFrame(movieSample(movieSpeech))
	avatarBroken   = videoFrame(make([]byte, 40_000))
)

// TestLiveAvatarMatchesTheReceipt measures a captured turn of 10,320 video tokens. The
// estimate is at least that and exceeds it by the tenth of a second for its edges; the video
// around the turn is idle.
func TestLiveAvatarMatchesTheReceipt(t *testing.T) {
	data, err := os.ReadFile("testdata/live_avatar_turn.jsonl")
	require.NoError(t, err)
	probe := newAvatarProbe(t, `{}`)
	idle := 0
	for line := range bytes.Lines(data) {
		var step struct {
			Frame json.RawMessage `json:"m"`
		}
		require.NoError(t, json.Unmarshal(line, &step))
		if step.Frame == nil {
			continue
		}
		if frame := probe.see(step.Frame); frame.idle {
			idle++
			require.True(t, frame.output.IsZero())
		}
		if bytes.Contains(step.Frame, []byte("turnComplete")) {
			require.GreaterOrEqual(t, probe.total.OutputVideo, int64(10_320))
			require.Less(t, probe.total.OutputVideo, int64(10_320+620))
			require.InDelta(t, 27, probe.total.OutputAudio, 32)
			probe.end()
		}
	}
	require.Greater(t, idle, 100)
	require.Less(t, probe.total.OutputVideo, int64(10_320+620), "idle video adds nothing")
}

// TestLiveAvatarSeveralPiecesInOneMessage reads two pieces with two fragments each, and one
// that begins with the description of the tracks. The longest track counts, not the sum.
func TestLiveAvatarSeveralPiecesInOneMessage(t *testing.T) {
	probe := newAvatarProbe(t, `{}`)
	require.True(t, probe.see(videoFrame(slices.Concat(movieHeader, movieSample(movieSilence)))).idle)
	speech := movieSample(movieSpeech)
	frame := probe.see(videoFrame(slices.Concat(speech, speech), slices.Concat(speech, speech)))
	require.False(t, frame.idle)
	require.True(t, frame.spoke)
	require.InDelta(t, 4.1, probe.seconds(), 0.01)
	require.InDelta(t, 4.1*32, probe.total.OutputAudio, 2)
	require.InDelta(t, 5.1, func() float64 { probe.see(avatarSpeaking); return probe.seconds() }(), 0.01)
}

// TestLiveAvatarUnreadableVideo breaks the boxes. Outside of a turn nothing is charged. In
// a turn the time that has passed counts, and for a burst the bitrate, never the bytes as
// if the video were small.
func TestLiveAvatarUnreadableVideo(t *testing.T) {
	speech := movieSample(movieSpeech)
	damaged := map[string][]byte{
		"zeroes":        make([]byte, 40_000),
		"cut":           speech[:60],
		"unknown_track": movieBox("moof", movieBox("traf", movieBox("tfhd", 0, 8), movieBox("trun", 0, 1))),
		"no_track":      movieBox("moof", movieBox("traf", movieBox("trun", 0, 1))),
		"endless":       movieBox("moof", movieBox("traf", movieBox("tfhd", 0x8, 7, 1<<30), movieBox("trun", 0, 1))),
		"no_duration":   movieBox("moof", movieBox("traf", movieBox("tfhd", 0x8, 7, 0), movieBox("trun", 0, 1))),
		"cut_run":       movieBox("moof", movieBox("traf", movieBox("tfhd", 0, 7), movieBox("trun", 0x100, 1<<30, 1))),
		"other_format":  []byte("\x1a\x45\xdf\xa3webm webm webm webm"),
		"no_scale":      movieBox("moov", movieTrack(7, "vide", 0)),
	}
	for name, piece := range damaged {
		t.Run(name, func(t *testing.T) {
			probe := newAvatarProbe(t, `{}`)
			probe.see(videoFrame(movieHeader))
			for range 100 {
				probe.clock = probe.clock.Add(time.Second)
				require.True(t, probe.see(videoFrame(piece)).idle)
			}
			probe.see(avatarQuiet, avatarMarker, avatarSpeaking)
			for range 10 {
				probe.clock = probe.clock.Add(time.Second)
				require.False(t, probe.see(videoFrame(piece)).idle)
			}
			require.InDelta(t, 10.1, probe.seconds(), 0.05)
			// One readable piece more does not count the same time twice.
			probe.see(avatarSpeaking)
			require.InDelta(t, 10.1, probe.seconds(), 0.05)
			probe.end()
			require.True(t, probe.see(videoFrame(piece)).idle)
		})
	}
	burst := videoFrame(make([]byte, 3_000_000))
	for setup, seconds := range map[string]float64{`{}`: 3, `{"videoBitrateBps":"4000000"}`: 6, `{"videoBitrateBps":0}`: 3} {
		probe := newAvatarProbe(t, setup)
		probe.see(avatarMarker, burst)
		require.InDelta(t, seconds+0.1, probe.seconds(), 0.01, setup)
	}
}

// TestLiveAvatarLooksOn keeps signs without speech from opening a turn, and stops counting
// while the avatar waits for the result of a function.
func TestLiveAvatarLooksOn(t *testing.T) {
	probe := newAvatarProbe(t, `{}`)
	probe.see(videoFrame(movieHeader), avatarQuiet)
	// The text of a finished turn comes late, and an empty frame announces nothing.
	for _, sign := range [][]byte{avatarText, avatarMarker} {
		require.False(t, probe.see(sign).idle, "the frame itself is accounted for")
		for range 60 {
			require.True(t, probe.see(avatarQuiet).idle)
		}
	}
	require.True(t, probe.total.IsZero())

	call := []byte(`{"toolCall":{"functionCalls":[{"id":"1","name":"f","args":{}}]}}`)
	probe.see(avatarMarker, avatarSpeaking, avatarSpeaking)
	require.True(t, probe.see(call).spoke)
	require.False(t, probe.see(avatarQuiet).spoke, "the picture does not prove that the result was read")
	for range 60 {
		probe.see(avatarQuiet)
	}
	require.InDelta(t, 2+livePauseSeconds, probe.seconds(), 1.2)
	waited := probe.seconds()
	require.True(t, probe.see(avatarSpeaking).spoke)
	require.InDelta(t, waited+1, probe.seconds(), 0.2, "the answer counts again")

	// The end of an interrupted sentence is not the next turn.
	probe.see(avatarMarker, avatarSpeaking, []byte(`{"serverContent":{"interrupted":true}}`))
	require.True(t, probe.see(avatarSpeaking).idle)
	require.True(t, probe.see(avatarText, avatarQuiet).idle)
}

// TestLiveAvatarWithoutSilence has an avatar whose silence is never digital, so that nothing
// tells when it speaks. Announced and requested turns count until their end, or for a minute
// without a further sign.
func TestLiveAvatarWithoutSilence(t *testing.T) {
	probe := newAvatarProbe(t, `{}`)
	probe.see(videoFrame(movieHeader))
	for range 60 {
		require.True(t, probe.see(avatarSpeaking).idle)
	}
	require.True(t, probe.see(avatarText, avatarSpeaking).idle, "text that nobody asked for is late")
	for name, sign := range map[string]func(){
		"announced": func() { probe.see(avatarMarker) },
		"requested": func() { probe.read(avatarText, true) },
		"written":   func() { probe.see([]byte(`{"serverContent":{"modelTurn":{"parts":[{"text":"a"}]}}}`)) },
	} {
		sign()
		before := probe.seconds()
		require.True(t, probe.see(avatarSpeaking).spoke, name)
		probe.see(avatarText, avatarSpeaking)
		require.InDelta(t, before+2, probe.seconds(), 0.2, name)
		probe.end()
		require.True(t, probe.see(avatarSpeaking).idle, name)
	}
	before := probe.seconds()
	probe.see(avatarMarker)
	for range 300 {
		probe.see(avatarSpeaking)
	}
	require.InDelta(t, before+liveDeafSeconds, probe.seconds(), 1.2)
}

// TestLiveAvatarSetup reads the bitrate of the setup and leaves other sessions alone.
func TestLiveAvatarSetup(t *testing.T) {
	require.Nil(t, newLiveAvatarStream(liveSetupAvatar([]byte(`{"setup":{}}`))))
	require.EqualValues(t, 1_000_000, liveSetupAvatar([]byte(`{"setup":{"avatarConfig":{}}}`)).bytesPerSecond)
	require.EqualValues(t, 200_000, liveSetupAvatar([]byte(`{"setup":{"avatarConfig":{"videoBitrateBps":1600000}}}`)).bytesPerSecond)
	var none *liveAvatarStream
	none.end()
	require.Equal(t, liveAvatarFrame{spoke: true}, none.read(avatarBroken, true))
}

// FuzzLiveMovie reads arbitrary pieces of video. A piece never lasts longer than its
// fragments may, and a damaged one does not stop the session.
func FuzzLiveMovie(f *testing.F) {
	f.Add(movieHeader, movieSample(movieSpeech))
	f.Add(movieHeader, movieSample(movieSilence)[:70])
	f.Fuzz(func(t *testing.T, header, piece []byte) {
		movie := liveMovie{}
		movie.read(header)
		fragments, ok := movie.read(piece)
		if !ok {
			require.Empty(t, fragments)
		}
		for _, fragment := range fragments {
			require.LessOrEqual(t, fragment.seconds, float64(liveMaxFragmentSeconds))
			require.GreaterOrEqual(t, fragment.seconds, 0.0)
		}
	})
}
