package controller

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/realtime"
)

// liveToolFloorCase is one function-result timing scenario. behavior is the
// declared FunctionDeclaration behavior ("" omits the field); closeFirst ends
// the calling turn with its receipt before the result arrives; continuation
// streams model output after the result; interrupt sends an interruption
// before the calling turn's receipt; laterReceipt adds a receipt for a turn
// that starts after the result; estimated is whether the result must stay
// unreceipted and settle at the funded estimate.
type liveToolFloorCase struct {
	name         string
	behavior     string
	balance      int64
	closeFirst   bool
	continuation bool
	interrupt    bool
	laterReceipt bool
	forwarded    bool
	estimated    bool
}

// TestGeminiLiveFunctionResultReceiptFloor checks which receipt may cover a
// forwarded function result. Only an explicitly BLOCKING result answering a
// call of the still-open turn, followed by model output in that turn before
// any interruption, is covered by that turn's receipt; every other result
// needs a receipt for a turn that starts after it, and without one the session
// settles at the measured receipts plus the result's input estimate instead of
// serving the result unbilled. A result that is not silent makes the provider go
// on, so when the connection then breaks, the turn it may have started costs what
// was reserved for it: the conversation read again and the output allowance. Parameters: t owns real loopback sockets and
// the in-memory user/token ledger. Returns: none.
func TestGeminiLiveFunctionResultReceiptFloor(t *testing.T) {
	const measured = int64(30_000)
	for _, tc := range []liveToolFloorCase{
		{name: "nonblocking_late_result_without_later_receipt", behavior: "NON_BLOCKING", balance: 100_000, closeFirst: true, forwarded: true, estimated: true},
		{name: "nonblocking_underfunded_result_is_not_forwarded", behavior: "NON_BLOCKING", balance: 50_000, closeFirst: true},
		{name: "nonblocking_late_result_with_later_receipt", behavior: "NON_BLOCKING", balance: 100_000, closeFirst: true, laterReceipt: true, forwarded: true},
		{name: "nonblocking_same_turn_result_without_later_receipt", behavior: "NON_BLOCKING", balance: 100_000, forwarded: true, estimated: true},
		{name: "nonblocking_same_turn_result_with_model_output", behavior: "NON_BLOCKING", balance: 100_000, continuation: true, forwarded: true, estimated: true},
		{name: "nonblocking_same_turn_result_with_later_receipt", behavior: "NON_BLOCKING", balance: 100_000, laterReceipt: true, forwarded: true},
		{name: "default_behavior_same_turn_result_without_later_receipt", balance: 100_000, forwarded: true, estimated: true},
		{name: "blocking_consumed_result_is_covered_by_its_receipt", behavior: "BLOCKING", balance: 100_000, continuation: true, forwarded: true},
		{name: "blocking_result_without_model_output", behavior: "BLOCKING", balance: 100_000, forwarded: true, estimated: true},
		{name: "blocking_result_after_its_turn_closed", behavior: "BLOCKING", balance: 100_000, closeFirst: true, forwarded: true, estimated: true},
		{name: "blocking_result_of_interrupted_turn", behavior: "BLOCKING", balance: 100_000, interrupt: true, forwarded: true, estimated: true},
		{name: "blocking_result_consumed_before_interruption", behavior: "BLOCKING", balance: 100_000, continuation: true, interrupt: true, forwarded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runLiveToolFloorCase(t, tc, measured)
		})
	}
}

// runLiveToolFloorCase drives one scenario through the production Live route
// and asserts its single settlement. Parameters: t owns the scenario, tc is
// the scenario and measured is the quota of the calling turn's receipt.
// Returns: none.
func runLiveToolFloorCase(t *testing.T, tc liveToolFloorCase, measured int64) {
	t.Helper()
	behavior, scheduling := "", ""
	if tc.behavior != "" {
		behavior = `"behavior":"` + tc.behavior + `",`
	}
	if tc.behavior == "NON_BLOCKING" {
		scheduling = `,"scheduling":"SILENT"`
	}
	setup := `{"setup":{"model":"` + liveBudgetModel + `","tools":[{"functionDeclarations":[{"name":"lookup",` + behavior + `"parameters":{"type":"OBJECT","properties":{"query":{"type":"STRING"}}}}]}]}}`
	response := liveToolResponse(`"response":{"result":"` + strings.Repeat("x", 40_000) + `"` + scheduling + `}`)
	require.True(t, json.Valid([]byte(response)), "the native function response is valid JSON")

	receipt := liveReceiptFrame(8000, 0, 0, 12000, 0, 0)
	calls, answers := []string{liveLookupCall}, []string{}
	if tc.closeFirst {
		calls = append(calls, receipt)
	}
	if tc.continuation {
		answers = append(answers, `{"serverContent":{"modelTurn":{"parts":[{"text":"looked up"}]}}}`)
	}
	if tc.interrupt {
		answers = append(answers, liveInterrupted)
	}
	if !tc.closeFirst {
		answers = append(answers, receipt)
	}
	if tc.laterReceipt {
		answers = append(answers, liveReceiptFrame(60000, 0, 0, 1, 0, 0))
	}
	// The provider disconnects after the scripted receipts, without invented usage.
	env := newLiveBudgetEnv(t, liveBudgetOptions{Balance: tc.balance, Script: map[int][]string{1: calls, 2: answers}, Final: 2}, nil)
	conn := env.connect(setup)
	sendLive(t, conn, liveTextFrame(600))
	for _, frame := range calls {
		_, got, err := conn.ReadMessage()
		require.NoError(t, err)
		require.Equal(t, frame, string(got))
	}
	sendLive(t, conn, response)
	reason := awaitClose(conn, 3*time.Second)
	row := env.settled()
	frames := env.received()
	require.Equal(t, tc.forwarded, len(frames) == 2, "provider dispatch decision")
	if tc.forwarded {
		require.True(t, frames[1].JSON == response, "funded result is forwarded unchanged")
	} else {
		require.Equal(t, liveQuotaCloseReason, reason)
	}
	rawAudit, err := json.Marshal(row.Metadata["realtime_usage"])
	require.NoError(t, err)
	var audit realtime.AuditSnapshot
	require.NoError(t, json.Unmarshal(rawAudit, &audit))
	receipts := 1
	if tc.laterReceipt {
		receipts = 2
	}
	require.Equal(t, receipts, audit.ReceiptCount)
	require.Len(t, audit.SampleRecords, receipts)
	require.EqualValues(t, 8000, audit.SampleRecords[0].Tokens.Input)
	require.EqualValues(t, 12000, audit.SampleRecords[0].Tokens.Output)

	if tc.estimated {
		unseen := 0.0
		if scheduling == "" {
			unseen = 20_000*1.5 + 3_000*6
		}
		want := measured + int64(math.Ceil(float64(len(response))*liveBudgetTextQuotaPerToken+unseen))
		require.EqualValues(t, want, row.Quota, "completed receipt plus the unreceipted result's input evidence is retained")
		require.GreaterOrEqual(t, int64(row.Quota), measured+int64(math.Ceil(40_000.0/4*liveBudgetTextQuotaPerToken)), "independent weak token bound is retained")
		require.LessOrEqual(t, float64(row.Quota), row.Metadata["realtime_budget_reserved"].(float64), "estimated charge never exceeds prepaid reservation")
		require.EqualValues(t, measured, row.Metadata["realtime_observed_quota"], "prior measured receipt stays authoritative")
		require.Equal(t, false, row.Metadata["realtime_billing_complete"])
		require.Equal(t, true, row.Metadata[model.LogMetadataKeyEstimatedCharge])
		return
	}
	want := measured
	if tc.laterReceipt {
		want = int64(math.Ceil(float64(measured) + liveReceiptQuota(60000, 0, 0, 1, 0, 0)))
	}
	require.EqualValues(t, want, row.Quota, "complete receipts refund unused headroom")
	require.Equal(t, true, row.Metadata["realtime_billing_complete"])
	require.Nil(t, row.Metadata[model.LogMetadataKeyEstimatedCharge])
}
