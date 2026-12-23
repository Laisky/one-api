package model

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Laisky/one-api/common/sse"
)

const (
	// maxAnsweredModels bounds the model names kept from one answer.
	maxAnsweredModels = 8
	// maxAnsweredModelName bounds the length of a model name taken from a provider.
	maxAnsweredModelName = 256
	// maxAnswerServiceTier bounds the length of a tier name taken from a provider.
	maxAnswerServiceTier = 64
	// maxAnswerEvent bounds one buffered event of a stream. A longer event is not read: every
	// stream names its model in a short event first, and without a reported tier the
	// requested one is charged.
	maxAnswerEvent = 1 << 20
)

// answerRootKeys and answerNestedKeys are the members that name the model and the processing
// tier of an answer: at its root, and in the object that a Responses or a Claude stream event
// wraps. Gemini calls the model modelVersion.
var (
	answerRootKeys   = map[string]bool{"model": true, "modelVersion": true, "service_tier": true, "usage": true}
	answerNestedKeys = map[string]bool{"model": true, "service_tier": true, "usage": true}
)

// AnswerReader finds what a provider states about the price of its answer while the answer
// passes through: the models that worked on it and the processing tier. It keeps no other
// content and is not safe for concurrent use. The zero value detects the format from the
// first bytes.
type AnswerReader struct {
	// EventStream states that the answer is an event stream, whatever its first byte is.
	EventStream bool

	names    []string
	tier     string
	decided  bool
	document *responseReceiptScanner
	lines    sse.LineSplitter
	// seen is the member that named the last model. Most events only repeat it.
	seen []byte
}

// Observe reads the next bytes of the answer. Parameters: chunk is not retained.
func (r *AnswerReader) Observe(chunk []byte) {
	if !r.decided && !r.EventStream {
		trimmed := bytes.TrimSpace(chunk)
		if len(trimmed) == 0 {
			return
		}
		if trimmed[0] == '{' || trimmed[0] == '[' {
			r.document = newAnswerScanner()
		}
	}
	r.decided = true
	if r.document != nil {
		_, _ = r.document.Write(chunk)
		return
	}
	r.lines.Limit = maxAnswerEvent
	r.lines.Each(chunk, r.readEvent)
}

// Finish returns the distinct model names in the order the provider stated them, and the last
// processing tier that it reported, empty when it reported none. An answer that broke off
// still yields the names before that point.
func (r *AnswerReader) Finish() (models []string, serviceTier string) {
	if r.document != nil {
		r.collect(r.document)
	} else {
		r.lines.Finish(r.readEvent)
	}
	return slices.Clone(r.names), r.tier
}

// readEvent reads one line of a stream. Parameters: line is not retained.
func (r *AnswerReader) readEvent(line []byte) {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		return
	}
	members := bytes.Count(data, []byte(`"model"`)) + bytes.Count(data, []byte(`"modelVersion"`))
	repeated := members == 0 || (members == 1 && len(r.seen) > 0 && bytes.Contains(data, r.seen))
	if repeated && !bytes.Contains(data, []byte(`"service_tier"`)) {
		return
	}
	event := newAnswerScanner()
	_, _ = event.Write(data)
	known := len(r.names)
	r.collect(event)
	if len(r.names) > known || len(r.seen) == 0 {
		r.remember(data)
	}
}

// remember keeps the exact spelling of the member that named the newest model.
// Parameters: data is the event that named it.
func (r *AnswerReader) remember(data []byte) {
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

// collect reads the names and, from a complete object, the tier. Parameters: object is the
// scanner that read it, complete or not.
func (r *AnswerReader) collect(object *responseReceiptScanner) {
	for _, path := range []string{"model", "modelVersion", "response.model", "message.model"} {
		name := strings.TrimSpace(responseUsageString(object.fields[path]))
		if name != "" && len(name) <= maxAnsweredModelName && len(r.names) < maxAnsweredModels && !slices.Contains(r.names, name) {
			r.names = append(r.names, name)
		}
	}
	if !object.complete() {
		return
	}
	tier := strings.TrimSpace(statedServiceTier(object.fields, object == r.document))
	// "auto" only repeats the request.
	if tier != "" && len(tier) <= maxAnswerServiceTier && !strings.EqualFold(tier, "auto") {
		r.tier = tier
	}
}

// statedServiceTier returns the processing tier in the receipt members of an answer or event.
// A Responses event counts only when it carries usage, because the earlier lifecycle events
// echo the request. Parameters: fields are the members by path and document distinguishes a
// buffered answer, whose usage can state the tier, from an event.
func statedServiceTier(fields map[string]json.RawMessage, document bool) string {
	if tier := fields["response.service_tier"]; tier != nil {
		if usage := fields["response.usage"]; len(usage) == 0 || string(usage) == "null" {
			return ""
		}
		return responseUsageString(tier)
	}
	var usage struct {
		ServiceTier string `json:"service_tier"`
	}
	if document && json.Unmarshal(fields["usage"], &usage) == nil && usage.ServiceTier != "" {
		return usage.ServiceTier
	}
	return responseUsageString(fields["service_tier"])
}

// newAnswerScanner returns a scanner that keeps only the names of an object.
func newAnswerScanner() *responseReceiptScanner {
	scanner := newResponseReceiptScanner()
	scanner.rootKeys, scanner.nestedKeys = answerRootKeys, answerNestedKeys
	return scanner
}
