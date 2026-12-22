package realtime

import (
	"encoding/json"
	"math"
	"strings"

	"github.com/Laisky/errors/v2"
)

// GPT-Live accounting bounds. Every retained key counts toward maxLiveKeys, and a
// ledger that reaches it stops the session. One record slot stays free for duration.
const (
	maxLiveKeys = MaxRecords - 1
	// maxLiveRestored bounds the keys of a restored ledger. A full ledger still accepts
	// the receipts of the work that runs while the session ends, so it exports more keys
	// than those that stopped it, but by far not twice as many.
	maxLiveRestored = 2 * MaxRecords
	// maxLiveRecentEvents bounds the replay window of decision event IDs. A
	// sideband replays only the preceding seconds.
	maxLiveRecentEvents = 512
	// maxLiveDecisionInput splits aggregated decision usage before a sum of many
	// small evaluations could reach a long-context price tier none of them is in.
	maxLiveDecisionInput = 128_000
	// LiveDecisionModel is the only model that runs GPT-Live Decisions.
	// https://developers.openai.com/api/docs/guides/decisions
	LiveDecisionModel = "gpt-6-luna"
)

// OpenAILiveCall describes one delegated Responses backend call, or the
// session's current backend settings when ID is empty.
type OpenAILiveCall struct {
	ID          string `json:"id,omitempty"`
	Model       string `json:"model,omitempty"`
	MaxOutput   int64  `json:"max_output,omitempty"`
	ServiceTier string `json:"service_tier,omitempty"`
}

// OpenAILiveProgress is what one observed frame changed. Records are newly
// accepted receipts, Started and Finished list backend calls whose work began
// or ended (with or without usage), and Closed is true once session.closed
// confirmed the final duration. WarmedUp is true when a changed backend
// configuration caused a hidden warm-up.
type OpenAILiveProgress struct {
	Records  []Record
	Started  []OpenAILiveCall
	Finished []string
	Closed   bool
	WarmedUp bool
}

// Changed reports whether the frame altered billable state worth persisting.
// It takes no parameters and returns true for any receipt or lifecycle change.
func (p OpenAILiveProgress) Changed() bool {
	return len(p.Records) > 0 || len(p.Started) > 0 || len(p.Finished) > 0 || p.Closed || p.WarmedUp
}

// OpenAILiveLedger collects the billable usage of one OpenAI GPT-Live session
// from trusted upstream frames only. The voice session is billed by duration:
// session.usage.updated and session.closed carry cumulative snapshots whose
// latest value replaces the previous one. Delegated Responses work is billed
// from the nested response.event receipts, once per response ID, under the
// backend model; Decisions are billed from decision.event receipts, once per
// event. It is single-writer: callers serialize every method.
// Sources (verified 2026-12-22):
//   - https://developers.openai.com/api/reference/resources/live/primary-websocket
//   - https://developers.openai.com/api/docs/guides/voice-latency-cost?api=live
//   - https://developers.openai.com/api/docs/guides/live-delegation
type OpenAILiveLedger struct {
	state   openAILiveState
	seen    map[string]struct{}
	calls   map[string]*liveCallState
	recent  map[string]struct{}
	stopped bool
}

// liveCallState is one unfinished backend call with its observed hosted tools.
type liveCallState struct {
	OpenAILiveCall
	Tools map[string]int64    `json:"tools,omitempty"`
	Items map[string]struct{} `json:"items,omitempty"`
}

// openAILiveUsage is the GPT-Live SessionUsage object.
type openAILiveUsage struct {
	Seconds *float64 `json:"seconds"`
	Active  *float64 `json:"active_seconds"`
	Paused  *float64 `json:"paused_seconds"`
}

// NewOpenAILiveLedger returns an empty collector. Parameters: none. Returns: a
// ledger for which a session that never starts and sends no usage has no charge.
func NewOpenAILiveLedger() *OpenAILiveLedger {
	return &OpenAILiveLedger{seen: map[string]struct{}{}, calls: map[string]*liveCallState{}, recent: map[string]struct{}{}}
}

// SetVideo marks the session as carrying video input. The provider reports no
// video duration, so every active second then carries the video surcharge.
// Parameters: video is whether the SDP answer accepted video. Returns: none.
func (l *OpenAILiveLedger) SetVideo(video bool) { l.state.Video = video }

// SetStarted records that the provider confirmed the session outside the event
// stream (a successful creation response). Parameters: none. Returns: none.
func (l *OpenAILiveLedger) SetStarted() { l.state.Started = true }

// SetBackend records the admitted session backend settings used until the
// provider acknowledges its own. Parameters: call holds the settings. Returns:
// none.
func (l *OpenAILiveLedger) SetBackend(call OpenAILiveCall) {
	call.ID = ""
	l.state.Backend = call
	l.startBackend()
}

// Observe accepts one trusted upstream text frame. Parameters: message is the
// raw frame. Returns: what it changed and a classifiable error; earlier
// receipts stay billable. ErrLedgerLimit requires the transport to stop, while
// final usage is still accepted during the drain.
func (l *OpenAILiveLedger) Observe(message []byte) (OpenAILiveProgress, error) {
	var progress OpenAILiveProgress
	var event struct {
		Type         string          `json:"type"`
		EventID      string          `json:"event_id"`
		DelegationID string          `json:"delegation_id"`
		Usage        json.RawMessage `json:"usage"`
		Session      json.RawMessage `json:"session"`
		Event        json.RawMessage `json:"event"`
		Delegation   json.RawMessage `json:"delegation"`
	}
	if err := json.Unmarshal(message, &event); err != nil && event.Type == "" {
		return progress, l.issue("invalid GPT-Live server event")
	}
	switch event.Type {
	case "session.started", "session.updated":
		l.state.Started = true
		var err error
		progress.WarmedUp, err = l.observeSession(event.Type, event.EventID, event.Session)
		return progress, err
	case "error":
		// A provider refusal before the session started bills no duration.
		l.state.Rejected = l.state.Rejected || !l.state.Started
		return progress, nil
	case "session.usage.updated":
		_, err := l.observeUsage(event.Usage)
		return progress, err
	case "session.closed":
		// Only usage carried by session.closed itself confirms the final total.
		applied, err := l.observeUsage(event.Usage)
		l.state.Closed = l.state.Closed || applied
		progress.Closed = l.state.Closed
		if !applied && err == nil {
			err = l.issue("GPT-Live session.closed lacks usage")
		}
		return progress, err
	case "session.delegation.created":
		var delegation struct {
			ID         string `json:"id"`
			Target     string `json:"target"`
			ResponseID string `json:"response_id"`
		}
		if err := json.Unmarshal(event.Delegation, &delegation); err != nil {
			l.AddUnobservedCalls(1)
			return progress, l.issue("invalid GPT-Live delegation")
		}
		if !strings.EqualFold(delegation.Target, "responses") {
			return progress, nil
		}
		return l.startCall(progress, delegation.ID, delegation.ResponseID, l.state.Backend)
	case "response.event":
		return l.observeBackend(progress, event.DelegationID, event.Event)
	case "decision.event":
		return l.observeDecision(progress, event.EventID, event.Event)
	default:
		return progress, nil
	}
}

// observeSession records acknowledged backend settings and the provider's own
// session identity and expiry. Parameters: kind and eventID name the event and
// raw is its session snapshot. Returns: whether it caused a backend warm-up, and
// an accounting error for an invalid snapshot.
func (l *OpenAILiveLedger) observeSession(kind, eventID string, raw json.RawMessage) (bool, error) {
	if len(raw) == 0 {
		return false, nil
	}
	var session struct {
		ID         string          `json:"id"`
		ExpiresAt  float64         `json:"expires_at"`
		Triggers   json.RawMessage `json:"triggers"`
		Delegation *struct {
			Type      string          `json:"type"`
			Responses json.RawMessage `json:"responses"`
		} `json:"delegation"`
	}
	if err := json.Unmarshal(raw, &session); err != nil {
		return false, l.issue("invalid GPT-Live session snapshot")
	}
	if session.ID != "" && len(session.ID) <= MaxIdentifierBytes {
		l.state.SessionID = session.ID
	}
	if session.ExpiresAt > 0 && session.ExpiresAt < math.MaxInt32*2 {
		l.state.ExpiresAt = int64(session.ExpiresAt)
	}
	var triggers []json.RawMessage
	if len(session.Triggers) > 0 && json.Unmarshal(session.Triggers, &triggers) == nil && len(triggers) > 0 {
		l.DeclareDecisions()
	}
	if session.Delegation == nil {
		return false, nil
	}
	if session.Delegation.Type == "decisions" {
		l.DeclareDecisions()
	}
	responses := session.Delegation.Responses
	if len(responses) == 0 || string(responses) == "null" {
		if session.Delegation.Type != "" && session.Delegation.Type != "responses" {
			l.state.Configuration = liveNotDelegated
		}
		return false, nil
	}
	var acked struct {
		Model       string `json:"model"`
		MaxOutput   int64  `json:"max_output_tokens"`
		ServiceTier string `json:"service_tier"`
	}
	if err := json.Unmarshal(responses, &acked); err != nil {
		return false, l.issue("invalid GPT-Live backend settings")
	}
	if len(acked.Model) > MaxModelBytes || len(acked.ServiceTier) > MaxModelBytes {
		return false, l.issue("GPT-Live backend settings exceed billing limits")
	}
	if acked.Model != "" {
		l.state.Backend.Model = acked.Model
	}
	if acked.MaxOutput > 0 {
		l.state.Backend.MaxOutput = acked.MaxOutput
	}
	if acked.ServiceTier != "" {
		l.state.Backend.ServiceTier = acked.ServiceTier
	}
	return l.observeConfiguration(kind, eventID, responses)
}

// observeUsage replaces the cumulative duration snapshot. Parameters: raw is
// the event's usage object. Returns: whether this frame's usage was applied, and
// an accounting error; a regressing or inconsistent snapshot never lowers the
// billable total and bills unexplained time at the active rate.
func (l *OpenAILiveLedger) observeUsage(raw json.RawMessage) (bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return false, nil
	}
	var usage openAILiveUsage
	if err := json.Unmarshal(raw, &usage); err != nil || usage.Seconds == nil || !validLiveSeconds(*usage.Seconds) {
		return false, l.issue("invalid GPT-Live session usage")
	}
	total := *usage.Seconds
	if l.state.Snapshot && total < l.state.Seconds {
		return false, l.issue("GPT-Live session usage regressed; keeping the larger snapshot")
	}
	paused := 0.0
	if usage.Paused != nil {
		if !validLiveSeconds(*usage.Paused) || *usage.Paused > total {
			_ = l.issue("inconsistent GPT-Live paused usage; billing all time as active")
		} else {
			paused = *usage.Paused
		}
	}
	if usage.Active != nil && validLiveSeconds(*usage.Active) && *usage.Active > total-paused+1e-9 {
		// More active time than the total leaves room for: the provider's own
		// active figure is the larger, chargeable one.
		_ = l.issue("GPT-Live usage breakdown exceeds its total; billing the reported active time")
		total = *usage.Active + paused
	}
	l.state.Seconds, l.state.Paused, l.state.Snapshot = total, paused, true
	return true, nil
}

// startCall tracks one backend call until its terminal event. Parameters:
// progress accumulates the frame's changes, delegationID and responseID identify
// the call and settings are the backend settings in force. Returns: the updated
// progress and an accounting error.
func (l *OpenAILiveLedger) startCall(progress OpenAILiveProgress, delegationID, responseID string, settings OpenAILiveCall) (OpenAILiveProgress, error) {
	if responseID == "" || len(responseID) > MaxIdentifierBytes {
		return l.startUnidentified(progress, delegationID, settings)
	}
	l.link(delegationID, responseID)
	if _, done := l.seen[responseID]; done {
		return progress, nil
	}
	if call, pending := l.calls[responseID]; pending {
		// A later snapshot can only refine the settings of the same call.
		if settings.Model != "" {
			call.Model = settings.Model
		}
		call.MaxOutput = max(call.MaxOutput, settings.MaxOutput)
		return progress, nil
	}
	if len(l.calls) >= MaxPendingResponses {
		return progress, l.stop()
	}
	settings.ID = responseID
	l.calls[responseID] = &liveCallState{OpenAILiveCall: settings}
	progress.Started = append(progress.Started, settings)
	return progress, nil
}

// observeBackend accepts one nested Responses event. Parameters: progress
// accumulates changes, delegationID names the delegation that produced the event
// and raw is the nested event. Returns: the updated progress and an accounting
// error.
func (l *OpenAILiveLedger) observeBackend(progress OpenAILiveProgress, delegationID string, raw json.RawMessage) (OpenAILiveProgress, error) {
	var nested struct {
		Type       string          `json:"type"`
		ResponseID string          `json:"response_id"`
		Item       json.RawMessage `json:"item"`
		Response   json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &nested); err != nil && nested.Type == "" {
		return progress, l.issue("invalid GPT-Live backend event")
	}
	switch nested.Type {
	case "response.output_item.done":
		return l.observeTool(progress, delegationID, nested.ResponseID, nested.Item)
	case "response.created", "response.in_progress", "response.queued",
		"response.completed", "response.incomplete", "response.failed", "response.cancelled":
	default:
		return progress, nil
	}
	var response struct {
		ID          string                `json:"id"`
		Model       string                `json:"model"`
		ServiceTier string                `json:"service_tier"`
		MaxOutput   int64                 `json:"max_output_tokens"`
		Previous    string                `json:"previous_response_id"`
		Usage       *openAIResponsesUsage `json:"usage"`
		Output      []json.RawMessage     `json:"output"`
		ToolUsage   *struct {
			WebSearch *struct {
				NumRequests *int64 `json:"num_requests"`
			} `json:"web_search"`
		} `json:"tool_usage"`
	}
	if err := json.Unmarshal(nested.Response, &response); err != nil {
		// The call is or becomes pending and settles as an estimate.
		next, _ := l.startCall(progress, delegationID, response.ID, l.state.Backend)
		return next, l.issue("invalid GPT-Live backend response")
	}
	l.continueFrom(response.Previous)
	settings := l.state.Backend
	if response.Model != "" && len(response.Model) <= MaxModelBytes {
		settings.Model = response.Model
	}
	if response.MaxOutput > 0 {
		settings.MaxOutput = response.MaxOutput
	}
	switch nested.Type {
	case "response.created", "response.in_progress", "response.queued":
		return l.startCall(progress, delegationID, response.ID, settings)
	}
	if response.ID == "" || len(response.ID) > MaxIdentifierBytes {
		response.ID = l.delegated(delegationID)
		if _, pending := l.calls[response.ID]; !pending {
			return l.startUnidentified(progress, delegationID, settings)
		}
	}
	if _, done := l.seen[response.ID]; done {
		return progress, nil
	}
	l.link(delegationID, response.ID)
	call := l.calls[response.ID]
	if call == nil {
		// Its start was not observed; only its hosted tools need the state.
		call = &liveCallState{}
	}
	for _, raw := range response.Output {
		// Items whose own event was missed are listed once more here.
		item, err := decodeLiveOutputItem(raw)
		if err != nil {
			_ = l.issue("invalid GPT-Live backend output item")
			continue
		}
		if item.billableTool() != "" && !call.count(item) {
			return progress, l.stop()
		}
	}
	record := Record{Model: settings.Model, ServiceTier: response.ServiceTier}
	if record.ServiceTier == "" {
		record.ServiceTier = settings.ServiceTier
	}
	if response.Model == "" && call.Model != "" {
		record.Model = call.Model
	}
	if response.ServiceTier == "" && call.ServiceTier != "" {
		record.ServiceTier = call.ServiceTier
	}
	record.Tools = call.Tools
	if response.ToolUsage != nil && response.ToolUsage.WebSearch != nil && response.ToolUsage.WebSearch.NumRequests != nil {
		// The provider's own count of billable searches supersedes counted items.
		if n := *response.ToolUsage.WebSearch.NumRequests; n > 0 || len(record.Tools) > 0 {
			tools := map[string]int64{}
			for name, count := range record.Tools {
				tools[name] = count
			}
			delete(tools, "web_search")
			if n > 0 {
				tools["web_search"] = n
			}
			record.Tools = tools
		}
	}
	if len(record.Tools) == 0 {
		record.Tools = nil
	}
	if response.Usage == nil {
		if nested.Type != "response.failed" {
			// Work was done, also in a response that was cut short. Without usage the call
			// stays pending and settles as an estimate.
			next, _ := l.startCall(progress, delegationID, response.ID, settings)
			return next, l.issue("GPT-Live backend response ended without usage")
		}
		if record.Tools == nil {
			return l.finishCall(progress, response.ID, nil)
		}
		// A failed response without token usage still ran its hosted tools.
		return l.finishCall(progress, response.ID, &record)
	}
	tokens, err := decodeOpenAIResponsesUsage(response.Usage)
	if err != nil || record.Model == "" {
		next, _ := l.startCall(progress, delegationID, response.ID, settings)
		if err == nil {
			return next, l.issue("GPT-Live backend receipt has no billable model")
		}
		return next, l.record(err)
	}
	record.Tokens = tokens
	l.boundWarmUp(response.ID, response.Previous, tokens, nested.Type == "response.completed")
	return l.finishCall(progress, response.ID, &record)
}

// finishCall closes one backend call and stores its receipt. Parameters:
// progress accumulates changes, responseID names the call and record is its
// receipt, or nil when the provider reported no work. Returns: the updated
// progress and ErrLedgerLimit when this receipt filled the ledger.
func (l *OpenAILiveLedger) finishCall(progress OpenAILiveProgress, responseID string, record *Record) (OpenAILiveProgress, error) {
	delete(l.calls, responseID)
	l.seen[responseID] = struct{}{}
	progress.Finished = append(progress.Finished, responseID)
	if record != nil {
		l.state.Records = append(l.state.Records, *record)
		progress.Records = append(progress.Records, *record)
	}
	return progress, l.capacity()
}

// observeDecision accepts one Decisions evaluation. Parameters: progress
// accumulates changes, eventID is the outer event ID used against replays and
// raw the nested event. Returns: the updated progress and an accounting error.
func (l *OpenAILiveLedger) observeDecision(progress OpenAILiveProgress, eventID string, raw json.RawMessage) (OpenAILiveProgress, error) {
	var nested struct {
		Decision *struct {
			Model string                `json:"model"`
			Usage *openAIResponsesUsage `json:"usage"`
		} `json:"decision"`
	}
	decoded := json.Unmarshal(raw, &nested)
	if eventID != "" {
		if _, replayed := l.recent[eventID]; replayed {
			return progress, nil
		}
		l.remember(eventID)
	}
	if decoded != nil || nested.Decision == nil || nested.Decision.Usage == nil {
		l.AddUnobservedDecisions(1)
		return progress, l.issue("GPT-Live decision without readable usage")
	}
	tokens, err := decodeOpenAIResponsesUsage(nested.Decision.Usage)
	if err != nil {
		l.AddUnobservedDecisions(1)
		return progress, l.record(err)
	}
	l.state.LargestDecision = max(l.state.LargestDecision, tokens.Input)
	// "Output tokens are not charged" for Decisions.
	tokens.Output, tokens.OutputText, tokens.ReasoningTokens = 0, 0, 0
	record := Record{Model: nested.Decision.Model, Tokens: tokens}
	if record.Model == "" || len(record.Model) > MaxModelBytes {
		record.Model = LiveDecisionModel
	}
	progress.Records = append(progress.Records, record)
	last := len(l.state.Decisions) - 1
	if last < 0 || l.state.Decisions[last].Model != record.Model || l.state.Decisions[last].Tokens.Input+tokens.Input > maxLiveDecisionInput {
		if len(l.state.Decisions)+len(l.seen) >= maxLiveKeys {
			l.state.Decisions = append(l.state.Decisions, record)
			return progress, l.stop()
		}
		l.state.Decisions = append(l.state.Decisions, record)
		return progress, nil
	}
	sum := &l.state.Decisions[last].Tokens
	sum.Input += tokens.Input
	sum.Text += tokens.Text
	sum.CachedText += tokens.CachedText
	sum.CacheWrite += tokens.CacheWrite
	sum.CacheWriteLong += tokens.CacheWriteLong
	return progress, nil
}

// remember retains a bounded window of decision event IDs. Parameters: id is a
// new event ID. Returns: none.
func (l *OpenAILiveLedger) remember(id string) {
	if len(id) > MaxIdentifierBytes {
		return
	}
	if len(l.state.Recent) >= maxLiveRecentEvents {
		delete(l.recent, l.state.Recent[0])
		l.state.Recent = l.state.Recent[1:]
	}
	l.state.Recent = append(l.state.Recent, id)
	l.recent[id] = struct{}{}
}

// Pending returns the identified backend calls still awaiting a receipt. Parameters:
// none. Returns: a copy in no particular order.
func (l *OpenAILiveLedger) Pending() []OpenAILiveCall {
	out := make([]OpenAILiveCall, 0, len(l.calls))
	for id, call := range l.calls {
		if !strings.HasPrefix(id, liveUnidentified) {
			out = append(out, call.OpenAILiveCall)
		}
	}
	return out
}

// Carry records the cost of evidence that could not be restored, so it stays
// chargeable next to everything observed afterwards. Parameters: quota is the
// grouped cost of the lost evidence. Returns: none.
func (l *OpenAILiveLedger) Carry(quota int64) {
	if quota > 0 && l.state.Carried <= math.MaxInt64/4-min(quota, math.MaxInt64/4) {
		l.state.Carried += quota
	}
}

// Carried returns the grouped cost of evidence that could not be restored. It
// takes no parameters.
func (l *OpenAILiveLedger) Carried() int64 { return l.state.Carried }

// Backend returns the session's current delegated backend settings. Parameters:
// none. Returns: the settings; an empty model means no Responses delegation.
func (l *OpenAILiveLedger) Backend() OpenAILiveCall { return l.state.Backend }

// Unobserved returns the number of assumed unobserved backend calls. It takes
// no parameters.
func (l *OpenAILiveLedger) Unobserved() int { return l.state.Unobserved }

// Session returns the provider's session ID and expiry (Unix seconds, 0 when
// unknown). It takes no parameters.
func (l *OpenAILiveLedger) Session() (string, int64) { return l.state.SessionID, l.state.ExpiresAt }

// Snapshot returns the latest cumulative duration snapshot. Parameters: none.
// Returns: billable seconds, the paused subset, and whether any snapshot arrived.
func (l *OpenAILiveLedger) Snapshot() (seconds, paused float64, ok bool) {
	return l.state.Seconds, l.state.Paused, l.state.Snapshot
}

// Closed reports whether session.closed confirmed final usage. Parameters:
// none. Returns: true after a final usage snapshot.
func (l *OpenAILiveLedger) Closed() bool { return l.state.Closed }

// Refused reports whether the provider refused the session before it started,
// so nothing was billed. It takes no parameters.
func (l *OpenAILiveLedger) Refused() bool {
	return l.state.Rejected && !l.state.Started && !l.state.Snapshot && len(l.seen) == 0 && l.state.Carried == 0
}

// OpenAILiveEstimates supplies the conservative substitutes used for work whose
// receipt is missing. Seconds bounds the whole session duration, Call prices one
// backend call from its settings, DecisionInput is the input of one Decisions
// evaluation and WarmUpInput that of a backend warm-up beyond the caller's own
// configuration. Work whose substitute is empty is left out.
type OpenAILiveEstimates struct {
	Seconds       float64
	Call          func(OpenAILiveCall) Record
	DecisionInput int64
	WarmUpInput   int64
}

// Final returns the complete billable ledger. Confirmed receipts are used as
// reported; an unconfirmed duration, every backend call without a receipt and
// every assumed unobserved call are replaced by labelled estimates, so missing
// evidence is always charged and never silently dropped. The collector itself is
// unchanged and stays exportable. Parameters: estimates supplies the
// substitutes. Returns: the ledger and whether it contains any estimate.
func (l *OpenAILiveLedger) Final(estimates OpenAILiveEstimates) (*Ledger, bool) {
	out := NewLedger()
	estimated := false
	add := func(record Record) {
		estimated = estimated || record.Estimate != ""
		record.Tools = l.pricedTools(record.Tools)
		out.Records = append(out.Records, record)
		out.InputTokens += record.Tokens.Input
		out.OutputTokens += record.Tokens.Output
	}
	out.Issues = append(out.Issues, l.state.Issues...)
	if l.Refused() {
		return out, false
	}
	duration := Record{Duration: true, Seconds: l.state.Seconds - l.state.Paused, PausedSeconds: l.state.Paused}
	if !l.state.Closed && estimates.Seconds > l.state.Seconds {
		duration.Seconds, duration.Estimate = estimates.Seconds-l.state.Paused, "unconfirmed_session_duration"
	}
	if l.state.Video {
		duration.VideoSeconds = duration.Seconds
	}
	if duration.Seconds > 0 || duration.PausedSeconds > 0 {
		add(duration)
	}
	for _, record := range l.state.Records {
		add(record)
	}
	for _, record := range l.state.Decisions {
		add(record)
	}
	estimate := func(call OpenAILiveCall, tools map[string]int64, reason string) {
		if call.Model == "" || estimates.Call == nil {
			return
		}
		record := estimates.Call(call)
		record.Estimate, record.Tools = reason, l.assumedTools(tools)
		add(record)
	}
	for _, call := range l.calls {
		estimate(call.OpenAILiveCall, call.Tools, "backend_receipt_missing")
	}
	for range l.state.Unobserved {
		estimate(l.state.Backend, nil, "backend_work_unobserved")
	}
	if l.state.Orphan != nil {
		add(Record{Model: l.state.Backend.Model, Tools: l.state.Orphan.Tools, Estimate: "backend_call_unidentified"})
	}
	for _, record := range l.unobservedDecisions(estimates.DecisionInput) {
		add(record)
	}
	for _, record := range l.warmUps(estimates.WarmUpInput) {
		add(record)
	}
	return out, estimated
}

// issue records a bounded diagnostic. Parameters: message is payload-free.
// Returns: an ErrIncompleteUsage error.
func (l *OpenAILiveLedger) issue(message string) error {
	return l.record(errors.Wrap(ErrIncompleteUsage, message))
}

// record retains err's bounded text and returns it with its classification.
func (l *OpenAILiveLedger) record(err error) error {
	if len(l.state.Issues) < MaxIssues {
		l.state.Issues = append(l.state.Issues, boundedDiagnostic(err.Error()))
	}
	return errors.WithStack(err)
}

// capacity reports whether the retained keys reached the ledger bound. It takes
// no parameters and returns ErrLedgerLimit when the session must stop.
func (l *OpenAILiveLedger) capacity() error {
	if len(l.seen)+len(l.state.Decisions) >= maxLiveKeys || len(l.state.WarmUps) >= maxLiveWarmUps {
		return l.stop()
	}
	return nil
}

// stop marks the ledger full. It returns the transport's terminal signal; final
// usage and receipts of running work are still accepted while draining.
func (l *OpenAILiveLedger) stop() error {
	l.stopped = true
	return errors.WithStack(ErrLedgerLimit)
}

// validLiveSeconds reports whether v is a finite non-negative duration.
func validLiveSeconds(v float64) bool { return v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }
