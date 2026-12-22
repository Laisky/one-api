package realtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/Laisky/errors/v2"
	"github.com/google/uuid"
)

const (
	// ReasonUnacknowledgedResponse names the estimate for a requested response that the
	// provider neither started nor refused.
	ReasonUnacknowledgedResponse = "unacknowledged_response"

	// maxEventIDBytes is the longest event ID providers accept.
	maxEventIDBytes = 512
)

// Unsettled counts the responses of a finished session that have no final usage.
type Unsettled struct {
	// Acknowledged responses were started by the provider and never reported.
	// Unacknowledged ones were requested and neither started nor refused.
	Acknowledged, Unacknowledged int
}

// SessionEnd describes what the gateway knows about the end of a session.
type SessionEnd struct {
	// Orderly means that the provider ended the session itself with a close frame, so it
	// said everything it had to say and starts nothing afterwards.
	Orderly bool
	// Proved means that the provider confirmed to have read every earlier frame, so an
	// event it did not send before that is not missing.
	Proved bool
}

// callerEventID is the event ID that a caller gave to a request.
type callerEventID struct {
	// private is the gateway's ID that the provider saw instead, and original the JSON
	// value that the caller sent.
	private  string
	original json.RawMessage
}

// responseRequest is one response that was asked for and not answered yet.
type responseRequest struct {
	// id is the event ID that names the request in a refusal; empty when it has none.
	id string
	// detected marks a turn that the provider's voice detection ended, not the caller.
	detected bool
	// followed means that a later caller event may be what an unnamed error is about.
	followed bool
}

// responseState is how far a response that the provider named has come.
type responseState int

const (
	// responseRunning has started, responseUnreported ended without usage and
	// responseReported ended with it. The zero value is a response never seen.
	responseRunning responseState = iota + 1
	responseUnreported
	responseReported
)

// turnDetection is what a session's voice detection does.
type turnDetection struct {
	// enabled commits turns by itself, responds starts a response for each of them and
	// interrupts does so while another response runs.
	enabled, responds, interrupts bool
}

// ResponseTracker follows the responses that a Realtime session may be running, from
// their request to their end. A provider sends no usage for a response that it had no
// chance to acknowledge, so without this record a session that breaks off at that moment
// would look idle. All methods are safe for concurrent use.
type ResponseTracker struct {
	mu            sync.Mutex
	transcription bool
	prefix        string
	sequence      int
	// named holds the latest replaced event IDs, oldest first.
	named []callerEventID

	// requests wait for an acknowledgement, oldest first. responses holds the state of
	// each response the provider named, active counts the running ones and unnamed those
	// that ended without an ID and without usage.
	requests  []*responseRequest
	responses map[string]responseState
	active    int
	unnamed   int

	// detection is the confirmed setting and pending one the caller asked for.
	detection, pending turnDetection
	// transcribes means that a committed turn is transcribed for a price.
	transcribes bool
	// commits counts the caller's unanswered commits, and speech is set while audio was
	// forwarded since the last finished turn.
	commits int
	speech  bool
}

// NewResponseTracker starts following one session. Parameters: transcription marks a
// session that only transcribes, in which a turn costs money without a response.
// Returns: the tracker. Voice detection counts as active until the provider says
// otherwise, because that is the documented default.
func NewResponseTracker(transcription bool) *ResponseTracker {
	return &ResponseTracker{transcription: transcription, transcribes: transcription,
		prefix:    "oneapi_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "_",
		responses: make(map[string]responseState),
		detection: turnDetection{enabled: true, responds: true, interrupts: true}}
}

// ObserveClient records one caller event right before it is written to the provider. A
// response.create gets an event ID of the gateway, so that a refusal can be told from an
// error about something else, even when the caller gives several events the same ID;
// Restore hides it from the caller again.
// Parameters: message is the event. Returns: the event to write, a function that takes
// the record back because the write failed, and ErrLedgerLimit when too many responses
// are unanswered, in which case the event must not be written.
func (t *ResponseTracker) ObserveClient(message []byte) ([]byte, func(), error) {
	var event map[string]json.RawMessage
	if err := json.Unmarshal(message, &event); err != nil {
		// The provider cannot read it either and starts nothing.
		return message, func() {}, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch jsonText(event["type"]) {
	case "response.create":
		return t.request(message, event)
	case "input_audio_buffer.append":
		if t.speech {
			return message, func() {}, nil
		}
		t.speech = true
		return message, t.undo(func() { t.speech = false }), nil
	case "input_audio_buffer.commit":
		t.commits++
		t.follow()
		return message, t.undo(func() { t.commits = max(0, t.commits-1) }), nil
	case "session.update", "transcription_session.update":
		if detection, named := sessionTurnDetection(event["session"]); named && detection.enabled {
			t.pending = detection
		}
	}
	t.follow()
	return message, func() {}, nil
}

// request records one response.create. The caller holds t.mu. Parameters: message is the
// event and event its decoded form. Returns: see ObserveClient.
func (t *ResponseTracker) request(message []byte, event map[string]json.RawMessage) ([]byte, func(), error) {
	if len(t.requests) >= MaxPendingResponses {
		return nil, nil, errors.WithStack(ErrLedgerLimit)
	}
	t.sequence++
	request := &responseRequest{id: fmt.Sprintf("%s%d", t.prefix, t.sequence)}
	original, named := event["event_id"]
	private := json.RawMessage(`"` + request.id + `"`)
	if !named {
		start := bytes.IndexByte(message, '{') + 1
		message = slices.Concat(message[:start], []byte(`"event_id":`), private, []byte(","), message[start:])
	} else if replaced, ok := replaceEventID(event, private); ok {
		message = replaced
		if len(t.named) >= MaxPendingResponses {
			t.named = t.named[1:]
		}
		t.named = append(t.named, callerEventID{private: request.id, original: original})
	} else {
		// The provider refuses an unusable ID and cannot name the event.
		request.id = ""
	}
	t.requests = append(t.requests, request)
	return message, t.undo(func() {
		t.requests = slices.DeleteFunc(t.requests, func(r *responseRequest) bool { return r == request })
	}), nil
}

// replaceEventID gives an event another ID. Parameters: event is the decoded event, which
// is modified and whose ID must be null or a text that providers accept, and id the new
// JSON value. Returns: the encoded event and whether the ID could be replaced.
func replaceEventID(event map[string]json.RawMessage, id json.RawMessage) ([]byte, bool) {
	original := event["event_id"]
	if text := jsonText(original); !bytes.Equal(original, []byte("null")) && (text == "" || len(text) > maxEventIDBytes) {
		return nil, false
	}
	event["event_id"] = id
	message, err := json.Marshal(event)
	return message, err == nil
}

// undo returns a function that runs revert under the lock. Parameters: revert takes one
// record back.
func (t *ResponseTracker) undo(revert func()) func() {
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		revert()
	}
}

// follow marks every open request as followed by another event. The caller holds t.mu.
func (t *ResponseTracker) follow() {
	for _, request := range t.requests {
		request.followed = true
	}
}

// ObserveServer records one provider event. Parameters: message is the event. Returns:
// none; an unreadable event acknowledges nothing.
func (t *ResponseTracker) ObserveServer(message []byte) {
	var event struct {
		Type     string          `json:"type"`
		Session  json.RawMessage `json:"session"`
		Error    json.RawMessage `json:"error"`
		Response struct {
			ID     string          `json:"id"`
			Status string          `json:"status"`
			Usage  json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(message, &event) != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch event.Type {
	case "session.created", "session.updated", "transcription_session.created", "transcription_session.updated":
		if detection, named := sessionTurnDetection(event.Session); named {
			t.detection = detection
		}
		if transcribes, named := sessionTranscribes(event.Session); named {
			t.transcribes = t.transcription || transcribes
		}
		if strings.HasSuffix(event.Type, ".updated") {
			t.pending = turnDetection{}
		}
	case "input_audio_buffer.committed":
		if t.transcription {
			t.speech = false
		}
		if t.commits > 0 {
			// The caller committed this turn, which starts no response by itself.
			t.commits--
			return
		}
		t.detected()
	case "input_audio_buffer.timeout_triggered":
		t.detected()
	case "response.created", "response.cancelled":
		if id := event.Response.ID; id != "" && t.responses[id] == 0 {
			t.answered()
			t.responses[id] = responseRunning
			t.active++
		}
	case "response.done":
		t.finished(event.Response.ID, usageReported(event.Response.Usage, event.Response.Status))
	case "error":
		t.refused(event.Error)
	}
}

// finished records the end of a response. The caller holds t.mu. Parameters: id names the
// response, empty when the provider did not, and reported tells whether it stated usage.
func (t *ResponseTracker) finished(id string, reported bool) {
	t.speech = false
	state := t.responses[id]
	if state == 0 {
		// Not every provider announces a response before it ends.
		t.answered()
	} else if state == responseRunning {
		t.active--
	}
	switch {
	case id == "" && !reported:
		t.unnamed++
	case id == "" || state == responseReported:
	case reported:
		t.responses[id] = responseReported
	default:
		t.responses[id] = responseUnreported
	}
}

// detected records the end of a turn that the provider found itself. The newest turn
// replaces an older one, which it interrupted. The caller holds t.mu.
func (t *ResponseTracker) detected() {
	if t.transcription || !(t.detection.responds || t.pending.responds) {
		return
	}
	if !t.detection.interrupts && t.active > 0 {
		return // documented: no response is created while another one runs
	}
	t.requests = slices.DeleteFunc(t.requests, func(r *responseRequest) bool { return r.detected })
	t.requests = append(t.requests, &responseRequest{detected: true})
}

// answered takes the oldest request off the list, because a response names no request.
// The caller holds t.mu.
func (t *ResponseTracker) answered() {
	if len(t.requests) > 0 {
		t.requests = t.requests[1:]
	}
}

// refused removes the request that an error is about. An error that names an event is
// about that event alone. One that names none refuses the oldest caller request if it
// says so, or if its provider never names events and nothing else was sent since.
// The caller holds t.mu. Parameters: raw is the error object.
func (t *ResponseTracker) refused(raw json.RawMessage) {
	var detail map[string]json.RawMessage
	if json.Unmarshal(raw, &detail) != nil {
		return
	}
	id, code, param := jsonText(detail["event_id"]), jsonText(detail["code"]), jsonText(detail["param"])
	if strings.HasPrefix(code, "input_audio_buffer_commit") {
		t.commits = max(0, t.commits-1)
	}
	if id != "" {
		t.requests = slices.DeleteFunc(t.requests, func(r *responseRequest) bool { return r.id == id })
		return
	}
	_, names := detail["event_id"]
	about := code == "conversation_already_has_active_response" || param == "response" || strings.HasPrefix(param, "response.")
	if i := slices.IndexFunc(t.requests, func(r *responseRequest) bool { return !r.detected }); i >= 0 && (about || !names && !t.requests[i].followed) {
		t.requests = slices.Delete(t.requests, i, i+1)
	}
}

// Restore removes the gateway's own event IDs from a provider event, so that the caller
// sees the error it would have received without them. Parameters: message is the event.
// Returns: message, or a copy in which each such ID is the caller's own one, or null when
// the caller sent none. An ID that a text quotes stays, because it is no JSON value there.
func (t *ResponseTracker) Restore(message []byte) []byte {
	own := []byte(`"` + t.prefix)
	for from := 0; ; {
		start := bytes.Index(message[from:], own)
		if start < 0 {
			return message
		}
		start += from
		length := bytes.IndexByte(message[start+1:], '"')
		if length < 0 {
			return message
		}
		end := start + length + 2
		if start > 0 && message[start-1] == '\\' {
			from = end
			continue
		}
		original := t.original(string(message[start+1 : end-1]))
		message = slices.Concat(message[:start], original, message[end:])
		from = start + len(original)
	}
}

// original returns the event ID that a caller gave to a request. Parameters: private is
// the gateway's ID of the request. Returns: the JSON value, null when there was none.
func (t *ResponseTracker) original(private string) json.RawMessage {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, id := range t.named {
		if id.private == private {
			return id.original
		}
	}
	return json.RawMessage("null")
}

// Open reports whether the provider still owes an answer about a response or a committed
// turn. It takes no parameters.
func (t *ResponseTracker) Open() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.requests) > 0 || t.active > 0 || (t.transcribes && t.commits > 0)
}

// Doubtful reports whether Finish could find anything if the session ended now without
// another word from the provider. It takes no parameters.
func (t *ResponseTracker) Doubtful() bool {
	return t.Open() || t.assumed(SessionEnd{}) > 0
}

// Cancels returns the caller events that stop everything the session may be running, so
// that the provider reports its usage soon. It takes no parameters.
func (t *ResponseTracker) Cancels() [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	var events [][]byte
	if len(t.requests) > 0 {
		events = append(events, []byte(`{"type":"response.cancel"}`))
	}
	for id, state := range t.responses {
		if state != responseRunning {
			continue
		}
		if event, err := json.Marshal(map[string]string{"type": "response.cancel", "response_id": id}); err == nil {
			events = append(events, event)
		}
	}
	t.follow()
	return events
}

// Finish returns the responses without final usage. Parameters: end describes how the
// session ended. A response that the provider had no chance to start is not counted: one
// it refused, one it did not start before it ended the session in an orderly way, or one
// whose request was never written.
func (t *ResponseTracker) Finish(end SessionEnd) Unsettled {
	assumed := t.assumed(end)
	t.mu.Lock()
	defer t.mu.Unlock()
	result := Unsettled{Acknowledged: t.unnamed, Unacknowledged: len(t.requests) + assumed}
	for _, state := range t.responses {
		if state != responseReported {
			result.Acknowledged++
		}
	}
	if end.Orderly {
		result.Unacknowledged = 0
	}
	return result
}

// assumed returns 1 when nothing is known to be open but a turn may have started unseen:
// a committed one that would be transcribed, or one that voice detection may have ended
// in the audio since the last finished turn. Parameters: end describes the session's end;
// a provider that proved to have sent everything leaves no such doubt.
func (t *ResponseTracker) assumed(end SessionEnd) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.requests) > 0 || t.active > 0 {
		return 0
	}
	starts := t.detection.responds || t.pending.responds
	if t.transcription {
		starts = t.detection.enabled || t.pending.enabled
	}
	if (t.transcribes && t.commits > 0) || (t.speech && starts && !end.Proved) {
		return 1
	}
	return 0
}

// sessionTurnDetection reads the voice detection of a session object in the current or
// the earlier layout. Parameters: raw is the object. Returns: the setting and whether the
// object names one; null switches it off, and responses are on unless it says otherwise.
func sessionTurnDetection(raw json.RawMessage) (turnDetection, bool) {
	var session struct {
		Legacy json.RawMessage `json:"turn_detection"`
		Audio  struct {
			Input struct {
				Current json.RawMessage `json:"turn_detection"`
			} `json:"input"`
		} `json:"audio"`
	}
	if json.Unmarshal(raw, &session) != nil {
		return turnDetection{}, false
	}
	selected := session.Audio.Input.Current
	if len(selected) == 0 {
		selected = session.Legacy
	}
	if len(selected) == 0 {
		return turnDetection{}, false
	}
	var setting *struct {
		Type       string `json:"type"`
		Responds   *bool  `json:"create_response"`
		Interrupts *bool  `json:"interrupt_response"`
	}
	if json.Unmarshal(selected, &setting) != nil {
		return turnDetection{}, false
	}
	if setting == nil || setting.Type == "none" || setting.Type == "client_vad" {
		return turnDetection{}, true
	}
	return turnDetection{enabled: true, responds: setting.Responds == nil || *setting.Responds,
		interrupts: setting.Interrupts == nil || *setting.Interrupts}, true
}

// sessionTranscribes reads whether a session object selects an input transcription model.
// Parameters: raw is the object. Returns: the answer and whether the object names one.
func sessionTranscribes(raw json.RawMessage) (bool, bool) {
	var session struct {
		Legacy json.RawMessage `json:"input_audio_transcription"`
		Audio  struct {
			Input struct {
				Current json.RawMessage `json:"transcription"`
			} `json:"input"`
		} `json:"audio"`
	}
	if json.Unmarshal(raw, &session) != nil {
		return false, false
	}
	selected := session.Audio.Input.Current
	if len(selected) == 0 {
		selected = session.Legacy
	}
	return len(selected) > 0 && !bytes.Equal(selected, []byte("null")), len(selected) > 0
}

// usageReported reports whether a finished response states what it used. Zero tokens for
// a completed response state nothing, because its input alone is not empty. Parameters:
// raw is the usage object and status the response's final status.
func usageReported(raw json.RawMessage, status string) bool {
	var usage *struct {
		Input  float64 `json:"input_tokens"`
		Output float64 `json:"output_tokens"`
	}
	if json.Unmarshal(raw, &usage) != nil || usage == nil {
		return false
	}
	return usage.Input+usage.Output > 0 || (status != "" && status != "completed")
}

// jsonText returns the string that raw encodes, or an empty one. Parameters: raw is one
// JSON value.
func jsonText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}
