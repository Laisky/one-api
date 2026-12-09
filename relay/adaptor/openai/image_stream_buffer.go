package openai

import (
	"bytes"
	"encoding/binary"
)

const (
	// imageStreamStringLimit is the longest JSON string value, in raw
	// (still escaped) bytes, the image stream relay keeps while reading an
	// event. Billing reads only the event type, usage counters and error;
	// these are far shorter, while final and partial images (b64_json,
	// partial_image_b64) are megabytes of base64 the gateway never reads.
	// A longer string is kept as "" so the event stays valid JSON, unless
	// its content was not valid JSON string content: then the event stays
	// exactly as unreadable as the provider sent it (see closeString).
	//
	// Eliding is fail-safe for billing. A type string this long would be
	// read as "", so the event is never counted as a final image: settlement
	// then sees fewer receipts than requested images and never settles below
	// the hold, and dispatch also marks such an event's receipt interrupted.
	// An error whose message is elided keeps its object (or "" when the error
	// itself is a long string), which still marks the receipt failed.
	imageStreamStringLimit = 4 << 10
	// imageStreamRetainedCap is the largest event-buffer capacity kept for the
	// next event; a buffer grown beyond it by a large event is released.
	imageStreamRetainedCap = 64 << 10
)

var (
	// imageStreamQuote closes a JSON string in the retained event text.
	imageStreamQuote = []byte{'"'}
	// imageStreamNewline is the raw newline SSE joins data lines with.
	imageStreamNewline = []byte{'\n'}
)

// imageStreamStringState tracks, across the chunks and data lines of one
// event, the JSON string the relay is reading, so that a long string value
// can be elided without parsing the event.
type imageStreamStringState struct {
	// inString reports that the next data byte is inside a JSON string.
	inString bool
	// escaped reports that the previous string byte was a backslash, so the
	// next byte, even a quote, is string content.
	escaped bool
	// eliding reports that the current string exceeded imageStreamStringLimit
	// and its content is being dropped.
	eliding bool
	// invalid reports that the current string's content is not valid JSON
	// string content: a raw control byte (such as the newline an SSE join of
	// two data lines puts there), an unknown escape, or a \u escape without
	// four hex digits.
	invalid bool
	// hexLeft counts the hex digits still expected by an open \u escape.
	hexLeft int
	// start is the offset in the event buffer where the current string's
	// content begins.
	start int
	// length counts the content bytes of the current string seen so far.
	length int
	// elided counts the strings of the event whose content was dropped.
	elided int
}

// appendData keeps the billing-relevant part of p for the current event. It
// follows the JSON string state incrementally, so p may end anywhere (inside
// a string, after a backslash, between data lines), and drops the content of
// any string longer than imageStreamStringLimit while keeping its quotes. The
// retained bytes stay within imageStreamEventLimit; an event whose structure
// does not fit is marked overflowed, which makes its receipt unreadable.
// Parameters: p is data-line payload, or the newline joining two data lines.
// Returns: none.
func (r *imageStreamRelay) appendData(p []byte) {
	for len(p) > 0 && !r.overflow {
		if r.str.inString {
			p = r.scanString(p)
			continue
		}
		quote := bytes.IndexByte(p, '"')
		if quote < 0 {
			r.retain(p)
			return
		}
		r.retain(p[:quote+1])
		r.str = imageStreamStringState{inString: true, start: r.data.Len(), elided: r.str.elided}
		p = p[quote+1:]
	}
}

// scanString consumes the content of the open JSON string from p up to and
// including its closing quote. It scans with bytes.IndexByte for the next
// quote (found once and reused until an escape consumes it) and the next
// backslash before it, so base64 content is skipped without a per-byte loop
// and many escapes stay linear; only the bytes of an escape are checked one
// by one. A quote that cuts a \u escape short closes the string, as it does
// for a JSON decoder, and marks it invalid. Parameters: p is data inside the
// open string. Returns: the bytes after the closing quote, or nil when p ends
// first.
func (r *imageStreamRelay) scanString(p []byte) []byte {
	quote := bytes.IndexByte(p, '"')
	if quote < 0 {
		quote = len(p)
	}
	for i := 0; i < len(p) && !r.overflow; {
		if r.str.escaped || r.str.hexLeft > 0 {
			if !r.str.escaped && p[i] == '"' {
				r.str.invalid, r.str.hexLeft = true, 0
				continue // the quote closes the string below
			}
			r.escapeByte(p[i])
			r.stringContent(p[i : i+1])
			i++
			if quote < i { // the escaped byte was the quote; find the next one
				if next := bytes.IndexByte(p[i:], '"'); next < 0 {
					quote = len(p)
				} else {
					quote = i + next
				}
			}
			continue
		}
		if backslash := bytes.IndexByte(p[i:quote], '\\'); backslash >= 0 {
			r.stringContent(p[i : i+backslash+1])
			r.str.escaped = true
			i += backslash + 1
			continue
		}
		r.stringContent(p[i:quote])
		if quote == len(p) {
			return nil
		}
		r.closeString()
		return p[quote+1:]
	}
	return nil
}

// escapeByte checks one byte of an open escape against the JSON grammar: the
// byte after a backslash must name a known escape, and a \u escape needs four
// hex digits. A violation marks the string invalid. Parameters: b is the
// byte after a backslash, or a byte a \u escape still expects. Returns: none.
func (r *imageStreamRelay) escapeByte(b byte) {
	if r.str.escaped {
		r.str.escaped = false
		switch b {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			r.str.hexLeft = 4
		default:
			r.str.invalid = true
		}
		return
	}
	r.str.hexLeft--
	if !isJSONHexDigit(b) {
		r.str.invalid, r.str.hexLeft = true, 0
	}
}

// isJSONHexDigit reports whether b is a hex digit of a JSON \u escape.
// Parameters: b is the byte to test. Returns: true for 0-9, a-f, and A-F.
func isJSONHexDigit(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

// hasJSONControlByte reports whether p holds a byte below 0x20, which JSON
// forbids raw inside a string. It tests eight bytes per step: subtracting
// 0x20 from each byte borrows into its high bit exactly when the byte is
// below 0x20 (and the byte's own high bit is clear), which keeps a
// multi-megabyte base64 string cheap to check. Parameters: p is raw string
// content. Returns: true when a control byte is present.
func hasJSONControlByte(p []byte) bool {
	const below, high = 0x2020202020202020, 0x8080808080808080
	i := 0
	for ; i+8 <= len(p); i += 8 {
		x := binary.LittleEndian.Uint64(p[i:])
		if (x-below)&^x&high != 0 {
			return true
		}
	}
	for ; i < len(p); i++ {
		if p[i] < 0x20 {
			return true
		}
	}
	return false
}

// stringContent records content bytes of the open string: it keeps them
// while the string is within imageStreamStringLimit and, once the string
// grows beyond it, removes what was kept and drops the rest. Parameters: p is
// raw string content. Returns: none.
func (r *imageStreamRelay) stringContent(p []byte) {
	if len(p) == 0 {
		return
	}
	r.str.length += len(p)
	if !r.str.invalid && hasJSONControlByte(p) {
		r.str.invalid = true
	}
	if r.str.eliding {
		return
	}
	if r.str.length > imageStreamStringLimit {
		r.str.eliding = true
		r.str.elided++
		r.data.Truncate(r.str.start)
		return
	}
	r.retain(p)
}

// closeString ends the open string in the retained text. An elided string
// whose content was invalid (a raw control byte such as the newline of a
// data-line join, an unknown escape, or a short \u escape) keeps a raw
// newline, so the event stays exactly as unreadable as the provider sent it
// instead of being repaired by the elision. Parameters: none. Returns: none.
func (r *imageStreamRelay) closeString() {
	if r.str.eliding && r.str.invalid {
		r.retain(imageStreamNewline)
	}
	r.retain(imageStreamQuote)
	r.str = imageStreamStringState{elided: r.str.elided}
}

// retain appends p to the event buffer within imageStreamEventLimit. Past the
// limit the event is marked overflowed and its buffer released at once, since
// an overflowed event is never read. Parameters: p is the bytes to keep.
// Returns: none.
func (r *imageStreamRelay) retain(p []byte) {
	if r.overflow {
		return
	}
	if r.data.Len()+len(p) > imageStreamEventLimit {
		r.overflow = true
		r.data = bytes.Buffer{}
		return
	}
	r.data.Write(p)
}

// resetEvent prepares the relay for the next event after dispatch. A buffer
// grown beyond imageStreamRetainedCap is released rather than reset, so one
// large event does not pin its memory for the rest of the stream.
// Parameters: none. Returns: none.
func (r *imageStreamRelay) resetEvent() {
	if r.data.Cap() > imageStreamRetainedCap {
		r.data = bytes.Buffer{}
	} else {
		r.data.Reset()
	}
	r.overflow, r.pending = false, false
	r.str = imageStreamStringState{}
}
