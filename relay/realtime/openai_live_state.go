package realtime

import (
	"encoding/json"
	"sort"

	"github.com/Laisky/errors/v2"
)

// openAILiveState is the durable form of an unfinished OpenAILiveLedger. It
// holds only billing evidence (counts, model names and opaque response keys),
// never transcripts, audio or credentials.
type openAILiveState struct {
	Records      []Record `json:"records,omitempty"`
	Issues       []string `json:"issues,omitempty"`
	InputTokens  int64    `json:"input_tokens"`
	OutputTokens int64    `json:"output_tokens"`
	Seen         []string `json:"seen,omitempty"`
	Pending      []string `json:"pending,omitempty"`
	Gap          bool     `json:"gap,omitempty"`
	Seconds      float64  `json:"seconds,omitempty"`
	Active       float64  `json:"active,omitempty"`
	Paused       float64  `json:"paused,omitempty"`
	Split        bool     `json:"split,omitempty"`
	Snapshot     bool     `json:"snapshot,omitempty"`
	Started      bool     `json:"started,omitempty"`
	Rejected     bool     `json:"rejected,omitempty"`
	BackendModel string   `json:"backend_model,omitempty"`
	Video        bool     `json:"video,omitempty"`
	Closed       bool     `json:"closed,omitempty"`
}

// ExportState serializes the unfinished ledger for adoption by another
// gateway instance. Parameters: none. Returns: the JSON state or an error for
// a finished ledger, whose duration record is already appended.
func (l *OpenAILiveLedger) ExportState() ([]byte, error) {
	if l.finished {
		return nil, errors.New("cannot export a finished GPT-Live ledger")
	}
	state := openAILiveState{Records: l.Ledger.Records, Issues: l.Ledger.Issues, InputTokens: l.Ledger.InputTokens,
		OutputTokens: l.Ledger.OutputTokens, Gap: l.Ledger.unkeyedUsageGap, Seconds: l.seconds, Active: l.active,
		Paused: l.paused, Split: l.split, Snapshot: l.snapshot, Started: l.started, Rejected: l.rejected,
		BackendModel: l.backendModel, Video: l.video, Closed: l.closed}
	for key := range l.Ledger.seen {
		state.Seen = append(state.Seen, key)
	}
	for key := range l.Ledger.pendingResponses {
		state.Pending = append(state.Pending, key)
	}
	sort.Strings(state.Seen)
	sort.Strings(state.Pending)
	out, err := json.Marshal(state)
	return out, errors.Wrap(err, "encode GPT-Live ledger state")
}

// RestoreOpenAILiveLedger rebuilds an unfinished ledger from ExportState.
// Parameters: raw is the exported JSON (empty means a fresh ledger). Returns:
// the ledger, or an error for invalid or oversized state, which the caller
// must settle conservatively rather than as an empty session.
func RestoreOpenAILiveLedger(raw []byte) (*OpenAILiveLedger, error) {
	l := NewOpenAILiveLedger()
	if len(raw) == 0 {
		return l, nil
	}
	var state openAILiveState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errors.Wrap(err, "decode GPT-Live ledger state")
	}
	if len(state.Records) > MaxRecords || len(state.Seen) > MaxRecords || len(state.Pending) > MaxPendingResponses ||
		len(state.Issues) > MaxIssues || len(state.BackendModel) > MaxModelBytes {
		return nil, errors.WithStack(ErrLedgerLimit)
	}
	for _, record := range state.Records {
		if err := l.Ledger.appendRecord(record); err != nil {
			return nil, errors.Wrap(err, "restore GPT-Live backend record")
		}
	}
	if l.Ledger.InputTokens != state.InputTokens || l.Ledger.OutputTokens != state.OutputTokens {
		return nil, errors.Wrap(ErrInvalidUsage, "restored GPT-Live token totals do not match records")
	}
	for _, values := range [][]float64{{state.Seconds, state.Active, state.Paused}} {
		for _, v := range values {
			if !validLiveSeconds(v) {
				return nil, errors.Wrap(ErrInvalidUsage, "restored GPT-Live usage is invalid")
			}
		}
	}
	for _, key := range state.Seen {
		if len(key) > MaxIdentifierBytes+len("live:") {
			return nil, errors.WithStack(ErrLedgerLimit)
		}
		l.Ledger.seen[key] = struct{}{}
	}
	for _, key := range state.Pending {
		if len(key) > MaxIdentifierBytes+len("live:") {
			return nil, errors.WithStack(ErrLedgerLimit)
		}
		l.Ledger.pendingResponses[key] = struct{}{}
	}
	l.Ledger.Issues = append([]string(nil), state.Issues...)
	l.Ledger.unkeyedUsageGap = state.Gap
	l.seconds, l.active, l.paused, l.split, l.snapshot = state.Seconds, state.Active, state.Paused, state.Split, state.Snapshot
	l.started, l.rejected, l.backendModel, l.video = state.Started, state.Rejected, state.BackendModel, state.Video
	l.closed = state.Closed
	return l, nil
}

// PendingBackend returns the number of started backend calls without a
// receipt. Parameters: none. Returns: the count.
func (l *OpenAILiveLedger) PendingBackend() int { return len(l.Ledger.pendingResponses) }
