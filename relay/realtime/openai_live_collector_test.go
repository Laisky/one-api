package realtime

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// observeAll feeds frames to l and requires each to be accepted. It takes a
// test handle, ledger and frames and returns the progress of each frame.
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

// testLiveEstimates bounds missing evidence at 1000 session seconds and 7 input
// plus the call's own output limit.
func testLiveEstimates() OpenAILiveEstimates {
	return OpenAILiveEstimates{Seconds: 1000, Call: func(call OpenAILiveCall) Record {
		return Record{Model: call.Model, ServiceTier: call.ServiceTier,
			Tokens: Tokens{Input: 7, Text: 7, Output: call.MaxOutput, OutputText: call.MaxOutput}}
	}}
}

// backendUsage renders a nested completed response. Parameters: id names the
// response and fields are extra response members with a trailing comma.
func backendUsage(id, fields string, input, output int) string {
	return fmt.Sprintf(`{"type":"response.event","event":{"type":"response.completed","response":{"id":%q,%s"usage":{"input_tokens":%d,"output_tokens":%d}}}}`, id, fields, input, output)
}

// TestOpenAILiveLedgerDuration covers which duration a session is charged for
// under complete, partial, contradictory and missing usage.
func TestOpenAILiveLedgerDuration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		frames    []string
		want      []Record
		estimated bool
	}{
		{name: "snapshots replace each other", frames: []string{
			`{"type":"session.started","session":{"id":"live_1"}}`,
			`{"type":"session.usage.updated","usage":{"seconds":30,"active_seconds":30,"paused_seconds":0}}`,
			`{"type":"session.closed","usage":{"seconds":90,"active_seconds":70,"paused_seconds":20}}`,
		}, want: []Record{{Duration: true, Seconds: 70, PausedSeconds: 20}}},
		{name: "regression keeps the larger snapshot", frames: []string{
			`{"type":"session.usage.updated","usage":{"seconds":50}}`, `{"type":"session.usage.updated","usage":{"seconds":40}}`,
			`{"type":"session.closed","usage":{"seconds":50}}`,
		}, want: []Record{{Duration: true, Seconds: 50}}},
		{name: "final usage below a snapshot is not final", frames: []string{
			`{"type":"session.usage.updated","usage":{"seconds":50}}`, `{"type":"session.closed","usage":{"seconds":40}}`,
		}, want: []Record{{Duration: true, Seconds: 1000, Estimate: "unconfirmed_session_duration"}}, estimated: true},
		{name: "impossible pause bills all active", frames: []string{`{"type":"session.closed","usage":{"seconds":10,"paused_seconds":11}}`},
			want: []Record{{Duration: true, Seconds: 10}}},
		{name: "missing breakdown bills all active", frames: []string{`{"type":"session.closed","usage":{"seconds":12}}`},
			want: []Record{{Duration: true, Seconds: 12}}},
		{name: "active above the total is charged", frames: []string{`{"type":"session.closed","usage":{"seconds":10,"active_seconds":14,"paused_seconds":2}}`},
			want: []Record{{Duration: true, Seconds: 14, PausedSeconds: 2}}},
		{name: "closed without usage", frames: []string{`{"type":"session.usage.updated","usage":{"seconds":20}}`, `{"type":"session.closed","reason":"connection_lost"}`},
			want: []Record{{Duration: true, Seconds: 1000, Estimate: "unconfirmed_session_duration"}}, estimated: true},
		{name: "lost connection keeps the paused part", frames: []string{`{"type":"session.usage.updated","usage":{"seconds":50,"active_seconds":20,"paused_seconds":30}}`},
			want: []Record{{Duration: true, Seconds: 970, PausedSeconds: 30, Estimate: "unconfirmed_session_duration"}}, estimated: true},
		{name: "negative usage", frames: []string{`{"type":"session.usage.updated","usage":{"seconds":-1}}`, `{"type":"session.closed","usage":{"seconds":3}}`},
			want: []Record{{Duration: true, Seconds: 3}}},
		{name: "refused before start", frames: []string{`{"type":"error","error":{"code":"invalid_model"}}`}},
		{name: "error after start is not a refusal", frames: []string{`{"type":"session.started","session":{}}`, `{"type":"error","error":{"code":"x"}}`},
			want: []Record{{Duration: true, Seconds: 1000, Estimate: "unconfirmed_session_duration"}}, estimated: true},
		{name: "silence is charged", want: []Record{{Duration: true, Seconds: 1000, Estimate: "unconfirmed_session_duration"}}, estimated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := NewOpenAILiveLedger()
			for _, frame := range tc.frames {
				_, err := l.Observe([]byte(frame))
				if err != nil {
					require.ErrorIs(t, err, ErrIncompleteUsage)
				}
			}
			ledger, estimated := l.Final(testLiveEstimates())
			require.Equal(t, tc.want, ledger.Records)
			require.Equal(t, tc.estimated, estimated)
		})
	}
}

// TestOpenAILiveLedgerVideoSurcharge checks that a video session bills the
// surcharge on every active second, never on paused time.
func TestOpenAILiveLedgerVideoSurcharge(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetVideo(true)
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":100,"active_seconds":80,"paused_seconds":20}}`)
	ledger, _ := l.Final(testLiveEstimates())
	require.Equal(t, []Record{{Duration: true, Seconds: 80, PausedSeconds: 20, VideoSeconds: 80}}, ledger.Records)
}

// TestOpenAILiveLedgerBackendReceipts checks delegated receipts are billed once
// per response ID under the reported model and tier, that client delegation has no
// backend charge, and that a call without a receipt becomes a labelled estimate.
func TestOpenAILiveLedgerBackendReceipts(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "requested", MaxOutput: 9, ServiceTier: "priority"})
	created := `{"type":"session.delegation.created","delegation":{"id":"del_1","target":"responses","response_id":"resp_1"}}`
	completed := `{"type":"response.event","delegation_id":"del_1","event":{"type":"response.completed","response":{"id":"resp_1","service_tier":"default","usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":200,"cache_write_tokens":300,"cache_write_tokens_details":{"ttl_30m_tokens":100,"ttl_12h_tokens":200}},"output_tokens":300,"output_tokens_details":{"reasoning_tokens":100},"total_tokens":1500}}}}`
	progress := observeAll(t, l,
		`{"type":"session.started","session":{"delegation":{"type":"responses","responses":{"model":"gpt-6-sol"}}}}`,
		created, created, completed, completed, created,
		`{"type":"session.delegation.created","delegation":{"id":"del_3","target":"client"}}`,
		`{"type":"session.delegation.created","delegation":{"id":"del_2","target":"responses","response_id":"resp_2"}}`,
		`{"type":"session.closed","usage":{"seconds":40,"active_seconds":40,"paused_seconds":0}}`,
	)
	call := OpenAILiveCall{ID: "resp_1", Model: "gpt-6-sol", MaxOutput: 9, ServiceTier: "priority"}
	want := Record{Model: "gpt-6-sol", ServiceTier: "default", Tokens: Tokens{Input: 1200, Text: 1200, CachedText: 200, CacheWrite: 100,
		CacheWriteLong: 200, Output: 300, OutputText: 300, ReasoningTokens: 100}}
	require.Equal(t, []OpenAILiveCall{call}, progress[1].Started)
	require.False(t, progress[2].Changed(), "a replayed notice must not fund the call twice")
	require.Equal(t, OpenAILiveProgress{Records: []Record{want}, Finished: []string{"resp_1"}}, progress[3])
	require.False(t, progress[4].Changed(), "a repeated receipt is billed once")
	require.False(t, progress[5].Changed(), "a notice after the receipt is a replay")
	require.False(t, progress[6].Changed(), "client delegation has no provider backend charge")
	ledger, estimated := l.Final(testLiveEstimates())
	require.True(t, estimated)
	require.Equal(t, []Record{{Duration: true, Seconds: 40}, want, {Model: "gpt-6-sol", ServiceTier: "priority",
		Tokens: Tokens{Input: 7, Text: 7, Output: 9, OutputText: 9}, Estimate: "backend_receipt_missing"}}, ledger.Records)
}

// TestOpenAILiveLedgerBackendOutcomes checks each terminal state of a backend
// call: reported model and unreported tier, no-work failures, completed work
// without usage and unidentifiable receipts.
func TestOpenAILiveLedgerBackendOutcomes(t *testing.T) {
	t.Parallel()
	started := func() *OpenAILiveLedger {
		l := NewOpenAILiveLedger()
		l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 5, ServiceTier: "priority"})
		observeAll(t, l, `{"type":"session.closed","usage":{"seconds":0}}`,
			`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_a"}}`)
		return l
	}
	l := started()
	progress := observeAll(t, l, backendUsage("resp_a", `"model":"gpt-6-luna",`, 10, 5))
	require.Equal(t, "gpt-6-luna", progress[0].Records[0].Model)
	require.Equal(t, "priority", progress[0].Records[0].ServiceTier, "an unreported tier is billed as requested")

	l = started()
	progress = observeAll(t, l, `{"type":"response.event","event":{"type":"response.failed","response":{"id":"resp_a"}}}`)
	require.Equal(t, OpenAILiveProgress{Finished: []string{"resp_a"}}, progress[0], "a failure without usage releases its funding")
	ledger, estimated := l.Final(testLiveEstimates())
	require.Empty(t, ledger.Records)
	require.False(t, estimated)

	for name, frame := range map[string]string{
		"completed without usage": `{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_a"}}}`,
		"invalid usage":           `{"type":"response.event","event":{"type":"response.completed","response":{"id":"resp_a","usage":{"input_tokens":1,"output_tokens":-1}}}}`,
		"incomplete usage":        `{"type":"response.event","event":{"type":"response.incomplete","response":{"id":"resp_a","usage":{"input_tokens":1}}}}`,
	} {
		l = started()
		_, err := l.Observe([]byte(frame))
		require.Error(t, err, name)
		ledger, estimated = l.Final(testLiveEstimates())
		require.True(t, estimated, name)
		require.Len(t, ledger.Records, 1, name)
		require.Equal(t, "backend_receipt_missing", ledger.Records[0].Estimate, name)
	}

	unknown := NewOpenAILiveLedger()
	_, err := unknown.Observe([]byte(backendUsage("resp_c", "", 1, 1)))
	require.ErrorIs(t, err, ErrIncompleteUsage, "a receipt without any known backend model cannot be priced")
}

// TestOpenAILiveLedgerHostedTools checks billable tool counting: the provider's
// own search count wins, page actions are free, items are deduplicated and a
// failed response still charges the tools it ran.
func TestOpenAILiveLedgerHostedTools(t *testing.T) {
	t.Parallel()
	item := func(id, kind, extra string) string {
		return fmt.Sprintf(`{"type":"response.event","delegation_id":"del_1","event":{"type":"response.output_item.done","item":{"id":%q,"type":%q%s}}}`, id, kind, extra)
	}
	run := func(frames ...string) Record {
		l := NewOpenAILiveLedger()
		l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
		observeAll(t, l, `{"type":"session.delegation.created","delegation":{"id":"del_1","target":"responses","response_id":"resp_1"}}`)
		all := observeAll(t, l, frames...)
		return all[len(all)-1].Records[0]
	}
	items := []string{item("ws_1", "web_search_call", `,"action":{"type":"search"}`), item("ws_1", "web_search_call", `,"action":{"type":"search"}`),
		item("ws_2", "web_search_call", `,"action":{"type":"open_page"}`), item("ws_3", "web_search_call", ``), item("fs_1", "file_search_call", ``),
		item("msg_1", "message", ``), item("fn_1", "function_call", ``)}
	require.Equal(t, map[string]int64{"web_search": 2, "file_search": 1}, run(append(items, backendUsage("resp_1", "", 1, 1))...).Tools)
	require.Equal(t, map[string]int64{"web_search": 1, "file_search": 1}, run(append(items, backendUsage("resp_1", `"tool_usage":{"web_search":{"num_requests":1}},`, 1, 1))...).Tools)
	require.Equal(t, map[string]int64{"file_search": 1}, run(append(items, backendUsage("resp_1", `"tool_usage":{"web_search":{"num_requests":0}},`, 1, 1))...).Tools)
	require.Equal(t, map[string]int64{"web_search": 3}, run(backendUsage("resp_1", `"tool_usage":{"web_search":{"num_requests":3}},`, 1, 1)).Tools, "a count without items is still billed")
	failed := run(items[0], `{"type":"response.event","event":{"type":"response.failed","response":{"id":"resp_1"}}}`)
	require.Equal(t, map[string]int64{"web_search": 1}, failed.Tools)
	require.Nil(t, run(backendUsage("resp_1", "", 1, 1)).Tools)
}

// TestOpenAILiveLedgerToolPrices checks that calls are charged at the highest price
// declared for their tool, that the declaration survives a restart, and which later
// tools it covers.
func TestOpenAILiveLedgerToolPrices(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	require.True(t, l.CoversToolPrice("web_search"), "a basic price needs no declaration")
	require.True(t, l.CoversToolPrice("code_interpreter"))
	require.False(t, l.CoversToolPrice("web_search_preview"))
	require.False(t, l.CoversToolPrice("code_interpreter_4g"))
	l.DeclareTools([]string{"code_interpreter_4g", "web_search_preview"})
	l.DeclareTools([]string{"code_interpreter", "web_search"})
	state, err := l.ExportState()
	require.NoError(t, err)
	restored, err := RestoreOpenAILiveLedger(state)
	require.NoError(t, err)
	for _, ledger := range []*OpenAILiveLedger{l, restored} {
		require.Equal(t, []string{"code_interpreter_4g", "web_search_preview"}, ledger.ToolPrices(), "a cheaper declaration never replaces a costlier one")
		require.True(t, ledger.CoversToolPrice("code_interpreter_1g"))
		require.True(t, ledger.CoversToolPrice("code_interpreter_4g"))
		require.False(t, ledger.CoversToolPrice("code_interpreter_16g"))
		require.True(t, ledger.CoversToolPrice("web_search_preview"))
		require.Equal(t, map[string]int64{"code_interpreter_4g": 2, "web_search_preview": 1, "file_search": 3},
			ledger.pricedTools(map[string]int64{"code_interpreter": 2, "web_search": 1, "file_search": 3}))
	}
}

// TestOpenAILiveLedgerDecisions checks that Decisions are billed for input only,
// once per event, under a context tier no single evaluation left.
func TestOpenAILiveLedgerDecisions(t *testing.T) {
	t.Parallel()
	decision := func(id string, input int) string {
		return fmt.Sprintf(`{"type":"decision.event","event_id":%q,"event":{"type":"decision.completed","decision":{"model":"gpt-6-luna","usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":10,"cache_write_tokens":5},"output_tokens":3}}}}`, id, input)
	}
	l := NewOpenAILiveLedger()
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":0}}`, decision("e1", 100), decision("e1", 100), decision("e2", 60_000), decision("e3", 90_000))
	ledger, estimated := l.Final(testLiveEstimates())
	require.False(t, estimated)
	require.Equal(t, []Record{
		{Model: "gpt-6-luna", Tokens: Tokens{Input: 60_100, Text: 60_100, CachedText: 20, CacheWrite: 10}},
		{Model: "gpt-6-luna", Tokens: Tokens{Input: 90_000, Text: 90_000, CachedText: 10, CacheWrite: 5}},
	}, ledger.Records)
}

// TestOpenAILiveLedgerUnobservedWork checks that work assumed during an
// observation gap is charged with the session's current backend.
func TestOpenAILiveLedgerUnobservedWork(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.AddUnobservedCalls(2)
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 5})
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":0}}`)
	ledger, estimated := l.Final(testLiveEstimates())
	require.True(t, estimated)
	require.Len(t, ledger.Records, 2)
	require.Equal(t, "backend_work_unobserved", ledger.Records[1].Estimate)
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

// TestCacheWriteCost prices cache writes at their own rates and falls back to
// ordinary input, never to free, when the tariff names no write price.
func TestCacheWriteCost(t *testing.T) {
	t.Parallel()
	record := Record{Tokens: Tokens{Input: 100, Text: 100, CachedText: 10, CacheWrite: 20, CacheWriteLong: 30}}
	cost, err := Cost(record, Rates{Text: 1, CachedText: 0.1, CacheWrite: 1.25, CacheWriteLong: 2.5})
	require.NoError(t, err)
	require.InDelta(t, 40+1+25+75, cost, 1e-9)
	cost, err = Cost(record, Rates{Text: 1, CachedText: 0.1})
	require.NoError(t, err)
	require.InDelta(t, 91, cost, 1e-9)
	record.Tokens.CacheWriteLong = 80
	_, err = Cost(record, Rates{Text: 1})
	require.ErrorIs(t, err, ErrInvalidUsage)
}

// TestOpenAILiveLedgerStateRoundTrip checks that an adopted ledger keeps every
// receipt, dedup key, pending call, tool count, setting and usage snapshot.
func TestOpenAILiveLedgerStateRoundTrip(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetVideo(true)
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol", MaxOutput: 64, ServiceTier: "flex"})
	l.AddUnobservedCalls(1)
	first := backendUsage("resp_1", "", 10, 4)
	observeAll(t, l,
		`{"type":"session.started","session":{"id":"live_7","expires_at":1800000000}}`,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_1"}}`, first,
		`{"type":"session.delegation.created","delegation":{"id":"del_2","target":"responses","response_id":"resp_2"}}`,
		`{"type":"response.event","event":{"type":"response.output_item.done","response_id":"resp_2","item":{"id":"ws_1","type":"web_search_call"}}}`,
		`{"type":"decision.event","event_id":"d1","event":{"decision":{"model":"gpt-6-luna","usage":{"input_tokens":4,"output_tokens":0}}}}`,
		`{"type":"session.usage.updated","usage":{"seconds":40,"active_seconds":30,"paused_seconds":10}}`,
	)
	want, _ := l.Final(testLiveEstimates())
	state, err := l.ExportState()
	require.NoError(t, err)
	restored, err := RestoreOpenAILiveLedger(state)
	require.NoError(t, err)
	got, _ := restored.Final(testLiveEstimates())
	require.Equal(t, want, got)
	id, expires := restored.Session()
	require.Equal(t, "live_7", id)
	require.Equal(t, int64(1800000000), expires)
	require.Equal(t, l.Pending(), restored.Pending())
	progress := observeAll(t, restored, first,
		`{"type":"session.delegation.created","delegation":{"target":"responses","response_id":"resp_2"}}`,
		`{"type":"response.event","event":{"type":"response.output_item.done","response_id":"resp_2","item":{"id":"ws_1","type":"web_search_call"}}}`,
		`{"type":"decision.event","event_id":"d1","event":{"decision":{"model":"gpt-6-luna","usage":{"input_tokens":4,"output_tokens":0}}}}`,
		backendUsage("resp_2", "", 3, 1))
	for i := range 4 {
		require.False(t, progress[i].Changed(), "replayed frame %d is not billed twice after adoption", i)
	}
	require.Equal(t, map[string]int64{"web_search": 1}, progress[4].Records[0].Tools)

	for _, invalid := range []string{`{`, `{"seconds":-1}`, `{"seconds":1,"paused":2}`, `{"records":[{"tokens":{"input_tokens":1}}]}`,
		`{"unobserved":-1}`, `{"calls":{"resp_1":null}}`} {
		_, err = RestoreOpenAILiveLedger([]byte(invalid))
		require.Error(t, err, invalid)
	}
}

// TestOpenAILiveLedgerCapacity checks that a full ledger stops the session while
// its exported state stays restorable and running work is still accepted.
func TestOpenAILiveLedgerCapacity(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "gpt-6-sol"})
	var stopped error
	for i := 0; i < MaxRecords && stopped == nil; i++ {
		_, stopped = l.Observe([]byte(backendUsage(fmt.Sprintf("resp_%d", i), "", 1, 1)))
	}
	require.ErrorIs(t, stopped, ErrLedgerLimit)
	observeAll(t, l, `{"type":"session.closed","usage":{"seconds":5}}`)
	state, err := l.ExportState()
	require.NoError(t, err)
	restored, err := RestoreOpenAILiveLedger(state)
	require.NoError(t, err)
	ledger, estimated := restored.Final(testLiveEstimates())
	require.False(t, estimated)
	require.LessOrEqual(t, len(ledger.Records), MaxRecords)
	_, err = NewOpenAILiveLedger().Observe([]byte(backendUsage(strings.Repeat("x", MaxIdentifierBytes+1), "", 1, 1)))
	require.ErrorIs(t, err, ErrIncompleteUsage)
}
