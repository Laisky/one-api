package realtime

import (
	"encoding/json"
	"math"
	"sort"
	"strings"

	"github.com/Laisky/errors/v2"
)

// OpenAILiveLedger collects the billable usage of one OpenAI GPT-Live session
// from trusted upstream frames only. The voice session is billed by duration:
// session.usage.updated and session.closed carry cumulative snapshots whose
// latest value replaces the previous one. Delegated Responses backend work is
// billed separately from the nested response.event receipts, once per backend
// response ID, under the backend model. It is single-writer; read it only
// after the upstream reader has stopped.
// Sources (verified 2026-12-22):
//   - https://developers.openai.com/api/reference/resources/live/primary-websocket
//   - https://developers.openai.com/api/docs/guides/voice-latency-cost?api=live
type OpenAILiveLedger struct {
	Ledger *Ledger
	// seconds, active and paused are the latest cumulative usage snapshot.
	seconds, active, paused float64
	split                   bool
	snapshot                bool
	started                 bool
	rejected                bool
	closed                  bool
	finished                bool
	backendModel            string
	backendMaxOutput        int64
	pendingBackend          map[string]OpenAILiveBackendSettings
	// video marks a session whose WebRTC answer accepted video input. The
	// provider reports no video duration, so every active second carries the
	// video surcharge (an upper bound).
	video bool
}

// SetVideo marks the session as carrying video input. Parameters: video is
// whether the SDP answer accepted video. Returns: none.
func (l *OpenAILiveLedger) SetVideo(video bool) { l.video = video }

// OpenAILiveProgress is the funding-relevant state after one observed frame.
// Parameters are not applicable. Fields: NewRecords are backend receipts
// accepted by that frame, Delegated is true when a backend response started,
// and Closed is true once the provider confirmed final session usage.
type OpenAILiveProgress struct {
	NewRecords []Record
	Delegated  bool
	Closed     bool
	// A non-nil Pending is the complete current funding snapshot, including
	// an empty slice when the last outstanding call ends without usage.
	Pending []OpenAILiveBackendSettings
	// Backend reports the acknowledged session default, not a client patch.
	Backend *OpenAILiveBackendSettings
	// FinalDuration freezes elapsed-time funding at the actual final receipt.
	FinalDuration *Record
}

// OpenAILiveBackendSettings snapshots the billed model and output token cap
// for one backend response. It contains no request content or credentials.
type OpenAILiveBackendSettings struct {
	Model     string `json:"model,omitempty"`
	MaxOutput int64  `json:"max_output,omitempty"`
}

// SetBackend seeds the admitted session defaults before any provider event,
// including a WebRTC adoption which may not replay session.started.
func (l *OpenAILiveLedger) SetBackend(model string, maxOutput int64) {
	l.backendModel, l.backendMaxOutput = model, maxOutput
	// Old checkpoints stored only response IDs. Materialize their saved
	// defaults at adoption before any later acknowledgement can change them.
	for key := range l.Ledger.pendingResponses {
		if l.pendingBackend == nil {
			l.pendingBackend = make(map[string]OpenAILiveBackendSettings)
		}
		settings := l.pendingBackend[key]
		if settings.Model == "" {
			settings.Model = model
		}
		if settings.MaxOutput <= 0 {
			settings.MaxOutput = maxOutput
		}
		l.pendingBackend[key] = settings
	}
}

// BackendSettings returns the latest acknowledged delegation settings.
func (l *OpenAILiveLedger) BackendSettings() OpenAILiveBackendSettings {
	return OpenAILiveBackendSettings{Model: l.backendModel, MaxOutput: l.backendMaxOutput}
}

// PendingBackendSettings returns a stable snapshot for funding and recovery.
// Legacy persisted keys without metadata fall back to the saved default.
func (l *OpenAILiveLedger) PendingBackendSettings() []OpenAILiveBackendSettings {
	keys := make([]string, 0, len(l.Ledger.pendingResponses))
	for key := range l.Ledger.pendingResponses {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]OpenAILiveBackendSettings, 0, len(keys))
	for _, key := range keys {
		settings, ok := l.pendingBackend[key]
		if !ok {
			settings = l.BackendSettings()
		}
		out = append(out, settings)
	}
	return out
}

// trackBackend retains the first configuration of each outstanding response.
func (l *OpenAILiveLedger) trackBackend(key, model string, maxOutput int64) error {
	if _, ok := l.Ledger.pendingResponses[key]; ok {
		return nil
	}
	settings := l.BackendSettings()
	if model != "" && len(model) <= MaxModelBytes {
		settings.Model = model
	}
	if maxOutput > 0 {
		settings.MaxOutput = maxOutput
	}
	if l.pendingBackend == nil {
		l.pendingBackend = make(map[string]OpenAILiveBackendSettings)
	}
	l.pendingBackend[key] = settings
	return l.Ledger.trackResponse(key)
}

// durationRecord is the latest provider duration split and video surcharge.
func (l *OpenAILiveLedger) durationRecord() Record {
	record := Record{Duration: true, Seconds: l.active, PausedSeconds: l.paused}
	if l.video {
		record.VideoSeconds = l.active
	}
	return record
}

// openAILiveUsage is the GPT-Live SessionUsage object.
type openAILiveUsage struct {
	Seconds *float64 `json:"seconds"`
	Active  *float64 `json:"active_seconds"`
	Paused  *float64 `json:"paused_seconds"`
}

// openAIResponsesUsage is the Responses API usage object nested in backend receipts.
type openAIResponsesUsage struct {
	Input        *int64 `json:"input_tokens"`
	Output       *int64 `json:"output_tokens"`
	Total        *int64 `json:"total_tokens"`
	InputDetails *struct {
		Cached *int64 `json:"cached_tokens"`
		Audio  int64  `json:"audio_tokens"`
		Image  int64  `json:"image_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails *struct {
		Reasoning int64 `json:"reasoning_tokens"`
		Audio     int64 `json:"audio_tokens"`
	} `json:"output_tokens_details"`
}

// NewOpenAILiveLedger returns an empty collector. Parameters: none. Returns: a
// ledger for which a session that never starts and sends no usage has no charge.
func NewOpenAILiveLedger() *OpenAILiveLedger { return &OpenAILiveLedger{Ledger: NewLedger()} }

// Observe accepts one trusted upstream text frame. Parameters: message is the
// raw frame. Returns: the funding progress and a classifiable error; earlier
// records stay billable. ErrLedgerLimit requires the transport to stop.
func (l *OpenAILiveLedger) Observe(message []byte) (OpenAILiveProgress, error) {
	var progress OpenAILiveProgress
	if l.finished {
		return progress, errors.WithStack(ErrLedgerLimit)
	}
	var event struct {
		Type       string          `json:"type"`
		Usage      json.RawMessage `json:"usage"`
		Session    json.RawMessage `json:"session"`
		Event      json.RawMessage `json:"event"`
		Delegation *struct {
			Target     string `json:"target"`
			ResponseID string `json:"response_id"`
		} `json:"delegation"`
	}
	if err := json.Unmarshal(message, &event); err != nil {
		l.Ledger.unkeyedUsageGap = true
		return progress, l.Ledger.issue("invalid GPT-Live server event")
	}
	// Capacity stops new backend accounting, but the bounded drain still
	// accepts the final duration snapshot to preserve exact settlement.
	if l.Ledger.stopped && event.Type != "session.closed" && event.Type != "session.usage.updated" {
		if event.Type == "response.event" || event.Type == "session.delegation.created" {
			l.Ledger.unkeyedUsageGap = true
		}
		return progress, errors.WithStack(ErrLedgerLimit)
	}
	if l.closed && event.Type == "session.usage.updated" {
		return progress, nil
	}
	switch event.Type {
	case "session.started", "session.updated":
		l.started = true
		before := l.BackendSettings()
		err := l.observeSession(event.Session)
		after := l.BackendSettings()
		if before != after {
			progress.Backend = &after
		}
		return progress, err
	case "error":
		if !l.started {
			// A provider refusal before the session started bills no duration.
			l.rejected = true
		}
		return progress, nil
	case "session.usage.updated":
		_, err := l.observeUsage(event.Usage, event.Session)
		return progress, err
	case "session.closed":
		// Only usage carried by session.closed itself confirms the final total;
		// an earlier snapshot may be stale.
		applied, err := l.observeUsage(event.Usage, event.Session)
		l.closed = l.closed || applied
		progress.Closed = applied
		if applied {
			record := l.durationRecord()
			progress.FinalDuration = &record
		}
		if !applied && err == nil {
			l.Ledger.unkeyedUsageGap = true
			return progress, l.Ledger.issue("GPT-Live session.closed lacks usage")
		}
		return progress, err
	case "session.delegation.created":
		if event.Delegation == nil || !strings.EqualFold(event.Delegation.Target, "responses") {
			return progress, nil
		}
		id := event.Delegation.ResponseID
		if id == "" || len(id) > MaxIdentifierBytes {
			l.Ledger.unkeyedUsageGap = true
			return progress, l.Ledger.issue("GPT-Live backend delegation lacks a valid response ID")
		}
		if _, done := l.Ledger.seen["live:"+id]; done {
			return progress, nil
		}
		if _, pending := l.Ledger.pendingResponses["live:"+id]; pending {
			// A replayed or repeated notice funds the same backend call once.
			return progress, nil
		}
		progress.Delegated = true
		err := l.trackBackend("live:"+id, "", 0)
		progress.Pending = l.PendingBackendSettings()
		return progress, err
	case "response.event":
		beforePending := len(l.Ledger.pendingResponses)
		record, ok, err := l.observeBackend(event.Event)
		if ok || beforePending != len(l.Ledger.pendingResponses) {
			progress.Pending = l.PendingBackendSettings()
			progress.Delegated = len(l.Ledger.pendingResponses) > beforePending
		}
		if ok {
			progress.NewRecords = append(progress.NewRecords, record)
		}
		return progress, err
	default:
		return progress, nil
	}
}

// observeSession records the acknowledged Responses backend model. Parameters:
// raw is a session snapshot. Returns: an accounting error for an invalid model.
func (l *OpenAILiveLedger) observeSession(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var session struct {
		Delegation *struct {
			Type      string `json:"type"`
			Responses *struct {
				Model     string `json:"model"`
				MaxOutput *int64 `json:"max_output_tokens"`
			} `json:"responses"`
		} `json:"delegation"`
	}
	if err := json.Unmarshal(raw, &session); err != nil {
		return l.Ledger.issue("invalid GPT-Live session snapshot")
	}
	if session.Delegation == nil || session.Delegation.Responses == nil {
		return nil
	}
	model := session.Delegation.Responses.Model
	if len(model) > MaxModelBytes {
		l.Ledger.unkeyedUsageGap = true
		_ = l.Ledger.issue("GPT-Live backend model exceeds billing limit")
		return l.Ledger.stop()
	}
	if model != "" {
		l.backendModel = model
	}
	if maxOutput := session.Delegation.Responses.MaxOutput; maxOutput != nil && *maxOutput > 0 {
		l.backendMaxOutput = *maxOutput
	}
	return nil
}

// observeUsage replaces the cumulative duration snapshot. Parameters: raw is
// the event usage and session the snapshot that may carry it instead. Returns:
// whether this frame's usage was applied, and an accounting error; a
// regressing or inconsistent snapshot never lowers the billable total and
// bills unexplained time at the active rate.
func (l *OpenAILiveLedger) observeUsage(raw, session json.RawMessage) (bool, error) {
	if len(raw) == 0 && len(session) != 0 {
		var nested struct {
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(session, &nested); err == nil {
			raw = nested.Usage
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		return false, nil
	}
	var usage openAILiveUsage
	if err := json.Unmarshal(raw, &usage); err != nil || usage.Seconds == nil || !validLiveSeconds(*usage.Seconds) {
		l.Ledger.unkeyedUsageGap = true
		return false, l.Ledger.issue("invalid GPT-Live session usage")
	}
	total := *usage.Seconds
	if l.snapshot && total < l.seconds {
		return false, l.Ledger.issue("GPT-Live session usage regressed; keeping the larger snapshot")
	}
	active, paused, split := total, 0.0, false
	if usage.Paused != nil {
		if !validLiveSeconds(*usage.Paused) || *usage.Paused > total {
			_ = l.Ledger.issue("inconsistent GPT-Live paused usage; billing all time as active")
		} else {
			paused, split = *usage.Paused, true
			active = total - paused
		}
	}
	if usage.Active != nil && split && math.Abs(*usage.Active+paused-total) > 1e-9 {
		// Documented as adding up to seconds. Any other split bills the
		// unexplained remainder at the active rate, never the paused one.
		_ = l.Ledger.issue("GPT-Live usage breakdown does not add up; billing remainder as active")
	}
	l.seconds, l.active, l.paused, l.split, l.snapshot = total, active, paused, split, true
	return true, nil
}

// observeBackend accepts one nested Responses event. Parameters: raw is the
// nested event. Returns: the accepted backend record, whether one was
// accepted, and an accounting error.
func (l *OpenAILiveLedger) observeBackend(raw json.RawMessage) (Record, bool, error) {
	var nested struct {
		Type     string `json:"type"`
		Response *struct {
			ID        string                `json:"id"`
			Model     string                `json:"model"`
			Usage     *openAIResponsesUsage `json:"usage"`
			MaxOutput int64                 `json:"max_output_tokens"`
		} `json:"response"`
	}
	if err := json.Unmarshal(raw, &nested); err != nil {
		l.Ledger.unkeyedUsageGap = true
		return Record{}, false, l.Ledger.issue("invalid GPT-Live backend event")
	}
	if nested.Response == nil {
		return Record{}, false, nil
	}
	id := nested.Response.ID
	if id == "" || len(id) > MaxIdentifierBytes {
		l.Ledger.unkeyedUsageGap = true
		return Record{}, false, l.Ledger.issue("GPT-Live backend event lacks a valid response ID")
	}
	key := "live:" + id
	switch nested.Type {
	case "response.created", "response.in_progress", "response.queued":
		if _, done := l.Ledger.seen[key]; done {
			return Record{}, false, nil
		}
		return Record{}, false, l.trackBackend(key, nested.Response.Model, nested.Response.MaxOutput)
	case "response.completed", "response.incomplete", "response.failed", "response.cancelled":
	default:
		return Record{}, false, nil
	}
	if _, done := l.Ledger.seen[key]; done {
		return Record{}, false, nil
	}
	// The seen-key bound includes no-usage terminal events as well as
	// receipts. Never export more deduplication keys than restore accepts.
	if len(l.Ledger.seen) >= MaxRecords {
		l.Ledger.unkeyedUsageGap = true
		return Record{}, false, l.Ledger.stop()
	}
	if nested.Response.Usage == nil {
		if nested.Type == "response.completed" {
			_ = l.trackBackend(key, nested.Response.Model, nested.Response.MaxOutput)
			return Record{}, false, l.Ledger.issue("GPT-Live backend response completed without usage")
		}
		// A failed or cancelled backend response without usage reports no work.
		l.Ledger.seen[key] = struct{}{}
		delete(l.Ledger.pendingResponses, key)
		delete(l.pendingBackend, key)
		if len(l.Ledger.seen) >= MaxRecords {
			return Record{}, false, l.Ledger.stop()
		}
		return Record{}, false, nil
	}
	model := nested.Response.Model
	if model == "" {
		model = l.pendingBackend[key].Model
		if model == "" {
			model = l.backendModel
		}
	}
	if model == "" || len(model) > MaxModelBytes {
		_ = l.trackBackend(key, nested.Response.Model, nested.Response.MaxOutput)
		return Record{}, false, l.Ledger.issue("GPT-Live backend receipt has no billable model")
	}
	tokens, uncertainty, err := decodeOpenAIResponsesUsage(nested.Response.Usage)
	if err != nil {
		_ = l.trackBackend(key, nested.Response.Model, nested.Response.MaxOutput)
		return Record{}, false, l.Ledger.recordIssue(err)
	}
	record := Record{Model: model, Tokens: tokens}
	// One record slot is reserved for the final duration receipt. Preserve
	// every accepted backend record, and request the transport's bounded drain.
	if len(l.Ledger.Records) >= MaxRecords-1 {
		l.Ledger.unkeyedUsageGap = true
		return Record{}, false, l.Ledger.stop()
	}
	before := len(l.Ledger.Records)
	err = l.Ledger.acceptRecord(record, key, l.Ledger.pendingResponses, key, uncertainty)
	accepted := len(l.Ledger.Records) > before
	if accepted {
		delete(l.pendingBackend, key)
		if len(l.Ledger.Records) >= MaxRecords-1 || len(l.Ledger.seen) >= MaxRecords {
			return record, true, l.Ledger.stop()
		}
	}
	if errors.Is(err, ErrAmbiguousCache) {
		// The validated receipt is retained and priced as a lower bound.
		err = nil
	}
	return record, accepted, err
}

// decodeOpenAIResponsesUsage normalizes a Responses usage object. Parameters:
// usage is the receipt. Returns: validated tokens, an ErrAmbiguousCache
// uncertainty when a cache total spans modalities, or a validation error.
func decodeOpenAIResponsesUsage(usage *openAIResponsesUsage) (Tokens, error, error) {
	if usage.Input == nil || usage.Output == nil {
		return Tokens{}, nil, errors.Wrap(ErrIncompleteUsage, "GPT-Live backend usage lacks input/output counts")
	}
	t := Tokens{Input: *usage.Input, Output: *usage.Output}
	if t.Input < 0 || t.Output < 0 || t.Input > math.MaxInt64-t.Output {
		return Tokens{}, nil, errors.Wrap(ErrInvalidUsage, "invalid GPT-Live backend token count")
	}
	if usage.Total != nil && *usage.Total != t.Input+t.Output {
		return Tokens{}, nil, errors.Wrap(ErrInvalidUsage, "inconsistent GPT-Live backend total tokens")
	}
	var cached int64
	if d := usage.InputDetails; d != nil {
		if d.Audio < 0 || d.Image < 0 || d.Audio > t.Input || d.Image > t.Input-d.Audio {
			return Tokens{}, nil, errors.Wrap(ErrInvalidUsage, "invalid GPT-Live backend input detail")
		}
		t.Audio, t.Image = d.Audio, d.Image
		if d.Cached != nil {
			cached = *d.Cached
		}
	}
	t.Text = t.Input - t.Audio - t.Image
	if cached < 0 || cached > t.Input {
		return Tokens{}, nil, errors.Wrap(ErrInvalidUsage, "invalid GPT-Live backend cached tokens")
	}
	var uncertainty error
	if t.Audio == 0 && t.Image == 0 {
		t.CachedText = cached
	} else if cached > 0 {
		t.CachedUnallocated = cached
		uncertainty = errors.WithStack(ErrAmbiguousCache)
	}
	t.OutputText = t.Output
	if d := usage.OutputDetails; d != nil {
		if d.Audio < 0 || d.Audio > t.Output || d.Reasoning < 0 {
			return Tokens{}, nil, errors.Wrap(ErrInvalidUsage, "invalid GPT-Live backend output detail")
		}
		t.OutputAudio = d.Audio
		t.OutputText = t.Output - d.Audio
		t.ReasoningTokens = min(d.Reasoning, t.OutputText)
	}
	if err := t.Validate(); err != nil {
		return Tokens{}, nil, err
	}
	return t, uncertainty, nil
}

// Finish seals the ledger and appends the session-duration receipt. The
// duration record carries the bound Live model (empty Model). Parameters:
// none. Returns: none. A session whose final usage was never confirmed keeps a
// usage gap, so settlement retains its funded estimate instead of a stale
// snapshot; a session the provider refused before starting bills nothing.
func (l *OpenAILiveLedger) Finish() {
	if l.finished {
		return
	}
	l.finished = true
	if l.snapshot && (l.active > 0 || l.paused > 0) {
		record := l.durationRecord()
		if len(l.Ledger.Records) == MaxRecords {
			// Legacy checkpoints could exhaust all backend slots. Preserve
			// their measured receipts and append the one duration record.
			l.Ledger.Records = append(l.Ledger.Records, record)
		} else if err := l.Ledger.appendRecord(record); err != nil {
			l.Ledger.unkeyedUsageGap = true
		}
	}
	if !l.closed && !(l.rejected && !l.snapshot) {
		l.Ledger.unkeyedUsageGap = true
		_ = l.Ledger.issue("connection ended before final GPT-Live session usage")
	}
	l.Ledger.Finish()
}

// Snapshot returns the latest cumulative duration snapshot. Parameters: none.
// Returns: billable seconds, the paused subset, and whether any snapshot arrived.
func (l *OpenAILiveLedger) Snapshot() (seconds, paused float64, ok bool) {
	return l.seconds, l.paused, l.snapshot
}

// Closed reports whether session.closed confirmed final usage. Parameters:
// none. Returns: true after a final usage snapshot.
func (l *OpenAILiveLedger) Closed() bool { return l.closed }

// validLiveSeconds reports whether v is a finite non-negative duration.
func validLiveSeconds(v float64) bool { return v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }
