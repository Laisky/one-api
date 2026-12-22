package cloudflare

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
)

// contentMember is how a Chat chunk names its text.
var contentMember = []byte(`"content":`)

// streamTextBody reads a Workers AI event stream and restores text that the provider wrote
// as another JSON value. Workers AI decodes a piece of text that happens to be valid JSON,
// so "21" arrives as the number 21 and "[]" as a list, and a reader of text would lose it.
type streamTextBody struct {
	source io.Closer
	lines  *bufio.Reader
	// pending is the undelivered rest of the current line.
	pending []byte
	// inLongLine states that the current line is longer than the buffer. Such a line is
	// passed on unchanged, because a delta of this kind is always short.
	inLongLine bool
	// err is the final error of the provider's body, delivered unchanged because readers
	// compare it with io.EOF.
	err error
}

// restoreStreamText makes the event stream of response deliver every text delta as a
// string. Other answers do not change. Parameters: response is the provider's answer or
// nil. It returns nothing.
func restoreStreamText(response *http.Response) {
	if response == nil || response.Body == nil || response.StatusCode != http.StatusOK ||
		!strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream") {
		return
	}
	response.Body = &streamTextBody{source: response.Body, lines: bufio.NewReaderSize(response.Body, 16<<10)}
}

// Read delivers at most one line of the stream, so that an event is never held back.
// Parameters: target is the caller's buffer. Returns: the bytes written and the error of
// the provider's body.
func (b *streamTextBody) Read(target []byte) (int, error) {
	if len(target) == 0 {
		return 0, nil
	}
	for len(b.pending) == 0 {
		if b.err != nil {
			return 0, b.err
		}
		line, err := b.lines.ReadSlice('\n')
		if tooLong := errors.Is(err, bufio.ErrBufferFull); tooLong || b.inLongLine {
			b.inLongLine, b.pending = tooLong, line
			if !tooLong {
				b.err = err
			}
			continue
		}
		b.pending, b.err = stringDeltas(line), err
	}
	n := copy(target, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

// Close closes the provider's body. It takes no parameters and returns its error.
func (b *streamTextBody) Close() error {
	return errors.WithStack(b.source.Close())
}

// stringDeltas rewrites the text deltas of one event line. Parameters: line is the raw
// line. Returns: line itself unless a delta has a content that is neither a string, null
// nor a list of content parts. A line that is not a Chat chunk stays as it is, and its
// reader reports what is wrong with it.
func stringDeltas(line []byte) []byte {
	payload, isData := bytes.CutPrefix(line, []byte("data:"))
	if !isData || !mayHoldDecodedText(payload) {
		return line
	}
	var chunk, choice, delta map[string]json.RawMessage
	var choices []json.RawMessage
	if json.Unmarshal(payload, &chunk) != nil || json.Unmarshal(chunk["choices"], &choices) != nil {
		return line
	}
	changed := false
	for i := range choices {
		choice, delta = nil, nil
		if json.Unmarshal(choices[i], &choice) != nil || json.Unmarshal(choice["delta"], &delta) != nil || !isDecodedText(delta["content"]) {
			continue
		}
		text, err := json.Marshal(string(delta["content"]))
		if err != nil {
			return line
		}
		delta["content"] = text
		if choice["delta"], err = json.Marshal(delta); err != nil {
			return line
		}
		if choices[i], err = json.Marshal(choice); err != nil {
			return line
		}
		changed = true
	}
	if !changed {
		return line
	}
	restored, err := json.Marshal(choices)
	if err != nil {
		return line
	}
	chunk["choices"] = restored
	if restored, err = json.Marshal(chunk); err != nil {
		return line
	}
	ending := line[len(bytes.TrimRight(line, "\r\n")):]
	return slices.Concat([]byte("data: "), restored, ending)
}

// mayHoldDecodedText tells cheaply whether payload has a content member that is neither a
// string nor null. Parameters: payload is the raw JSON of an event.
func mayHoldDecodedText(payload []byte) bool {
	for {
		_, rest, found := bytes.Cut(payload, contentMember)
		if !found {
			return false
		}
		if payload = bytes.TrimLeft(rest, " \t"); len(payload) > 0 && payload[0] != '"' && payload[0] != 'n' {
			return true
		}
	}
}

// isDecodedText reports whether content is text that the provider decoded. Parameters:
// content is the raw member or nil. Returns: false for a string, null and a list of
// content parts, which Chat defines.
func isDecodedText(content json.RawMessage) bool {
	if len(content) == 0 || content[0] == '"' || content[0] == 'n' {
		return false
	}
	var parts []struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(content, &parts) != nil || len(parts) == 0 || parts[0].Type == ""
}
