package gemini

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/Laisky/one-api/relay/realtime"
)

// Google streams the picture and the silence of an avatar for the whole session, in real
// time, and charges only the video of its turns. These bounds tell both apart. They were
// measured on a Vertex session with gemini-3.8-live on 2026-12-22; the receipts there equal
// the pictures between the first sign of a turn and its end.
const (
	liveVideoTokensPerSecond = 6192
	// liveVideoReserveSeconds is funded ahead of the video that has already arrived.
	liveVideoReserveSeconds = 10
	// liveVideoLeadSeconds covers the pictures at the edges of a turn, which are 1/24 s
	// each.
	liveVideoLeadSeconds = 0.1
	// liveVideoBytesPerSecond is the bitrate that Google chooses, 8 Mbit/s. It is used only
	// when neither the media nor the clock tells how long a video is.
	liveVideoBytesPerSecond = 1_000_000
	// liveHushSeconds of digital silence show that a session's silence can be recognized,
	// so that the next sound is speech.
	liveHushSeconds = 0.4
	// livePauseSeconds of digital silence mean that the avatar only looks on.
	livePauseSeconds = 5
	// liveDeafSeconds bounds a turn without a further sign when silence cannot be
	// recognized.
	liveDeafSeconds = 60
)

// liveAvatar describes the video that a session generates.
type liveAvatar struct {
	enabled        bool
	bytesPerSecond int64
}

// liveSetupAvatar reads the avatar of a validated setup. Parameters: setup is the frame.
// Returns: a disabled avatar for a session that only speaks or writes.
func liveSetupAvatar(setup []byte) liveAvatar {
	var frame struct {
		Setup struct {
			Avatar *struct {
				Video json.Number `json:"videoBitrateBps"`
			} `json:"avatarConfig"`
		} `json:"setup"`
	}
	if json.Unmarshal(setup, &frame) != nil || frame.Setup.Avatar == nil {
		return liveAvatar{}
	}
	avatar := liveAvatar{enabled: true, bytesPerSecond: liveVideoBytesPerSecond}
	if bits, err := frame.Setup.Avatar.Video.Int64(); err == nil && bits >= 8 {
		avatar.bytesPerSecond = bits / 8
	}
	return avatar
}

// liveVideoOutput returns the tokens of generated video, which also carries speech.
// Parameters: seconds is its length. Returns: the estimate, rounded up.
func liveVideoOutput(seconds float64) realtime.Estimate {
	return realtime.Estimate{OutputVideo: int64(seconds*liveVideoTokensPerSecond) + 1, OutputAudio: int64(seconds*liveAudioTokensPerSecond) + 1}
}

// liveScene is what the avatar is doing.
type liveScene int

const (
	// liveSceneIdle is video outside of a turn, liveSceneMarked video after a sign that a
	// turn may begin, which counts once the avatar speaks, and liveSceneTurn that of a turn.
	liveSceneIdle liveScene = iota
	liveSceneMarked
	liveSceneTurn
)

// liveAvatarStream measures the video that the turns of a session generate. A nil stream
// belongs to a session without an avatar. It is not safe for concurrent use: only the
// reader of the provider's connection owns it.
type liveAvatarStream struct {
	avatar liveAvatar
	now    func() time.Time
	movie  liveMovie
	// hush is how long the digital silence has lasted so far, and hears means that the
	// session has had some, so that its avatar can be heard to speak.
	hush  float64
	hears bool

	// The rest describes the video since the last sign that a turn may begin. seconds is its
	// length by track; it is not enough when blind, because bytes of video could not be
	// read. deaf means that nothing told silence from speech when it began, and signed is
	// its length at the last sign of the turn.
	scene    liveScene
	seconds  map[uint32]float64
	began    time.Time
	blind    bool
	bytes    int64
	deaf     bool
	signed   float64
	reported realtime.Estimate
}

// newLiveAvatarStream creates the measurement of one session. Parameters: avatar describes
// the video. Returns: nil for a session without one.
func newLiveAvatarStream(avatar liveAvatar) *liveAvatarStream {
	if !avatar.enabled {
		return nil
	}
	return &liveAvatarStream{avatar: avatar, now: time.Now}
}

// liveAvatarFrame is what one server frame means for the video. idle frames carry nothing
// but the picture of an avatar outside of a turn: they are no work and cost nothing. spoke
// means that the frame proves output of the model, and output is video that the turn has
// generated since the last frame.
type liveAvatarFrame struct {
	idle, spoke bool
	output      realtime.Estimate
}

// liveAvatarSigns are the parts of a server frame that matter for the video.
type liveAvatarSigns struct {
	videos [][]byte
	// only means that the frame holds nothing else, marker is the empty frame that Google
	// sends when a turn begins, transcript is the text of the speech, work any other
	// output, and cut an interruption.
	only, marker, transcript, work, cut bool
}

// readLiveAvatarSigns reads one server frame. Parameters: data is validated provider JSON.
// Returns: its signs.
func readLiveAvatarSigns(data []byte) (signs liveAvatarSigns) {
	var root, content map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil || json.Unmarshal(root["serverContent"], &content) != nil {
		content = nil
	}
	signs.marker = content != nil && len(content) == 0 && len(root) == 1
	signs.transcript = content["outputTranscription"] != nil
	signs.work = root["toolCall"] != nil
	signs.cut = string(bytes.TrimSpace(content["interrupted"])) == "true"
	var turn struct {
		Parts []struct {
			Inline *liveBlob `json:"inlineData"`
		} `json:"parts"`
	}
	if raw := content["modelTurn"]; raw == nil || json.Unmarshal(raw, &turn) != nil {
		return signs
	}
	for _, part := range turn.Parts {
		if part.Inline == nil || !strings.HasPrefix(strings.ToLower(part.Inline.mime()), "video/") {
			signs.work = true
			continue
		}
		media, err := base64.StdEncoding.DecodeString(part.Inline.Data)
		if err != nil {
			media = make([]byte, base64DecodedBound(part.Inline.Data))
		}
		signs.videos = append(signs.videos, media)
	}
	signs.only = len(root) == 1 && len(content) == 1 && len(signs.videos) > 0 && !signs.work
	return signs
}

// read measures one server frame before it is accounted for. Parameters: data is validated
// provider JSON and asked reports input of the caller that no turn has answered. Returns:
// what the frame means; without an avatar every frame may be output of the model.
func (s *liveAvatarStream) read(data []byte, asked bool) liveAvatarFrame {
	if s == nil {
		return liveAvatarFrame{spoke: true}
	}
	signs := readLiveAvatarSigns(data)
	switch {
	case signs.work, (signs.marker || signs.transcript && asked) && !s.hears:
		s.begin(liveSceneTurn)
	case signs.marker, signs.transcript && s.hush >= liveHushSeconds:
		// The avatar's voice decides, because the text of a finished turn can come late.
		s.begin(liveSceneMarked)
	case signs.transcript && s.scene != liveSceneIdle:
		s.begin(s.scene)
	}
	spoke := signs.work
	for _, video := range signs.videos {
		spoke = s.watch(video) || spoke
	}
	frame := liveAvatarFrame{spoke: spoke || s.scene == liveSceneTurn && s.deaf}
	if s.scene == liveSceneTurn {
		total := liveVideoOutput(s.length() + liveVideoLeadSeconds)
		frame.output = realtime.Estimate{OutputVideo: total.OutputVideo - s.reported.OutputVideo, OutputAudio: total.OutputAudio - s.reported.OutputAudio}
		s.reported = total
	}
	frame.idle = signs.only && s.scene != liveSceneTurn
	if signs.cut {
		s.end()
	}
	return frame
}

// begin notes a sign that a turn runs. Parameters: scene is what the sign proves. Returns:
// none. The video since an earlier sign of the same turn stays part of it.
func (s *liveAvatarStream) begin(scene liveScene) {
	if s.scene == liveSceneIdle {
		s.seconds, s.began, s.deaf = map[uint32]float64{}, s.now(), !s.hears
	}
	s.scene = max(s.scene, scene)
	s.signed = s.length()
}

// end notes that the turn is over, so that the video after it is idle. Parameters: none.
// Returns: none.
func (s *liveAvatarStream) end() {
	if s == nil {
		return
	}
	s.scene, s.seconds, s.blind, s.bytes, s.signed, s.reported = liveSceneIdle, nil, false, 0, 0, realtime.Estimate{}
}

// length returns the seconds of video since the first sign of the turn: the longest track,
// or, when some of it cannot be read, at least the time that has passed and the time that
// its bytes take. Parameters: none.
func (s *liveAvatarStream) length() float64 {
	var seconds float64
	for _, track := range s.seconds {
		seconds = max(seconds, track)
	}
	if s.blind {
		seconds = max(seconds, s.now().Sub(s.began).Seconds(), float64(s.bytes)/float64(s.avatar.bytesPerSecond))
	}
	return seconds
}

// watch adds one piece of video. Parameters: video is the media. Returns: true when the
// avatar speaks in it. A turn that nobody announced begins with its first sound. One whose
// avatar only looks on, such as while a function runs, stops growing until the next sign.
func (s *liveAvatarStream) watch(video []byte) (spoke bool) {
	if len(video) == 0 {
		return false
	}
	fragments, readable := s.movie.read(video)
	if !readable {
		s.hush = 0
		if s.scene != liveSceneIdle {
			s.blind = true
			s.bytes += int64(len(video))
		}
	}
	for _, fragment := range fragments {
		if fragment.sound {
			switch {
			case fragment.heard && fragment.silent:
				s.hush += fragment.seconds
				s.hears = s.hears || s.hush >= liveHushSeconds
			case fragment.heard && (s.hush >= liveHushSeconds || s.scene == liveSceneMarked || s.scene == liveSceneTurn && !s.deaf):
				s.begin(liveSceneTurn)
				spoke, s.hush, s.deaf = true, 0, false
			default:
				s.hush = 0
			}
		}
		if s.scene != liveSceneIdle {
			s.seconds[fragment.track] += fragment.seconds
		}
	}
	if s.scene != liveSceneIdle {
		quiet := s.length() - s.signed
		if min(quiet, s.hush) >= livePauseSeconds || (s.deaf || s.blind) && quiet >= liveDeafSeconds {
			s.end()
		}
	}
	return spoke
}
