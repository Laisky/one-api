package realtime

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
)

// This file accounts for GPT-Live work that the gateway could not observe, read or
// attribute. All of it is charged as a labelled estimate.

const (
	// maxLiveDelegations bounds the remembered delegations: every pending call plus the
	// finished ones whose events a new sideband may replay.
	maxLiveDelegations = MaxPendingResponses + 64
	// maxLiveUnobservedDecisions bounds the assumed Decisions evaluations.
	maxLiveUnobservedDecisions = 1 << 14
	// liveUnidentified prefixes the key of a call that the provider announced without a
	// response ID. No provider ID contains a colon.
	liveUnidentified = "delegation:"
)

// liveDelegation links a delegation to the backend response it currently streams,
// because nested output-item events name only the delegation.
type liveDelegation struct {
	ID       string `json:"id"`
	Response string `json:"response"`
}

// link remembers the response a delegation streams, and drops the placeholder of a call
// that was announced without it. Parameters: delegationID and responseID come from one
// provider event; an empty or oversized delegation ID is not remembered. Returns: none.
func (l *OpenAILiveLedger) link(delegationID, responseID string) {
	if delegationID == "" || len(delegationID) > MaxIdentifierBytes {
		return
	}
	delete(l.calls, liveUnidentified+delegationID)
	links := l.state.Delegations
	drop := -1
	for i, known := range links {
		if known.ID == delegationID {
			drop = i
			break
		}
		if _, pending := l.calls[known.Response]; !pending && drop < 0 && len(links) >= maxLiveDelegations {
			drop = i
		}
	}
	if drop < 0 && len(links) >= maxLiveDelegations {
		drop = 0
	}
	if drop >= 0 {
		links = append(links[:drop:drop], links[drop+1:]...)
	}
	l.state.Delegations = append(links, liveDelegation{ID: delegationID, Response: responseID})
}

// delegated returns the response a delegation currently streams, or empty. Parameters:
// delegationID comes from a provider event.
func (l *OpenAILiveLedger) delegated(delegationID string) string {
	for i := len(l.state.Delegations) - 1; i >= 0; i-- {
		if l.state.Delegations[i].ID == delegationID && delegationID != "" {
			return l.state.Delegations[i].Response
		}
	}
	return ""
}

// observeTool counts one finished hosted tool of a backend call. Parameters: progress
// accumulates the frame's changes, delegationID and responseID name the call as far as
// the provider stated it and raw is the output item. Returns: the updated progress and
// an accounting error. A tool of an unknown call is still charged.
func (l *OpenAILiveLedger) observeTool(progress OpenAILiveProgress, delegationID, responseID string, raw json.RawMessage) (OpenAILiveProgress, error) {
	item, err := decodeLiveOutputItem(raw)
	if err != nil {
		return progress, l.issue("invalid GPT-Live backend output item")
	}
	if item.billableTool() == "" {
		return progress, nil
	}
	if responseID == "" || len(responseID) > MaxIdentifierBytes {
		responseID = l.delegated(delegationID)
	}
	if _, done := l.seen[responseID]; done {
		return progress, nil
	}
	call := l.calls[responseID]
	if call == nil && responseID != "" {
		// The start of this call was not observed. It is pending like any other.
		if progress, err = l.startCall(progress, delegationID, responseID, l.state.Backend); err != nil {
			return progress, err
		}
		call = l.calls[responseID]
	}
	if call != nil {
		if !call.count(item) {
			return progress, l.stop()
		}
		return progress, nil
	}
	if l.state.Orphan == nil {
		l.state.Orphan = &liveCallState{}
	}
	if !l.state.Orphan.count(item) {
		return progress, l.stop()
	}
	return progress, l.issue("GPT-Live hosted tool ran in an unidentified backend call")
}

// startUnidentified tracks a call that the provider announced without a usable response
// ID, until an event of the same delegation names it. Parameters: progress accumulates the frame's changes, delegationID names the
// delegation and settings are the backend settings in force. Returns: the updated
// progress and an accounting error.
func (l *OpenAILiveLedger) startUnidentified(progress OpenAILiveProgress, delegationID string, settings OpenAILiveCall) (OpenAILiveProgress, error) {
	if delegationID == "" || len(delegationID) > MaxIdentifierBytes {
		l.AddUnobservedCalls(1)
		return progress, l.issue("GPT-Live backend call lacks a valid response ID")
	}
	if _, pending := l.calls[l.delegated(delegationID)]; pending {
		return progress, nil
	}
	key := liveUnidentified + delegationID
	if _, known := l.calls[key]; known {
		return progress, nil
	}
	if len(l.calls) >= MaxPendingResponses {
		return progress, l.stop()
	}
	settings.ID = key
	l.calls[key] = &liveCallState{OpenAILiveCall: settings}
	progress.Started = append(progress.Started, settings)
	return progress, nil
}

// AddUnobservedCalls records backend work that may have run while the gateway
// could not observe the session. Parameters: calls is the number of calls to
// assume. Returns: none.
func (l *OpenAILiveLedger) AddUnobservedCalls(calls int) {
	if calls > 0 {
		l.state.Unobserved = min(l.state.Unobserved+calls, MaxPendingResponses)
	}
}

// AddUnobservedDecisions records Decisions evaluations that may have run unobserved.
// Parameters: evaluations is the number to assume. Returns: none.
func (l *OpenAILiveLedger) AddUnobservedDecisions(evaluations int) {
	if evaluations > 0 {
		l.state.UnobservedDecisions = min(l.state.UnobservedDecisions+evaluations, maxLiveUnobservedDecisions)
	}
}

// DeclareDecisions records that the session settings start Decisions evaluations by
// themselves. It takes no parameters.
func (l *OpenAILiveLedger) DeclareDecisions() { l.state.Deciding = true }

// DecisionsDeclared reports whether the session settings start Decisions evaluations,
// which a fork of the session inherits. It takes no parameters.
func (l *OpenAILiveLedger) DecisionsDeclared() bool { return l.state.Deciding }

// Deciding reports whether Decisions evaluations can run in this session: its settings
// start them, or at least one has run. It takes no parameters.
func (l *OpenAILiveLedger) Deciding() bool {
	return l.state.Deciding || len(l.state.Decisions) > 0 || l.state.UnobservedDecisions > 0
}

// LargestDecision returns the largest input of one evaluation observed so far. It takes
// no parameters.
func (l *OpenAILiveLedger) LargestDecision() int64 { return l.state.LargestDecision }

// assumedTools returns the hosted tool use charged for a call without a receipt: at
// least one use of every tool the session declared or has used. Parameters: observed
// counts the calls seen before the receipt was lost. Returns: the counts, or nil.
func (l *OpenAILiveLedger) assumedTools(observed map[string]int64) map[string]int64 {
	tools := map[string]int64{}
	for tool := range l.state.ToolPrices {
		tools[tool] = 1
	}
	for _, record := range l.state.Records {
		for tool := range record.Tools {
			tools[tool] = 1
		}
	}
	for tool, count := range observed {
		tools[tool] = max(count, 1)
	}
	if len(tools) == 0 {
		return nil
	}
	return tools
}

// unobservedDecisions prices assumed evaluations. Parameters: input is the size of one
// evaluation. Returns: the records, none of which reaches a long-context price that no
// single evaluation would.
func (l *OpenAILiveLedger) unobservedDecisions(input int64) []Record {
	var out []Record
	if input <= 0 {
		return nil
	}
	batch := max(1, maxLiveDecisionInput/input)
	for left := int64(l.state.UnobservedDecisions); left > 0; left -= batch {
		// The input may have been written to the prompt cache, which costs the most.
		tokens := min(batch, left) * input
		out = append(out, Record{Model: LiveDecisionModel, Estimate: "decisions_unobserved",
			Tokens: Tokens{Input: tokens, Text: tokens, CacheWrite: tokens}})
	}
	return out
}

// decodeLiveOutputItem reads the billing facts of an output item. Parameters: raw is the
// item. Returns: the item; an action of an unexpected type is ignored, because only web
// searches have one that changes the price.
func decodeLiveOutputItem(raw json.RawMessage) (liveOutputItem, error) {
	var wire struct {
		ID     string          `json:"id"`
		Type   string          `json:"type"`
		Action json.RawMessage `json:"action"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return liveOutputItem{}, errors.Wrap(err, "decode GPT-Live output item")
	}
	item := liveOutputItem{ID: wire.ID, Type: wire.Type}
	var action struct {
		Type string `json:"type"`
	}
	if len(wire.Action) > 0 && json.Unmarshal(wire.Action, &action) == nil {
		item.Action = action.Type
	}
	return item, nil
}
