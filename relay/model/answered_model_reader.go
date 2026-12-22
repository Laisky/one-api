package model

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

const (
	// maxAnsweredModels bounds the model names kept from one answer.
	maxAnsweredModels = 8
	// maxAnsweredModelName bounds the length of a model name taken from a provider.
	maxAnsweredModelName = 256
	// maxAnsweredModelLine bounds one buffered event of a stream. A longer event is not
	// read: every stream names its model in a short event first.
	maxAnsweredModelLine = 1 << 20
)

// answeredModelKeys are the members that name the model of an answer: at its root, and in
// the object that a Responses or a Claude stream event wraps. Gemini calls it
// modelVersion.
var (
	answeredModelKeys       = map[string]bool{"model": true, "modelVersion": true}
	answeredModelNestedKeys = map[string]bool{"model": true}
)

// AnsweredModelReader finds the models that a provider names in its answer while the
// answer passes through. It keeps no other content and is not safe for concurrent use.
// The zero value detects the format from the first bytes.
type AnsweredModelReader struct {
	names []string
	// EventStream states that the answer is an event stream, whatever its first byte is.
	EventStream bool

	decided  bool
	document *responseReceiptScanner
	line     []byte
	skipping bool
	// seen is the member that named the last model. Most events only repeat it.
	seen []byte
}

// Observe reads the next bytes of the answer. Parameters: chunk is not retained.
func (r *AnsweredModelReader) Observe(chunk []byte) {
	if !r.decided && !r.EventStream {
		trimmed := bytes.TrimSpace(chunk)
		if len(trimmed) == 0 {
			return
		}
		if trimmed[0] == '{' || trimmed[0] == '[' {
			r.document = newAnsweredModelScanner()
		}
	}
	r.decided = true
	if r.document != nil {
		_, _ = r.document.Write(chunk)
		return
	}
	for len(chunk) > 0 {
		end := bytes.IndexByte(chunk, '\n')
		part := chunk
		if end >= 0 {
			part = chunk[:end]
		}
		if !r.skipping && len(r.line)+len(part) > maxAnsweredModelLine {
			r.line, r.skipping = r.line[:0], true
		}
		if !r.skipping {
			r.line = append(r.line, part...)
		}
		if end < 0 {
			return
		}
		r.consumeLine()
		chunk = chunk[end+1:]
	}
}

// Models returns the distinct names in the order the provider stated them. It takes no
// parameters. An answer that broke off still yields the names before that point.
func (r *AnsweredModelReader) Models() []string {
	if r.document != nil {
		r.collect(r.document)
	} else {
		r.consumeLine()
	}
	return slices.Clone(r.names)
}

// consumeLine reads the names in one event of a stream and releases the event.
func (r *AnsweredModelReader) consumeLine() {
	line := r.line
	r.line, r.skipping = r.line[:0], false
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		return
	}
	members := bytes.Count(data, []byte(`"model"`)) + bytes.Count(data, []byte(`"modelVersion"`))
	if members == 0 || (members == 1 && len(r.seen) > 0 && bytes.Contains(data, r.seen)) {
		return
	}
	event := newAnsweredModelScanner()
	_, _ = event.Write(data)
	known := len(r.names)
	r.collect(event)
	if len(r.names) > known || len(r.seen) == 0 {
		r.remember(data)
	}
}

// remember keeps the exact spelling of the member that named the newest model.
// Parameters: data is the event that named it.
func (r *AnsweredModelReader) remember(data []byte) {
	if len(r.names) == 0 {
		return
	}
	encoded, err := json.Marshal(r.names[len(r.names)-1])
	if err != nil {
		return // a string always encodes; without the shortcut every event is read
	}
	for _, colon := range []string{":", ": "} {
		member := append([]byte(`"model"`+colon), encoded...)
		if bytes.Contains(data, member) {
			r.seen = member
			return
		}
	}
}

// collect adds the names that a scanned object carries. Parameters: object is the
// scanner that read it, complete or not.
func (r *AnsweredModelReader) collect(object *responseReceiptScanner) {
	for _, path := range []string{"model", "modelVersion", "response.model", "message.model"} {
		var name string
		if json.Unmarshal(object.fields[path], &name) != nil {
			continue
		}
		name = strings.TrimSpace(name)
		if name != "" && len(name) <= maxAnsweredModelName && len(r.names) < maxAnsweredModels && !slices.Contains(r.names, name) {
			r.names = append(r.names, name)
		}
	}
}

// newAnsweredModelScanner returns a scanner that keeps only the model names of an object.
func newAnsweredModelScanner() *responseReceiptScanner {
	scanner := newResponseReceiptScanner()
	scanner.rootKeys, scanner.nestedKeys = answeredModelKeys, answeredModelNestedKeys
	return scanner
}
