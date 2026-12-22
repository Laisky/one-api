package realtime

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// observeAll feeds frames to l and requires each to be accepted. It takes a
// test handle, ledger and frames and returns the accumulated progress.
func observeAll(t *testing.T, l *OpenAILiveLedger, frames ...string) []OpenAILiveProgress {
	t.Helper()
	var out []OpenAILiveProgress
	for _, frame := range frames {
		progress, err := l.Observe([]byte(frame))
		require.NoError(t, err, frame)
		out = append(out, progress)
	}
	return out
}

// TestOpenAILiveLedgerDurationSnapshots checks that cumulative snapshots
// replace each other and that session.closed confirms the final split.
func TestOpenAILiveLedgerDurationSnapshots(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	progress := observeAll(t, l,
		`{"type":"session.started","session":{"id":"live_1","model":"gpt-live-1.2"}}`,
		`{"type":"session.usage.updated","usage":{"seconds":30,"active_seconds":30,"paused_seconds":0}}`,
		`{"type":"session.usage.updated","usage":{"seconds":75,"active_seconds":60,"paused_seconds":15}}`,
		`{"type":"session.closed","reason":"close_requested","usage":{"seconds":90,"active_seconds":70,"paused_seconds":20}}`,
	)
	require.True(t, progress[3].Closed)
	l.Finish()
	require.False(t, l.Ledger.HasUsageGap())
	require.Equal(t, []Record{{Duration: true, Seconds: 70, PausedSeconds: 20}}, l.Ledger.Records)
	seconds, paused, ok := l.Snapshot()
	require.True(t, ok)
	require.InDelta(t, 90, seconds, 1e-12)
	require.InDelta(t, 20, paused, 1e-12)
}

// TestOpenAILiveLedgerUsageEdgeCases covers snapshots that must never lower
// the bill or price unexplained time at the cheaper paused rate.
func TestOpenAILiveLedgerUsageEdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("regression keeps larger snapshot", func(t *testing.T) {
		l := NewOpenAILiveLedger()
		observeAll(t, l, `{"type":"session.usage.updated","usage":{"seconds":50}}`)
		_, err := l.Observe([]byte(`{"type":"session.usage.updated","usage":{"seconds":40}}`))
		require.ErrorIs(t, err, ErrIncompleteUsage)
		observeAll(t, l, `{"type":"session.closed","usage":{"seconds":50}}`)
		l.Finish()
		require.Equal(t, []Record{{Duration: true, Seconds: 50}}, l.Ledger.Records)
		require.False(t, l.Ledger.HasUsageGap())
	})
	t.Run("paused above total bills all active", func(t *testing.T) {
		l := NewOpenAILiveLedger()
		observeAll(t, l, `{"type":"session.closed","usage":{"seconds":10,"paused_seconds":11}}`)
		l.Finish()
		require.Equal(t, []Record{{Duration: true, Seconds: 10}}, l.Ledger.Records)
	})
	t.Run("missing breakdown bills all active", func(t *testing.T) {
		l := NewOpenAILiveLedger()
		observeAll(t, l, `{"type":"session.closed","usage":{"seconds":12}}`)
		l.Finish()
		require.Equal(t, []Record{{Duration: true, Seconds: 12}}, l.Ledger.Records)
	})
	t.Run("closed without usage after a snapshot is a gap", func(t *testing.T) {
		l := NewOpenAILiveLedger()
		observeAll(t, l, `{"type":"session.usage.updated","usage":{"seconds":20}}`)
		_, err := l.Observe([]byte(`{"type":"session.closed","reason":"connection_lost"}`))
		require.ErrorIs(t, err, ErrIncompleteUsage)
		l.Finish()
		require.True(t, l.Ledger.HasUsageGap(), "a stale snapshot must not pass as final usage")
		require.Equal(t, []Record{{Duration: true, Seconds: 20}}, l.Ledger.Records)
	})
	t.Run("connection lost before close is a gap", func(t *testing.T) {
		l := NewOpenAILiveLedger()
		observeAll(t, l, `{"type":"session.started","session":{}}`, `{"type":"session.usage.updated","usage":{"seconds":5}}`)
		l.Finish()
		require.True(t, l.Ledger.HasUsageGap())
	})
	t.Run("refused before start bills nothing", func(t *testing.T) {
		l := NewOpenAILiveLedger()
		observeAll(t, l, `{"type":"error","error":{"type":"invalid_request_error","code":"invalid_model","message":"bad"}}`)
		l.Finish()
		require.False(t, l.Ledger.HasUsageGap())
		require.Empty(t, l.Ledger.Records)
	})
	t.Run("invalid usage is a gap", func(t *testing.T) {
		l := NewOpenAILiveLedger()
		_, err := l.Observe([]byte(`{"type":"session.usage.updated","usage":{"seconds":-1}}`))
		require.ErrorIs(t, err, ErrIncompleteUsage)
		observeAll(t, l, `{"type":"session.closed","usage":{"seconds":3}}`)
		l.Finish()
		require.True(t, l.Ledger.HasUsageGap())
	})
}

// TestOpenAILiveLedgerBackendReceipts checks delegated Responses receipts are
// billed once per response ID under the backend model, and that a started but
// unreceipted backend call keeps a usage gap.
func TestOpenAILiveLedgerBackendReceipts(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	progress := observeAll(t, l,
		`{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`,
		`{"type":"session.delegation.created","delegation":{"id":"del_1","target":"responses","response_id":"resp_1"}}`,
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.created","response":{"id":"resp_1","output":[]}}}`,
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.completed","response":{"id":"resp_1","output":[],"usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":200},"output_tokens":300,"output_tokens_details":{"reasoning_tokens":100},"total_tokens":1500}}}}`,
		`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":1200,"output_tokens":300}}}}`,
		`{"type":"session.delegation.created","delegation":{"id":"del_2","target":"responses","response_id":"resp_2"}}`,
		`{"type":"session.delegation.created","delegation":{"id":"del_3","target":"client"}}`,
		`{"type":"session.closed","usage":{"seconds":40,"active_seconds":40,"paused_seconds":0}}`,
	)
	require.True(t, progress[1].Delegated)
	require.Len(t, progress[3].NewRecords, 1)
	require.Empty(t, progress[4].NewRecords, "a repeated receipt is billed once")
	require.True(t, progress[5].Delegated)
	require.False(t, progress[6].Delegated, "client delegation has no provider backend charge")
	want := Record{Model: "gpt-6-sol", Tokens: Tokens{Input: 1200, Text: 1200, CachedText: 200, Output: 300, OutputText: 300, ReasoningTokens: 100}}
	require.Equal(t, want, progress[3].NewRecords[0])
	l.Finish()
	require.True(t, l.Ledger.HasUsageGap(), "resp_2 never reported usage")
	require.Equal(t, []Record{want, {Duration: true, Seconds: 40}}, l.Ledger.Records)
}

// TestOpenAILiveLedgerBackendModelFromReceipt prefers the receipt's model and
// treats a failed response without usage as no work.
func TestOpenAILiveLedgerBackendModelFromReceipt(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	progress := observeAll(t, l,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_a"}}`,
		`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_a","model":"gpt-6-luna","usage":{"input_tokens":10,"output_tokens":5}}}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_b"}}`,
		`{"type":"response.event","event":{"type":"response.failed","response":{"id":"resp_b"}}}`,
		`{"type":"session.closed","usage":{"seconds":1}}`,
	)
	require.Equal(t, "gpt-6-luna", progress[1].NewRecords[0].Model)
	l.Finish()
	require.False(t, l.Ledger.HasUsageGap())

	unknown := NewOpenAILiveLedger()
	_, err := unknown.Observe([]byte(`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_c","usage":{"input_tokens":1,"output_tokens":1}}}}`))
	require.ErrorIs(t, err, ErrIncompleteUsage, "a receipt without any known backend model cannot be priced")
	unknown.Finish()
	require.True(t, unknown.Ledger.HasUsageGap())
}

// TestOpenAILiveDurationCost prices active and paused seconds at their own
// rates and rejects invalid durations.
func TestOpenAILiveDurationCost(t *testing.T) {
	t.Parallel()
	cost, err := Cost(Record{Duration: true, Seconds: 90, PausedSeconds: 30}, Rates{Second: 2, PausedSecond: 0.5})
	require.NoError(t, err)
	require.InDelta(t, 195, cost, 1e-12)
	_, err = Cost(Record{Duration: true, Seconds: 1, PausedSeconds: -1}, Rates{Second: 1, PausedSecond: 1})
	require.ErrorIs(t, err, ErrInvalidUsage)
}

// TestOpenAILiveLedgerReplayedDelegationFundedOnce checks that a sideband
// replay of session.delegation.created does not report the same backend call
// twice, before or after its receipt.
func TestOpenAILiveLedgerReplayedDelegationFundedOnce(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	created := `{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_r"}}`
	progress := observeAll(t, l, created, created,
		`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_r","model":"gpt-6-sol","usage":{"input_tokens":2,"output_tokens":1}}}}`,
		created)
	require.True(t, progress[0].Delegated)
	require.False(t, progress[1].Delegated, "a replayed notice must not fund the call twice")
	require.Len(t, progress[2].NewRecords, 1)
	require.False(t, progress[3].Delegated, "a notice after the receipt is a replay")
}

// TestOpenAILiveLedgerStateRoundTrip checks that an adopted ledger keeps
// receipts, dedup keys, pending calls and the usage snapshot.
func TestOpenAILiveLedgerStateRoundTrip(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	observeAll(t, l,
		`{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_1"}}`,
		`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":10,"output_tokens":4}}}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_2"}}`,
		`{"type":"session.usage.updated","usage":{"seconds":40,"active_seconds":30,"paused_seconds":10}}`,
	)
	state, err := l.ExportState()
	require.NoError(t, err)
	restored, err := RestoreOpenAILiveLedger(state)
	require.NoError(t, err)
	require.Equal(t, 1, restored.PendingBackend())
	progress := observeAll(t, restored,
		`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":10,"output_tokens":4}}}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_2"}}`,
		`{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_2","usage":{"input_tokens":3,"output_tokens":1}}}}`,
		`{"type":"session.closed","usage":{"seconds":50,"active_seconds":40,"paused_seconds":10}}`,
	)
	require.Empty(t, progress[0].NewRecords, "a replayed receipt is not billed twice after adoption")
	require.False(t, progress[1].Delegated, "a replayed delegation is not funded twice after adoption")
	require.Len(t, progress[2].NewRecords, 1)
	restored.Finish()
	require.False(t, restored.Ledger.HasUsageGap())
	require.Len(t, restored.Ledger.Records, 3)
	require.Equal(t, Record{Duration: true, Seconds: 40, PausedSeconds: 10}, restored.Ledger.Records[2])

	_, err = RestoreOpenAILiveLedger([]byte(`{"records":[{"tokens":{"input_tokens":1,"output_tokens":0,"text_tokens":1}}],"input_tokens":5}`))
	require.Error(t, err, "inconsistent totals are refused, never restored as a cheaper ledger")
}

// TestOpenAILiveLedgerVideoSurchargeUpperBound checks that a video session
// bills the surcharge on every active second, never on paused time.
func TestOpenAILiveLedgerVideoSurchargeUpperBound(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetVideo(true)
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":100,"active_seconds":80,"paused_seconds":20}}`)
	state, err := NewOpenAILiveLedger().ExportState()
	require.NoError(t, err)
	require.NotContains(t, string(state), "video")
	l.Finish()
	require.Equal(t, []Record{{Duration: true, Seconds: 80, PausedSeconds: 20, VideoSeconds: 80}}, l.Ledger.Records)
}
