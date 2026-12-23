package realtime

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReviewLiveCapacityReservesDuration checks that a full ledger still has room for the
// duration of the session.
func TestReviewLiveCapacityReservesDuration(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
	for i := range MaxRecords - 1 {
		_, err := l.Observe([]byte(backendUsage(fmt.Sprintf("r%d", i), "", 1, 1)))
		if i == MaxRecords-2 {
			require.ErrorIs(t, err, ErrLedgerLimit)
		} else {
			require.NoError(t, err)
		}
	}
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":10}}`)
	ledger, estimated := l.Final(testLiveEstimates())
	require.False(t, estimated)
	require.Len(t, ledger.Records, MaxRecords)
	require.Equal(t, Record{Duration: true, Seconds: 10}, ledger.Records[0])
}

// TestReviewLiveSeenStateBound checks that calls without a charge count toward the bound as
// well, and that the state of a stopped session can always be restored.
func TestReviewLiveSeenStateBound(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	for i := range MaxRecords - 1 {
		_, err := l.Observe(fmt.Appendf(nil, `{"type":"response.event","event":{"type":"response.failed","response":{"id":"f%d"}}}`, i))
		if i == MaxRecords-2 {
			require.ErrorIs(t, err, ErrLedgerLimit)
		} else {
			require.NoError(t, err)
		}
	}
	raw, err := l.ExportState()
	require.NoError(t, err)
	_, err = RestoreOpenAILiveLedger(raw)
	require.NoError(t, err)
}

// TestReviewLiveDrainStateIsRestorable checks a session that stopped at its bound while as
// many calls as possible were running: their receipts still arrive and none may be lost
// when another instance takes over.
func TestReviewLiveDrainStateIsRestorable(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
	for i := range MaxPendingResponses {
		observeAll(t, l, fmt.Sprintf(`{"type":"session.delegation.created","delegation":{"id":"d%d","target":"responses","response_id":"p%d"}}`, i, i))
	}
	for i := range MaxRecords - 1 {
		_, _ = l.Observe([]byte(backendUsage(fmt.Sprintf("r%d", i), "", 1, 1)))
	}
	for i := range MaxPendingResponses {
		_, err := l.Observe([]byte(backendUsage(fmt.Sprintf("p%d", i), "", 1, 1)))
		require.ErrorIs(t, err, ErrLedgerLimit)
	}
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":10}}`)
	raw, err := l.ExportState()
	require.NoError(t, err)
	restored, err := RestoreOpenAILiveLedger(raw)
	require.NoError(t, err)
	ledger, estimated := restored.Final(testLiveEstimates())
	require.False(t, estimated)
	require.Len(t, ledger.Records, MaxRecords+MaxPendingResponses)
}

// TestReviewLiveReceiptUsesPendingModel checks that a call keeps the model it started with
// when its receipt names none, also after a restart and a change of the session's model.
func TestReviewLiveReceiptUsesPendingModel(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	observeAll(t, l, `{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"old"}}`,
		`{"type":"session.updated","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna","max_output_tokens":2048}}}}`)
	raw, err := l.ExportState()
	require.NoError(t, err)
	l, err = RestoreOpenAILiveLedger(raw)
	require.NoError(t, err)
	observeAll(t, l, `{"type":"response.event","event":{"type":"response.completed","response":{"id":"old","usage":{"input_tokens":1,"output_tokens":1}}}}`)
	require.Equal(t, "gpt-6-sol", l.state.Records[len(l.state.Records)-1].Model)
}
