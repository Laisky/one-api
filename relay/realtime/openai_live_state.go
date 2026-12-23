package realtime

import (
	"encoding/json"
	"maps"
	"math"
	"slices"

	"github.com/Laisky/errors/v2"
)

// openAILiveState is the durable evidence of an unfinished OpenAILiveLedger. It
// holds only counts, model names and opaque provider keys, never transcripts,
// audio, SDP or credentials.
type openAILiveState struct {
	Records    []Record                  `json:"records,omitempty"`
	Decisions  []Record                  `json:"decisions,omitempty"`
	Issues     []string                  `json:"issues,omitempty"`
	Seen       []string                  `json:"seen,omitempty"`
	Recent     []string                  `json:"recent,omitempty"`
	Calls      map[string]*liveCallState `json:"calls,omitempty"`
	Backend    OpenAILiveCall            `json:"backend"`
	Seconds    float64                   `json:"seconds,omitempty"`
	Paused     float64                   `json:"paused,omitempty"`
	SessionID  string                    `json:"session_id,omitempty"`
	ExpiresAt  int64                     `json:"expires_at,omitempty"`
	Unobserved int                       `json:"unobserved,omitempty"`
	// Delegations is ordered from the oldest to the newest link.
	Delegations []liveDelegation `json:"delegations,omitempty"`
	// Orphan counts the hosted tools of calls that could not be identified.
	Orphan *liveCallState `json:"orphan,omitempty"`
	// Deciding is documented on DeclareDecisions.
	Deciding            bool  `json:"deciding,omitempty"`
	LargestDecision     int64 `json:"largest_decision,omitempty"`
	UnobservedDecisions int   `json:"unobserved_decisions,omitempty"`
	Snapshot            bool  `json:"snapshot,omitempty"`
	Started             bool  `json:"started,omitempty"`
	Rejected            bool  `json:"rejected,omitempty"`
	Closed              bool  `json:"closed,omitempty"`
	Video               bool  `json:"video,omitempty"`
	Carried             int64 `json:"carried,omitempty"`
	// Configuration identifies the backend configuration that the provider stated last,
	// ConfigurationTokens is the estimated size of the one in force and WarmUps lists the
	// hidden warm-ups in their order.
	Configuration       string            `json:"configuration,omitempty"`
	ConfigurationTokens int64             `json:"configuration_tokens,omitempty"`
	WarmUps             []liveWarmUp      `json:"warm_ups,omitempty"`
	ToolPrices          map[string]string `json:"tool_prices,omitempty"`
}

// ExportState serializes the ledger for adoption by another monitor.
// Parameters: none. Returns: the JSON state, which RestoreOpenAILiveLedger
// always accepts.
func (l *OpenAILiveLedger) ExportState() ([]byte, error) {
	state := l.state
	state.Seen, state.Calls = slices.Sorted(maps.Keys(l.seen)), l.calls
	out, err := json.Marshal(state)
	return out, errors.Wrap(err, "encode GPT-Live ledger state")
}

// RestoreOpenAILiveLedger rebuilds a ledger from ExportState. Parameters: raw is
// the exported JSON; empty means a fresh ledger. Returns: the ledger, or an
// error for invalid or oversized state, which the caller must settle
// conservatively rather than as an empty session.
func RestoreOpenAILiveLedger(raw []byte) (*OpenAILiveLedger, error) {
	l := NewOpenAILiveLedger()
	if len(raw) == 0 {
		return l, nil
	}
	if err := json.Unmarshal(raw, &l.state); err != nil {
		return nil, errors.Wrap(err, "decode GPT-Live ledger state")
	}
	state := &l.state
	if err := withinLimits([2]int64{state.Carried, math.MaxInt64}, [2]int64{state.LargestDecision, math.MaxInt64},
		limit(len(state.Seen)+len(state.Decisions), maxLiveRestored), limit(len(state.Records), len(state.Seen)),
		limit(len(state.Calls), MaxPendingResponses), limit(len(state.Recent), maxLiveRecentEvents),
		limit(len(state.Issues), MaxIssues), limit(len(state.Backend.Model), MaxModelBytes),
		limit(state.Unobserved, MaxPendingResponses), limit(state.UnobservedDecisions, maxLiveUnobservedDecisions),
		limit(len(state.Delegations), maxLiveDelegations)); err != nil {
		return nil, err
	}
	if err := l.validateWarmUps(); err != nil {
		return nil, err
	}
	// Evidence of an older version lists none.
	l.startBackend()
	var input, output int64
	for _, record := range slices.Concat(state.Records, state.Decisions) {
		if err := record.Tokens.Validate(); err != nil {
			return nil, errors.Wrap(err, "restore GPT-Live record")
		}
		if record.Tokens.Input > math.MaxInt64-input || record.Tokens.Output > math.MaxInt64-output {
			return nil, errors.Wrap(ErrQuotaOverflow, "restored GPT-Live token totals")
		}
		input, output = input+record.Tokens.Input, output+record.Tokens.Output
	}
	if !finite(state.Seconds) || !finite(state.Paused) || state.Paused > state.Seconds {
		return nil, errors.Wrap(ErrInvalidUsage, "restored GPT-Live usage is invalid")
	}
	insert(l.seen, state.Seen)
	insert(l.recent, state.Recent)
	for id, call := range state.Calls {
		if call == nil {
			return nil, errors.Wrap(ErrInvalidUsage, "restored GPT-Live call is empty")
		}
		call.repair()
		l.calls[id] = call
	}
	if state.Orphan != nil {
		state.Orphan.repair()
	}
	state.Seen, state.Calls = nil, nil
	return l, nil
}
