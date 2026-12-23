package realtime

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// liveTool renders a finished hosted tool that names only its delegation. Parameters:
// delegation, id and kind describe it.
func liveTool(delegation, id, kind string) string {
	return fmt.Sprintf(`{"type":"response.event","delegation_id":%q,"event":{"type":"response.output_item.done","item":{"id":%q,"type":%q}}}`, delegation, id, kind)
}

// liveCall renders the notice of a delegated call. Parameters: delegation and response
// are its IDs, response is empty when the provider does not state it.
func liveCall(delegation, response string) string {
	return fmt.Sprintf(`{"type":"session.delegation.created","delegation":{"id":%q,"target":"responses","response_id":%q}}`, delegation, response)
}

// restored exports l and returns the ledger another instance restores from it.
func restored(t *testing.T, l *OpenAILiveLedger) *OpenAILiveLedger {
	t.Helper()
	state, err := l.ExportState()
	require.NoError(t, err)
	out, err := RestoreOpenAILiveLedger(state)
	require.NoError(t, err)
	return out
}

// TestOpenAILiveLedgerToolsAcrossRestart checks that hosted tools which name only their
// delegation are charged once to the right call, also when a restart lies between the
// call and the tool, and that a replay after the receipt changes nothing.
func TestOpenAILiveLedgerToolsAcrossRestart(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
	// One delegation streams two responses in turn.
	observeAll(t, l, liveCall("del_1", "resp_1"), liveTool("del_1", "fs_1", "file_search_call"), backendUsage("resp_1", "", 1, 1), liveCall("del_1", "resp_2"))
	l = restored(t, l)
	observeAll(t, l, liveTool("del_1", "ci_1", "code_interpreter_call"))
	l = restored(t, l)
	observeAll(t, l, liveTool("del_1", "ci_1", "code_interpreter_call"), liveTool("del_1", "ci_2", "code_interpreter_call"), backendUsage("resp_2", "", 2, 2))
	l = restored(t, l)
	observeAll(t, l, liveTool("del_1", "ci_2", "code_interpreter_call"), `{"type":"session.closed","usage":{"seconds":0}}`)
	ledger, estimated := l.Final(testLiveEstimates())
	require.False(t, estimated)
	require.Len(t, ledger.Records, 2)
	require.Equal(t, map[string]int64{"file_search": 1}, ledger.Records[0].Tools)
	require.Equal(t, map[string]int64{"code_interpreter": 2}, ledger.Records[1].Tools)
}

// TestOpenAILiveLedgerManyDelegations checks that a long session forgets only finished
// delegations: a call that is still running keeps its tools.
func TestOpenAILiveLedgerManyDelegations(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
	observeAll(t, l, liveCall("del_slow", "resp_slow"))
	for i := range maxLiveDelegations + 10 {
		observeAll(t, l, liveCall(fmt.Sprintf("del_%d", i), fmt.Sprintf("resp_%d", i)), backendUsage(fmt.Sprintf("resp_%d", i), "", 1, 1))
	}
	require.Len(t, l.state.Delegations, maxLiveDelegations)
	l = restored(t, l)
	last := maxLiveDelegations + 9
	observeAll(t, l, liveTool("del_slow", "fs_1", "file_search_call"), liveTool(fmt.Sprintf("del_%d", last), "fs_2", "file_search_call"))
	observeAll(t, l, backendUsage("resp_slow", "", 1, 1))
	require.Equal(t, map[string]int64{"file_search": 1}, l.state.Records[len(l.state.Records)-1].Tools)
	ledger, _ := l.Final(OpenAILiveEstimates{})
	for _, record := range ledger.Records {
		require.Empty(t, record.Estimate, "the replayed tool of a finished call is not charged again")
	}
}

// TestOpenAILiveLedgerUnidentifiedWork checks work that the provider reports without
// saying to which response it belongs: it is charged, once, as an estimate.
func TestOpenAILiveLedgerUnidentifiedWork(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		frames []string
		want   []Record
		clean  bool
	}{
		"tool of an unknown delegation": {frames: []string{liveTool("del_x", "fs_1", "file_search_call"), liveTool("del_x", "fs_1", "file_search_call"), liveTool("del_x", "msg_1", "message")},
			want: []Record{{Model: "gpt-6-sol", Tools: map[string]int64{"file_search": 1}, Estimate: "backend_call_unidentified"}}},
		"tool of an unannounced response": {frames: []string{
			`{"type":"response.event","event":{"type":"response.output_item.done","response_id":"resp_9","item":{"id":"fs_1","type":"file_search_call"}}}`},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 7, Text: 7}, Tools: map[string]int64{"file_search": 1}, Estimate: "backend_receipt_missing"}}},
		"call without a response ID": {frames: []string{liveCall("del_1", ""), liveCall("del_1", "")},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 7, Text: 7}, Estimate: "backend_receipt_missing"}}},
		"call identified later": {frames: []string{liveCall("del_1", ""),
			`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.created","response":{"id":"resp_1"}}}`,
			liveCall("del_1", ""), strings.Replace(backendUsage("resp_1", "", 3, 2), `"type":"response.event"`, `"type":"response.event","delegation_id":"del_1"`, 1)},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 3, Text: 3, Output: 2, OutputText: 2}}}, clean: true},
		"call without any ID": {frames: []string{liveCall("", "")},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 7, Text: 7}, Estimate: "backend_work_unobserved"}}},
		"unreadable delegation": {frames: []string{`{"type":"session.delegation.created","delegation":"del_1"}`},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 7, Text: 7}, Estimate: "backend_work_unobserved"}}},
		"unreadable receipt": {frames: []string{`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_1","usage":[]}}}`},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 7, Text: 7}, Estimate: "backend_receipt_missing"}}},
		"response cut short": {frames: []string{`{"type":"response.event","event":{"type":"response.cancelled","response":{"id":"resp_1"}}}`},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 7, Text: 7}, Estimate: "backend_receipt_missing"}}},
		"items of new shapes": {frames: []string{
			`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"id":"x","type":"future_call","action":"press"}}}`,
			`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_1","output":[{"id":"x","type":"future_call","action":"press"},"text"],"usage":{"input_tokens":3,"output_tokens":2}}}}`},
			want: []Record{{Model: "gpt-6-sol", Tokens: Tokens{Input: 3, Text: 3, Output: 2, OutputText: 2}}}, clean: true},
	} {
		t.Run(name, func(t *testing.T) {
			l := NewOpenAILiveLedger()
			l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
			for _, frame := range append(tc.frames, `{"type":"session.closed","usage":{"seconds":0}}`) {
				if _, err := l.Observe([]byte(frame)); err != nil {
					require.ErrorIs(t, err, ErrIncompleteUsage)
				}
				l = restored(t, l)
			}
			ledger, estimated := l.Final(testLiveEstimates())
			require.Equal(t, tc.want, ledger.Records)
			require.Equal(t, !tc.clean, estimated)
			for _, call := range l.Pending() {
				require.NotContains(t, call.ID, liveUnidentified, "only real response IDs can be looked up")
			}
		})
	}
}

// TestOpenAILiveLedgerAssumedTools checks that a call without a receipt is charged one
// use of every hosted tool the session declared or has used, at the declared price.
func TestOpenAILiveLedgerAssumedTools(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
	l.DeclareTools([]string{"code_interpreter_4g", "web_search"})
	observeAll(t, l, liveCall("del_1", "resp_1"), liveTool("del_1", "fs_1", "file_search_call"), backendUsage("resp_1", "", 1, 1),
		liveCall("del_2", "resp_2"), liveTool("del_2", "ws_1", "web_search_call"), liveTool("del_2", "ws_2", "web_search_call"),
		`{"type":"session.closed","usage":{"seconds":0}}`)
	l.AddUnobservedCalls(1)
	ledger, _ := restored(t, l).Final(testLiveEstimates())
	require.Len(t, ledger.Records, 3)
	require.Equal(t, map[string]int64{"file_search": 1}, ledger.Records[0].Tools, "a receipt is charged as reported")
	require.Equal(t, map[string]int64{"file_search": 1, "code_interpreter_4g": 1, "web_search": 2}, ledger.Records[1].Tools)
	require.Equal(t, map[string]int64{"file_search": 1, "code_interpreter_4g": 1, "web_search": 1}, ledger.Records[2].Tools)
}

// TestOpenAILiveLedgerUnobservedDecisions checks which sessions can run Decisions, that
// unreadable evaluations are assumed once, and that no assumed record reaches a
// long-context price.
func TestOpenAILiveLedgerUnobservedDecisions(t *testing.T) {
	t.Parallel()
	for name, frame := range map[string]string{
		"triggers":   `{"type":"session.updated","session":{"triggers":[{"type":"x"}]}}`,
		"delegation": `{"type":"session.started","session":{"delegation":{"type":"decisions"}}}`,
	} {
		l := NewOpenAILiveLedger()
		observeAll(t, l, `{"type":"session.started","session":{"triggers":[],"delegation":{"type":"client"}}}`)
		require.False(t, l.Deciding(), name)
		observeAll(t, l, frame)
		require.True(t, restored(t, l).DecisionsDeclared(), name)
	}

	l := NewOpenAILiveLedger()
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":0}}`,
		`{"type":"decision.event","event_id":"d1","event":{"decision":{"usage":{"input_tokens":20000,"output_tokens":0}}}}`)
	require.True(t, l.Deciding())
	require.False(t, l.DecisionsDeclared(), "a manual evaluation is not a setting that a fork inherits")
	for range 2 {
		for _, frame := range []string{`{"type":"decision.event","event_id":"d2","event":{"decision":{}}}`, `{"type":"decision.event","event_id":"d3","event":{"decision":{"usage":{"input_tokens":1}}}}`,
			`{"type":"decision.event","event_id":"d4","event":[]}`} {
			_, _ = l.Observe([]byte(frame))
		}
	}
	require.Equal(t, 3, l.state.UnobservedDecisions, "a replayed event is assumed once")
	l.AddUnobservedDecisions(10)
	l = restored(t, l)
	require.Equal(t, int64(20_000), l.LargestDecision())
	estimates := testLiveEstimates()
	estimates.DecisionInput = 20_000
	ledger, estimated := l.Final(estimates)
	require.True(t, estimated)
	require.Len(t, ledger.Records, 4, "one observed record and 13 evaluations in batches of six")
	var assumed int64
	for _, record := range ledger.Records[1:] {
		require.Equal(t, LiveDecisionModel, record.Model)
		require.LessOrEqual(t, record.Tokens.Input, int64(maxLiveDecisionInput))
		require.Equal(t, record.Tokens.Input, record.Tokens.CacheWrite)
		assumed += record.Tokens.Input
	}
	require.Equal(t, int64(13*20_000), assumed)
}
