package realtime

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
)

const (
	// ReasonUnobservedResponse names the estimate for responses that may have run while
	// the gateway was not connected to a call.
	ReasonUnobservedResponse = "unobserved_response"

	// maxUnobservedResponses bounds the assumed responses of one call.
	maxUnobservedResponses = MaxPendingResponses
)

// pricedOutputItems are the kinds of conversation items whose whole price is in the token
// counts of a response. The provider bills nothing else for them.
var pricedOutputItems = []string{"message", "function_call", "function_call_output", "mcp_call", "mcp_list_tools",
	"mcp_approval_request", "mcp_approval_response"}

// CallOptions describe the accounting of one call.
type CallOptions struct {
	// Transcription marks a call that only transcribes, and PerSecond one whose model is
	// billed by the duration of its audio.
	Transcription, PerSecond bool
	// Model is the upstream model of the call.
	Model string
	// Dearer returns the one of two transcription models under which a receipt costs more.
	Dearer func(record Record, a, b string) string
}

// CallProgress tells what one provider event changed.
type CallProgress struct {
	// Changed reports a receipt, an accounting error or a session, which must be funded
	// and stored at once. Everything else may wait for the next periodic write, because a
	// crash in between leaves an unobserved period that is charged anyway.
	Changed bool
	// Confirmed reports the state of the session: the provider serves this connection.
	Confirmed bool
	// Probe asks for the state of the session. The caller of a WebRTC call can change the
	// transcription model on its data channel, and no document says that the provider
	// tells other connections about it.
	Probe bool
}

// CallLedger is the evidence of one Realtime call whose media bypasses the gateway. The
// gateway sees only the provider's events, and only while it is connected. The ledger
// therefore also keeps what may have happened unseen, and it can be stored and restored
// so that another instance continues it. It is not safe for concurrent use.
type CallLedger struct {
	ledger  *Ledger
	options CallOptions
	state   callState
	// probes counts unanswered requests for the session state. broadcast is set once the
	// provider reported a change that this connection did not ask for, which proves that
	// no change stays hidden while the gateway is connected.
	probes    int
	broadcast bool
}

// callState is the durable form of a CallLedger. It holds counts, model names and opaque
// provider IDs, never transcripts, audio, SDP or credentials.
type callState struct {
	// Transcription and PerSecond are documented on CallOptions.
	Transcription bool     `json:"transcription,omitempty"`
	PerSecond     bool     `json:"per_second,omitempty"`
	Records       []Record `json:"records,omitempty"`
	Issues        []string `json:"issues,omitempty"`
	Seen          []string `json:"seen,omitempty"`
	// Items maps an audio item to its transcription model and Doubts to another model
	// that may have transcribed it.
	Items  map[string]string `json:"items,omitempty"`
	Doubts map[string]string `json:"doubts,omitempty"`
	// Responses and Transcriptions have started and lack their final usage.
	Responses      []string `json:"responses,omitempty"`
	Transcriptions []string `json:"transcriptions,omitempty"`
	Gap            bool     `json:"gap,omitempty"`
	Stopped        bool     `json:"stopped,omitempty"`
	Transcriber    string   `json:"transcriber,omitempty"`

	// Unconfirmed are the items since the provider last stated the session. The value is
	// the index of the item's receipt, or -1 without one.
	Unconfirmed map[string]int `json:"unconfirmed,omitempty"`
	// Interrupted are responses that ran when the connection broke, so their final usage
	// may have been missed.
	Interrupted map[string]bool `json:"interrupted,omitempty"`
	// Unobserved counts the responses assumed for unobserved periods and Blind is set
	// once there was such a period.
	Unobserved int  `json:"unobserved,omitempty"`
	Blind      bool `json:"blind,omitempty"`
	// Awaiting is set while the provider may be about to answer a turn that it detected.
	// Covered is set instead once an assumed response stands for that answer.
	Awaiting bool `json:"awaiting,omitempty"`
	Covered  bool `json:"covered,omitempty"`
	// Silent is set when voice detection starts no response by itself, and Manual when
	// there is no voice detection at all.
	Silent bool `json:"silent,omitempty"`
	Manual bool `json:"manual,omitempty"`
	// Unpriced names a hosted tool of the session, whose use has no token price.
	Unpriced  string `json:"unpriced,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	// Carried is documented on Carry.
	Carried int64 `json:"carried,omitempty"`

	// The remaining fields measure a call that is billed by audio duration: StartedMs is
	// its start, CommittedMs its last commit and Audio the seconds before the commit of
	// each item that lacks a receipt.
	StartedMs   int64              `json:"started_ms,omitempty"`
	CommittedMs int64              `json:"committed_ms,omitempty"`
	Audio       map[string]float64 `json:"audio,omitempty"`
}

// NewCallLedger returns the evidence of a new call. Parameters: options describe the call
// and start is the earliest instant at which it can carry audio.
func NewCallLedger(options CallOptions, start time.Time) *CallLedger {
	l := &CallLedger{ledger: NewLedger(), options: options, state: callState{Transcription: options.Transcription,
		PerSecond: options.PerSecond, StartedMs: start.UnixMilli(), CommittedMs: start.UnixMilli()}}
	l.ledger.doubts, l.ledger.dearer = map[string]string{}, options.Dearer
	if options.Transcription {
		l.ledger.transcriptionModel = options.Model
	}
	l.repair()
	return l
}

// repair makes every map of the state writable. It takes no parameters.
func (l *CallLedger) repair() {
	if l.state.Unconfirmed == nil {
		l.state.Unconfirmed = map[string]int{}
	}
	if l.state.Interrupted == nil {
		l.state.Interrupted = map[string]bool{}
	}
	if l.state.Audio == nil {
		l.state.Audio = map[string]float64{}
	}
}

// callEvent is the part of a provider event that a CallLedger reads itself.
type callEvent struct {
	Type    string `json:"type"`
	ItemID  string `json:"item_id"`
	Session struct {
		ExpiresAt int64 `json:"expires_at"`
		Tools     []struct {
			Type string `json:"type"`
		} `json:"tools"`
	} `json:"session"`
	Item struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	} `json:"item"`
	Response struct {
		Output []struct {
			Type string `json:"type"`
		} `json:"output"`
	} `json:"response"`
}

// Observe records one provider event. Parameters: message is the event and now its
// arrival. Returns: what it changed and an accounting error; ErrLedgerLimit means that the
// call must end.
func (l *CallLedger) Observe(message []byte, now time.Time) (CallProgress, error) {
	records := len(l.ledger.Records)
	transcriber := l.ledger.transcriptionModel
	err := l.ledger.Observe(message)
	progress := CallProgress{Changed: err != nil || len(l.ledger.Records) != records}
	var event callEvent
	if json.Unmarshal(message, &event) != nil {
		// A member with an unexpected type hides none of the others.
		var kind struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(message, &kind)
		event = callEvent{Type: kind.Type}
	}
	switch event.Type {
	case "session.created", "session.updated", "transcription_session.created", "transcription_session.updated":
		progress.Confirmed, progress.Changed = true, true
		l.confirm(message, event, transcriber)
	case "input_audio_buffer.committed":
		l.commit(event.ItemID, now)
		progress.Probe = !l.broadcast
	case "input_audio_buffer.timeout_triggered":
		l.state.Awaiting = !l.state.Silent
	case "response.created", "response.done":
		l.state.Awaiting, l.state.Covered = false, false
		for _, item := range event.Response.Output {
			l.hosted(item.Type)
		}
	case "conversation.item.created", "conversation.item.added", "response.output_item.added", "response.output_item.done":
		l.hosted(event.Item.Type)
	case "conversation.item.input_audio_transcription.completed":
		if _, unconfirmed := l.state.Unconfirmed[event.ItemID]; unconfirmed && len(l.ledger.Records) > records {
			l.state.Unconfirmed[event.ItemID] = records
		}
		if _, pending := l.ledger.pendingTranscriptions[event.ItemID]; !pending {
			delete(l.state.Audio, event.ItemID)
			delete(l.ledger.doubts, event.ItemID)
		}
	case "conversation.item.input_audio_transcription.failed":
		delete(l.state.Audio, event.ItemID)
	}
	for id := range l.state.Interrupted {
		if _, pending := l.ledger.pendingResponses[id]; !pending {
			delete(l.state.Interrupted, id)
		}
	}
	return progress, err
}

// commit records the end of one audio turn. Parameters: item names its item and now is the
// arrival of the event. Returns: none.
func (l *CallLedger) commit(item string, now time.Time) {
	l.state.Awaiting = !l.state.Transcription && !l.state.Silent
	if !l.broadcast && item != "" {
		l.state.Unconfirmed[item] = -1
	}
	if l.state.PerSecond {
		l.state.Audio[item] += max(now.Sub(time.UnixMilli(l.state.CommittedMs)), 0).Seconds()
		l.state.CommittedMs = now.UnixMilli()
	}
}

// confirm applies the session that the provider states. If its transcription model differs
// from the last known one, every item since then may have used either, so it is charged as
// the dearer one. Parameters: message is the event, event its decoded form and previous
// the last known transcription model. Returns: none.
func (l *CallLedger) confirm(message []byte, event callEvent, previous string) {
	if strings.HasSuffix(event.Type, ".updated") {
		if l.probes > 0 {
			l.probes--
		} else {
			l.broadcast = true
		}
	}
	if current := l.ledger.transcriptionModel; current != previous && !l.broadcast && current != "" {
		for item, index := range l.state.Unconfirmed {
			if index >= 0 && index < len(l.ledger.Records) {
				record := &l.ledger.Records[index]
				record.Model = l.pick(*record, record.Model, current)
			} else {
				l.ledger.doubts[item] = current
			}
		}
	}
	clear(l.state.Unconfirmed)
	if event.Session.ExpiresAt > 0 {
		l.state.ExpiresAt = event.Session.ExpiresAt
	}
	for _, tool := range event.Session.Tools {
		if tool.Type != "" && tool.Type != "function" && tool.Type != "mcp" {
			l.state.Unpriced = boundedDiagnostic(tool.Type)
		}
	}
	var session struct {
		Session json.RawMessage `json:"session"`
	}
	if json.Unmarshal(message, &session) == nil {
		if detection, named := sessionTurnDetection(session.Session); named {
			l.state.Silent, l.state.Manual = !detection.responds, !detection.enabled
		}
	}
}

// pick returns the dearer of two models for a receipt. Parameters: record is the receipt
// and a and b are the models. Returns: a when nothing can compare them.
func (l *CallLedger) pick(record Record, a, b string) string {
	if l.options.Dearer == nil || a == b {
		return a
	}
	return l.options.Dearer(record, a, b)
}

// hosted remembers an output item that is not covered by token prices. Parameters: kind is
// the item type, empty when the event has none. Returns: none.
func (l *CallLedger) hosted(kind string) {
	if kind != "" && !slices.Contains(pricedOutputItems, kind) {
		l.state.Unpriced = boundedDiagnostic(kind)
	}
}

// Probing records that the gateway asks for the state of the session. Parameters: first
// marks the first question on a connection, to which no earlier one is still open.
// Returns: whether to send the question; one without an answer yet is not repeated.
func (l *CallLedger) Probing(first bool) bool {
	if l.probes > 0 && !first {
		return false
	}
	l.probes = 1
	return true
}

// Disconnected records that events may be missed from now on. It takes no parameters.
func (l *CallLedger) Disconnected() {
	l.probes, l.broadcast = 0, false
	for id := range l.ledger.pendingResponses {
		l.state.Interrupted[id] = true
	}
}

// AssumeResponses charges unobserved time. Parameters: count is the number of responses
// that it is assumed to have contained. Returns: none.
func (l *CallLedger) AssumeResponses(count int) {
	if count <= 0 {
		return
	}
	l.state.Covered = l.state.Covered || l.state.Awaiting
	l.state.Blind, l.state.Awaiting = true, false
	l.state.Unobserved = min(l.state.Unobserved+count, maxUnobservedResponses)
}

// ForgetResponses takes back assumed responses, because the call had already ended in the
// period that they were assumed for. The answer to a turn that was due before that period
// is owed again. Parameters: count is the number to take back. Returns: none.
func (l *CallLedger) ForgetResponses(count int) {
	if count > 0 && l.state.Covered {
		l.state.Awaiting, l.state.Covered = true, false
	}
	l.state.Unobserved = max(l.state.Unobserved-max(count, 0), 0)
	l.state.Blind = l.state.Unobserved > 0
}

// Unobserved returns the number of assumed responses. It takes no parameters.
func (l *CallLedger) Unobserved() int { return l.state.Unobserved }

// Carry adds the last known cost of a call whose evidence became unreadable, so that the
// new evidence can never make it cheaper. Parameters: quota is that cost. Returns: none.
func (l *CallLedger) Carry(quota int64) { l.state.Carried = max(l.state.Carried, quota) }

// Carried returns the cost added by Carry. It takes no parameters.
func (l *CallLedger) Carried() int64 { return l.state.Carried }

// Transcription reports whether the call only transcribes. It takes no parameters.
func (l *CallLedger) Transcription() bool { return l.state.Transcription }

// UnpricedTool names a hosted tool that this session can use or has used and that has no
// token price, or is empty. It takes no parameters.
func (l *CallLedger) UnpricedTool() string { return l.state.Unpriced }

// ExpiresAt returns when the provider ends the call, in Unix seconds, or zero when it did
// not say. It takes no parameters.
func (l *CallLedger) ExpiresAt() int64 { return l.state.ExpiresAt }

// Busy reports whether the provider still owes the final usage of something. It takes no
// parameters.
func (l *CallLedger) Busy() bool {
	return l.state.Awaiting || len(l.ledger.pendingResponses)+len(l.ledger.pendingTranscriptions) > 0
}

// Largest returns the receipt with the most tokens and whether there is one. It takes no
// parameters.
func (l *CallLedger) Largest() (Record, bool) {
	var largest Record
	for _, record := range l.ledger.Records {
		if !record.Duration && record.Tokens.Input+record.Tokens.Output > largest.Tokens.Input+largest.Tokens.Output {
			largest = record
		}
	}
	return largest, largest.Tokens.Input+largest.Tokens.Output > 0
}

// Final returns the call as it would be billed if it ended at end. A response that ran
// when the connection broke and never reported its usage counts like one that nobody saw,
// because no receipt contains it. Parameters: orderly means that the provider ended the
// session itself after everything it had to say. Returns: an independent ledger.
func (l *CallLedger) Final(end time.Time, orderly bool) *Ledger {
	source := l.ledger
	out := &Ledger{Records: slices.Clone(source.Records), Issues: slices.Clone(source.Issues), InputTokens: source.InputTokens,
		OutputTokens: source.OutputTokens, Unacknowledged: l.state.Unobserved, pendingResponses: map[string]struct{}{},
		pendingTranscriptions: source.pendingTranscriptions, unkeyedUsageGap: source.unkeyedUsageGap, stopped: source.stopped}
	for id := range source.pendingResponses {
		if l.state.Interrupted[id] {
			out.Unacknowledged++
		} else {
			out.pendingResponses[id] = struct{}{}
		}
	}
	if l.state.Awaiting && !orderly {
		out.Unacknowledged++
	}
	if l.state.Unpriced != "" {
		out.Unacknowledged++
		_ = out.issue("the session could use a hosted tool without a price")
	}
	if l.state.PerSecond {
		// The seconds below replace every estimate per response.
		out.Unacknowledged, out.unkeyedUsageGap = 0, false
		out.pendingResponses, out.pendingTranscriptions = nil, nil
		if seconds := l.uncovered(end); seconds > 0 {
			out.Records = append(out.Records, Record{Duration: true, Seconds: seconds, Estimate: EstimateUnreceiptedAudio})
		}
	}
	out.Finish()
	return out
}

// uncovered returns the audio of a call billed by duration that no receipt covers. A
// WebRTC or SIP call carries at most one second of audio per second. Parameters: end is
// the assumed end of the call.
func (l *CallLedger) uncovered(end time.Time) float64 {
	var seconds, receipted float64
	for _, item := range l.state.Audio {
		seconds += item
	}
	if NewTranscriptionMeter(l.options.Model).immediate && l.state.Manual {
		// The model transcribes audio on arrival and nothing commits it.
		seconds += end.Sub(time.UnixMilli(l.state.CommittedMs)).Seconds()
	}
	if l.state.Blind || l.ledger.unkeyedUsageGap || l.ledger.stopped {
		for _, record := range l.ledger.Records {
			receipted += record.Seconds
		}
		seconds = max(seconds, end.Sub(time.UnixMilli(l.state.StartedMs)).Seconds()-receipted)
	}
	return max(seconds, 0)
}

// Export returns the evidence for storage. It takes no parameters; RestoreCallLedger
// accepts the result.
func (l *CallLedger) Export() ([]byte, error) {
	state, source := l.state, l.ledger
	state.Records, state.Issues, state.Items, state.Doubts = source.Records, source.Issues, source.itemModels, source.doubts
	state.Seen = slices.Sorted(maps.Keys(source.seen))
	state.Responses = slices.Sorted(maps.Keys(source.pendingResponses))
	state.Transcriptions = slices.Sorted(maps.Keys(source.pendingTranscriptions))
	state.Gap, state.Stopped, state.Transcriber = source.unkeyedUsageGap, source.stopped, source.transcriptionModel
	raw, err := json.Marshal(state)
	return raw, errors.Wrap(err, "encode realtime call state")
}

// RestoreCallLedger rebuilds the evidence of a call from Export. Parameters: raw is the
// stored evidence, options and start describe the call, but stored evidence itself tells
// whether it only transcribes, how it is billed and when it started. Returns: the ledger,
// or an error for evidence that is invalid or too large, which must be settled
// conservatively and never as an empty call.
func RestoreCallLedger(raw []byte, options CallOptions, start time.Time) (*CallLedger, error) {
	l := NewCallLedger(options, start)
	if len(raw) == 0 {
		return l, nil
	}
	state := callState{}
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errors.Wrap(err, "decode realtime call state")
	}
	if len(state.Records) > MaxRecords || len(state.Issues) > MaxIssues || len(state.Items) > MaxItems || len(state.Seen) > 2*MaxRecords ||
		len(state.Responses) > MaxPendingResponses || len(state.Transcriptions) > MaxItems || len(state.Transcriber) > MaxModelBytes ||
		state.Unobserved < 0 || state.Unobserved > maxUnobservedResponses || state.Carried < 0 {
		return nil, errors.WithStack(ErrLedgerLimit)
	}
	target := l.ledger
	target.Issues, target.unkeyedUsageGap, target.stopped = state.Issues, state.Gap, state.Stopped
	for _, record := range state.Records {
		if err := record.Tokens.Validate(); err != nil {
			return nil, errors.Wrap(err, "restore realtime call receipt")
		}
		if !validLiveSeconds(record.Seconds) {
			return nil, errors.Wrap(ErrInvalidUsage, "restored realtime duration is invalid")
		}
		if err := target.appendRecord(record); err != nil {
			return nil, err
		}
	}
	target.transcriptionModel = state.Transcriber
	maps.Copy(target.itemModels, state.Items)
	maps.Copy(target.doubts, state.Doubts)
	for set, keys := range map[*map[string]struct{}][]string{&target.seen: state.Seen, &target.pendingResponses: state.Responses,
		&target.pendingTranscriptions: state.Transcriptions} {
		for _, key := range keys {
			(*set)[key] = struct{}{}
		}
	}
	// The ledger owns these now.
	state.Records, state.Issues, state.Seen, state.Items, state.Doubts = nil, nil, nil, nil, nil
	state.Responses, state.Transcriptions = nil, nil
	l.state = state
	l.repair()
	return l, nil
}
