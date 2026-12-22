package realtime

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestReviewLiveCapacityReservesDuration(t *testing.T) {
	l := NewOpenAILiveLedger()
	for i := 0; i < MaxRecords-1; i++ {
		frame := fmt.Sprintf(`{"type":"response.event","event":{"type":"response.completed","response":{"id":"r%d","model":"gpt-6-sol","usage":{"input_tokens":1,"output_tokens":1}}}}`, i)
		_, err := l.Observe([]byte(frame))
		if i == MaxRecords-2 {
			require.ErrorIs(t, err, ErrLedgerLimit)
		} else {
			require.NoError(t, err)
		}
	}
	_, err := l.Observe([]byte(`{"type":"session.closed","usage":{"seconds":10}}`))
	require.NoError(t, err)
	l.Finish()
	require.Len(t, l.Ledger.Records, MaxRecords)
	require.Equal(t, Record{Duration: true, Seconds: 10}, l.Ledger.Records[MaxRecords-1])
}
func TestReviewLiveSeenStateBound(t *testing.T) {
	l := NewOpenAILiveLedger()
	for i := 0; i < MaxRecords; i++ {
		frame := fmt.Sprintf(`{"type":"response.event","event":{"type":"response.failed","response":{"id":"f%d"}}}`, i)
		_, err := l.Observe([]byte(frame))
		if i == MaxRecords-1 {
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
func TestReviewLiveReceiptUsesPendingModel(t *testing.T) {
	l := NewOpenAILiveLedger()
	observeAll(t, l, `{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol","max_output_tokens":512}}}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"old"}}`,
		`{"type":"session.updated","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-luna","max_output_tokens":2048}}}}`)
	raw, err := l.ExportState()
	require.NoError(t, err)
	l, err = RestoreOpenAILiveLedger(raw)
	require.NoError(t, err)
	progress := observeAll(t, l, `{"type":"response.event","event":{"type":"response.completed","response":{"id":"old","usage":{"input_tokens":1,"output_tokens":1}}}}`)
	require.Equal(t, "gpt-6-sol", progress[0].NewRecords[0].Model)
}
