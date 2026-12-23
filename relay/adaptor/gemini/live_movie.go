package gemini

import (
	"encoding/binary"
	"iter"
)

const (
	// liveMaxFragmentSeconds is the longest fragment that is believed. The avatar sends one
	// picture per fragment, so a longer one is a damaged number.
	liveMaxFragmentSeconds = 60
	// liveSilentValues is the most distinct byte values of encoded digital silence. The AAC
	// frames of a silent avatar are one constant filler with 20 distinct values, and those
	// of speech have more than 40.
	liveSilentValues = 32
	// liveAudibleBytes is the least size of an encoded sound that can be told from silence.
	liveAudibleBytes = 64
)

// liveMovie reads the timing of a fragmented MP4 stream, which is how Google sends an
// avatar: one description of the tracks and then fragments of samples. Box layouts follow
// ISO/IEC 14496-12. It keeps the description between messages.
type liveMovie struct{ tracks map[uint32]liveTrack }

// liveTrack describes one track. scale is the number of ticks per second, and duration and
// size are the defaults of its samples.
type liveTrack struct {
	scale, duration, size uint32
	sound                 bool
}

// liveFragment is the media that one track fragment adds. A fragment of sound that can be
// told from silence is heard, and then silent tells which one it is.
type liveFragment struct {
	track                uint32
	seconds              float64
	sound, heard, silent bool
}

// read returns the fragments of one piece of the stream in their order. Parameters: data is
// the piece. Returns: false when any box, track or duration in it cannot be read.
func (m *liveMovie) read(data []byte) ([]liveFragment, bool) {
	var fragments []liveFragment
	known := false
	for box, ok := range liveBoxes(data) {
		if !ok {
			return nil, false
		}
		switch box.kind {
		case "moov":
			if !m.describe(box.body) {
				return nil, false
			}
		case "moof":
			more, ok := m.fragment(data, box)
			if !ok {
				return nil, false
			}
			fragments = append(fragments, more...)
		case "ftyp", "styp", "sidx", "mdat", "free", "skip", "emsg", "prft", "mfra":
		default:
			return nil, false
		}
		known = true
	}
	return fragments, known
}

// liveBox is one box: its type, the offset of its header and its content.
type liveBox struct {
	kind  string
	start int
	body  []byte
}

// liveBoxes iterates over the boxes in data. Parameters: data is a sequence of boxes.
// Returns: an iterator, whose second value is false for a box that does not fit.
func liveBoxes(data []byte) iter.Seq2[liveBox, bool] {
	return func(yield func(liveBox, bool) bool) {
		for start := 0; start < len(data); {
			rest := data[start:]
			if len(rest) < 8 {
				yield(liveBox{}, false)
				return
			}
			size, header := uint64(binary.BigEndian.Uint32(rest)), uint64(8)
			switch size {
			case 0: // The box extends to the end of the stream.
				size = uint64(len(rest))
			case 1:
				if len(rest) < 16 {
					yield(liveBox{}, false)
					return
				}
				size, header = binary.BigEndian.Uint64(rest[8:]), 16
			}
			if size < header || size > uint64(len(rest)) {
				yield(liveBox{}, false)
				return
			}
			if !yield(liveBox{kind: string(rest[4:8]), start: start, body: rest[header:size]}, true) {
				return
			}
			start += int(size)
		}
	}
}

// liveChild returns the content of a nested box. Parameters: data holds boxes and path
// names the box in each level. Returns: false when it is missing.
func liveChild(data []byte, path ...string) ([]byte, bool) {
	for _, kind := range path {
		found := false
		for box, ok := range liveBoxes(data) {
			if ok && box.kind == kind {
				data, found = box.body, true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return data, true
}

// liveWord reads a big-endian number. Parameters: data is a box's content and at the offset.
// Returns: zero and false outside of data.
func liveWord(data []byte, at int) (uint32, bool) {
	if at < 0 || at+4 > len(data) {
		return 0, false
	}
	return binary.BigEndian.Uint32(data[at:]), true
}

// describe takes over the tracks of a movie header. Parameters: moov is its content.
// Returns: false when a track has no readable number or time scale.
func (m *liveMovie) describe(moov []byte) bool {
	tracks := map[uint32]liveTrack{}
	for box, ok := range liveBoxes(moov) {
		if !ok {
			return false
		}
		if box.kind != "trak" {
			continue
		}
		header, ok1 := liveChild(box.body, "tkhd")
		media, ok2 := liveChild(box.body, "mdia", "mdhd")
		handler, ok3 := liveChild(box.body, "mdia", "hdlr")
		if !ok1 || !ok2 || !ok3 || len(header) == 0 || len(media) == 0 || len(handler) < 12 {
			return false
		}
		// Version 1 of the headers has 64-bit times.
		id, ok1 := liveWord(header, 12+8*int(header[0]&1))
		scale, ok2 := liveWord(media, 12+8*int(media[0]&1))
		if !ok1 || !ok2 || scale == 0 {
			return false
		}
		tracks[id] = liveTrack{scale: scale, sound: string(handler[8:12]) == "soun"}
	}
	if extends, ok := liveChild(moov, "mvex"); ok {
		for box, ok := range liveBoxes(extends) {
			if !ok || box.kind != "trex" || len(box.body) < 24 {
				continue
			}
			id, _ := liveWord(box.body, 4)
			if track, ok := tracks[id]; ok {
				track.duration, _ = liveWord(box.body, 12)
				track.size, _ = liveWord(box.body, 16)
				tracks[id] = track
			}
		}
	}
	m.tracks = tracks
	return len(tracks) > 0
}

// fragment reads one movie fragment. Parameters: data is the piece of the stream that holds
// its samples and moof is its box. Returns: the media of each track fragment, or false when
// one belongs to an unknown track or has no believable duration.
func (m *liveMovie) fragment(data []byte, moof liveBox) ([]liveFragment, bool) {
	var fragments []liveFragment
	for box, ok := range liveBoxes(moof.body) {
		if !ok {
			return nil, false
		}
		if box.kind != "traf" {
			continue
		}
		header, ok := liveChild(box.body, "tfhd")
		if !ok || len(header) < 8 {
			return nil, false
		}
		id, _ := liveWord(header, 4)
		track, ok := m.tracks[id]
		if !ok {
			return nil, false
		}
		flags, _ := liveWord(header, 0)
		at, valid := 8, true
		field := func(flag uint32, size int) uint32 {
			if flags&flag == 0 {
				return 0
			}
			value, ok := liveWord(header, at)
			valid = valid && ok
			at += size
			return value
		}
		absolute := flags&0x1 != 0 // Offsets then count from the start of the whole stream.
		field(0x1, 8)
		field(0x2, 4)
		if value := field(0x8, 4); flags&0x8 != 0 {
			track.duration = value
		}
		if value := field(0x10, 4); flags&0x10 != 0 {
			track.size = value
		}
		if !valid {
			return nil, false
		}
		for run, ok := range liveBoxes(box.body) {
			if !ok {
				return nil, false
			}
			if run.kind != "trun" {
				continue
			}
			samples, ok := readLiveRun(run.body, track)
			if !ok {
				return nil, false
			}
			fragment := liveFragment{track: id, seconds: float64(samples.ticks) / float64(track.scale), sound: track.sound}
			if fragment.seconds > liveMaxFragmentSeconds {
				return nil, false
			}
			if track.sound && !absolute && samples.placed {
				fragment.heard, fragment.silent = liveSilence(data, int64(moof.start)+int64(samples.offset), samples)
			}
			fragments = append(fragments, fragment)
		}
	}
	return fragments, true
}

// liveRun sums the samples of one track run. placed means that offset, which counts from
// the start of the movie fragment, tells where they begin.
type liveRun struct {
	ticks, bytes uint64
	count        uint32
	offset       int32
	placed       bool
}

// readLiveRun reads one track run. Parameters: body is the content of its box and track
// holds the defaults of its samples. Returns: false when the box is cut or has no duration.
func readLiveRun(body []byte, track liveTrack) (liveRun, bool) {
	flags, ok1 := liveWord(body, 0)
	count, ok2 := liveWord(body, 4)
	if !ok1 || !ok2 {
		return liveRun{}, false
	}
	run := liveRun{count: count, placed: flags&0x1 != 0}
	at := 8
	if run.placed {
		offset, ok := liveWord(body, at)
		if !ok {
			return liveRun{}, false
		}
		run.offset = int32(offset)
		at += 4
	}
	if flags&0x4 != 0 {
		at += 4
	}
	if flags&0x300 == 0 {
		run.ticks, run.bytes = uint64(count)*uint64(track.duration), uint64(count)*uint64(track.size)
		return run, count == 0 || run.ticks > 0
	}
	for range count {
		duration, size := track.duration, track.size
		for _, field := range []struct {
			flag  uint32
			value *uint32
		}{{0x100, &duration}, {0x200, &size}, {0x400, nil}, {0x800, nil}} {
			if flags&field.flag == 0 {
				continue
			}
			value, ok := liveWord(body, at)
			if !ok {
				return liveRun{}, false
			}
			if field.value != nil {
				*field.value = value
			}
			at += 4
		}
		run.ticks, run.bytes = run.ticks+uint64(duration), run.bytes+uint64(size)
	}
	return run, count == 0 || run.ticks > 0
}

// liveSilence tells encoded silence from sound without decoding it. Parameters: data is the
// piece of the stream, at is the offset of the samples in it and run their count and size.
// Returns: whether they can be judged, and whether they are digital silence.
func liveSilence(data []byte, at int64, run liveRun) (heard, silent bool) {
	if at < 0 || run.count == 0 || run.bytes < liveAudibleBytes*uint64(run.count) ||
		at > int64(len(data)) || run.bytes > uint64(int64(len(data))-at) {
		return false, false
	}
	var seen [256]bool
	values := 0
	for _, value := range data[at : at+int64(run.bytes)] {
		if !seen[value] {
			seen[value] = true
			values++
		}
	}
	return true, values <= liveSilentValues
}
