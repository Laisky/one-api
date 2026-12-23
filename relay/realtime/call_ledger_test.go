package realtime

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// callStart is the start of every call in these tests.
var callStart = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// testDearer prefers the model that sorts last, which is enough to see that both models
// were compared.
func testDearer(_ Record, a, b string) string { return max(a, b) }

// callStep is one provider event at a number of seconds after the start of the call.
type callStep struct {
	at    float64
	event string
}

// callReceipt is a finished response with 100 input and 50 output tokens.
func callReceipt(id string) string {
	return fmt.Sprintf(`{"type":"response.done","response":{"id":%q,"status":"completed","usage":{"input_tokens":100,"output_tokens":50}}}`, id)
}

// callTranscript is a finished transcription of an item. usage is its usage object.
func callTranscript(item, usage string) string {
	return fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.completed","item_id":%q,"content_index":0,"usage":%s}`, item, usage)
}

// callSession is a session event of kind that names a transcription model.
func callSession(kind, model string) string {
	return fmt.Sprintf(`{"type":"session.%s","session":{"type":"realtime","audio":{"input":{"transcription":{"model":%q},"turn_detection":{"type":"server_vad"}}}}}`, kind, model)
}

// callCommit is a committed audio turn.
func callCommit(item string) string {
	return fmt.Sprintf(`{"type":"input_audio_buffer.committed","item_id":%q}`, item)
}

const callTokens = `{"type":"tokens","input_tokens":10,"output_tokens":5,"input_token_details":{"audio_tokens":10}}`

// playCall feeds events into a new ledger, which is stored and restored after each of
// them, so that every test also proves the durable form.
func playCall(t *testing.T, options CallOptions, steps ...callStep) *CallLedger {
	t.Helper()
	options.Dearer = testDearer
	ledger := NewCallLedger(options, callStart)
	for _, step := range steps {
		if step.event == "disconnect" {
			ledger.Disconnected()
			continue
		}
		if step.event == "probe" {
			require.True(t, ledger.Probing(false))
			continue
		}
		_, _ = ledger.Observe([]byte(step.event), callStart.Add(time.Duration(step.at*float64(time.Second))))
		probes, broadcast := ledger.probes, ledger.broadcast
		raw, err := ledger.Export()
		require.NoError(t, err)
		// Only the model and its prices come from outside.
		ledger, err = RestoreCallLedger(raw, CallOptions{Model: options.Model, Dearer: options.Dearer}, time.Time{})
		require.NoError(t, err)
		ledger.probes, ledger.broadcast = probes, broadcast // they belong to the connection
	}
	return ledger
}

// TestCallLedgerModels checks which transcription model a receipt is charged under when
// the caller may have changed it on a data channel that the gateway cannot see.
func TestCallLedgerModels(t *testing.T) {
	for name, tc := range map[string]struct {
		steps []callStep
		want  []string
	}{
		"unchanged": {[]callStep{{0, callSession("created", "a")}, {1, callCommit("i1")}, {2, callTranscript("i1", callTokens)}}, []string{"a"}},
		"change revealed after the receipt": {[]callStep{{0, callSession("created", "a")}, {1, callCommit("i1")}, {1, "probe"},
			{2, callTranscript("i1", callTokens)}, {3, callSession("updated", "b")}}, []string{"b"}},
		"change revealed before the receipt": {[]callStep{{0, callSession("created", "a")}, {1, callCommit("i1")}, {1, "probe"},
			{2, callSession("updated", "b")}, {3, callTranscript("i1", callTokens)}}, []string{"b"}},
		"change to a cheaper model never lowers a receipt": {[]callStep{{0, callSession("created", "b")}, {1, callCommit("i1")}, {1, "probe"},
			{2, callTranscript("i1", callTokens)}, {3, callSession("updated", "a")}, {4, callCommit("i2")}, {5, callTranscript("i2", callTokens)}}, []string{"b", "a"}},
		"transcription switched on unseen": {[]callStep{{0, `{"type":"session.created","session":{"type":"realtime"}}`}, {1, callCommit("i1")}, {1, "probe"},
			{2, callSession("updated", "b")}, {3, callTranscript("i1", callTokens)}}, []string{"b"}},
		"a reported change binds later items only": {[]callStep{{0, callSession("created", "a")}, {1, callCommit("i1")}, {2, callSession("updated", "b")},
			{3, callTranscript("i1", callTokens)}, {4, callCommit("i2")}, {5, callTranscript("i2", callTokens)}}, []string{"a", "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			final := playCall(t, CallOptions{Model: "m"}, tc.steps...).Final(callStart.Add(time.Minute), true)
			var got []string
			for _, record := range final.Records {
				got = append(got, record.Model)
			}
			require.Equal(t, tc.want, got)
			require.Equal(t, Unsettled{}, final.Unsettled())
		})
	}
}

// TestCallLedgerUnsettled checks which work without final usage is charged on top of the
// receipts and which may be part of them.
func TestCallLedgerUnsettled(t *testing.T) {
	created := func(id string) string { return fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id) }
	for name, tc := range map[string]struct {
		steps   []callStep
		orderly bool
		assume  int
		want    Unsettled
	}{
		"idle":                        {[]callStep{{0, callSession("created", "a")}}, false, 0, Unsettled{}},
		"finished response":           {[]callStep{{0, created("r1")}, {1, callReceipt("r1")}}, false, 0, Unsettled{}},
		"running at the end":          {[]callStep{{0, created("r1")}}, true, 0, Unsettled{Acknowledged: 1}},
		"running when disconnected":   {[]callStep{{0, created("r1")}, {1, "disconnect"}}, true, 0, Unsettled{Unacknowledged: 1}},
		"reported after a disconnect": {[]callStep{{0, created("r1")}, {1, "disconnect"}, {2, callReceipt("r1")}}, true, 0, Unsettled{}},
		"turn without an answer":      {[]callStep{{0, callSession("created", "")}, {1, callCommit("i1")}}, false, 0, Unsettled{Unacknowledged: 1}},
		"turn and an orderly end":     {[]callStep{{0, callSession("created", "")}, {1, callCommit("i1")}}, true, 0, Unsettled{}},
		"turn and an unobserved gap":  {[]callStep{{0, callSession("created", "")}, {1, callCommit("i1")}, {1, "disconnect"}}, false, 1, Unsettled{Unacknowledged: 1}},
		"unobserved":                  {nil, true, 3, Unsettled{Unacknowledged: 3}},
		"hosted tool in the settings": {[]callStep{{0, `{"type":"session.updated","session":{"tools":[{"type":"function"},{"type":"web_search"}]}}`}}, true, 0, Unsettled{Unacknowledged: 1}},
		"hosted tool in an answer":    {[]callStep{{0, `{"type":"response.output_item.done","item":{"id":"x","type":"web_search_call"}}`}}, true, 0, Unsettled{Unacknowledged: 1}},
		"functions and MCP tools": {[]callStep{{0, `{"type":"session.updated","session":{"tools":[{"type":"function"},{"type":"mcp"}]}}`},
			{1, `{"type":"conversation.item.added","item":{"id":"x","type":"mcp_call"}}`}}, true, 0, Unsettled{}},
	} {
		t.Run(name, func(t *testing.T) {
			ledger := playCall(t, CallOptions{Model: "m"}, tc.steps...)
			ledger.AssumeResponses(tc.assume)
			require.Equal(t, tc.want, ledger.Final(callStart.Add(time.Minute), tc.orderly).Unsettled())
		})
	}
}

// TestCallLedgerSeconds checks the audio of a call that is billed by its duration.
func TestCallLedgerSeconds(t *testing.T) {
	seconds := func(value float64) string { return fmt.Sprintf(`{"type":"duration","seconds":%v}`, value) }
	manual := `{"type":"session.created","session":{"type":"transcription","audio":{"input":{"transcription":{"model":"gpt-realtime-whisper"},"turn_detection":null}}}}`
	for name, tc := range map[string]struct {
		model  string
		steps  []callStep
		assume int
		want   float64
	}{
		"receipts only":        {"whisper-1", []callStep{{0, callSession("created", "whisper-1")}, {10, callCommit("i1")}, {11, callTranscript("i1", seconds(4))}}, 0, 4},
		"a turn lacks usage":   {"whisper-1", []callStep{{0, callSession("created", "whisper-1")}, {10, callCommit("i1")}, {11, callTranscript("i1", seconds(4))}, {25, callCommit("i2")}}, 0, 4 + 15},
		"a refused turn":       {"whisper-1", []callStep{{10, callCommit("i1")}, {11, `{"type":"conversation.item.input_audio_transcription.failed","item_id":"i1"}`}}, 0, 0},
		"an unobserved period": {"whisper-1", []callStep{{0, callSession("created", "whisper-1")}, {10, callCommit("i1")}, {11, callTranscript("i1", seconds(4))}}, 1, 60},
		"audio without turns":  {"gpt-realtime-whisper", []callStep{{0, manual}, {20, callCommit("i1")}, {21, callTranscript("i1", seconds(20))}}, 0, 20 + 40},
		"voice detection":      {"gpt-realtime-whisper", []callStep{{0, callSession("created", "gpt-realtime-whisper")}, {20, callCommit("i1")}, {21, callTranscript("i1", seconds(3))}}, 0, 3},
	} {
		t.Run(name, func(t *testing.T) {
			ledger := playCall(t, CallOptions{Model: tc.model, Transcription: true, PerSecond: true}, tc.steps...)
			ledger.AssumeResponses(tc.assume)
			final := ledger.Final(callStart.Add(time.Minute), true)
			var total float64
			for _, record := range final.Records {
				require.True(t, record.Duration)
				total += record.Seconds
			}
			require.InDelta(t, tc.want, total, 1e-9)
			require.Equal(t, Unsettled{}, final.Unsettled(), "seconds replace every estimate per response")
		})
	}
}

// TestCallLedgerProbes checks when the gateway must ask for the session state.
func TestCallLedgerProbes(t *testing.T) {
	ledger := NewCallLedger(CallOptions{Model: "m"}, callStart)
	require.True(t, ledger.Probing(false))
	require.False(t, ledger.Probing(false), "one question at a time")
	require.True(t, ledger.Probing(true), "a new connection asks again")
	progress, err := ledger.Observe([]byte(callCommit("i1")), callStart)
	require.NoError(t, err)
	require.True(t, progress.Probe)
	progress, err = ledger.Observe([]byte(callSession("updated", "a")), callStart)
	require.NoError(t, err)
	require.True(t, progress.Confirmed)
	progress, _ = ledger.Observe([]byte(callCommit("i2")), callStart)
	require.True(t, progress.Probe, "an answer to a question proves nothing about unseen changes")
	_, err = ledger.Observe([]byte(callSession("updated", "b")), callStart)
	require.NoError(t, err)
	progress, _ = ledger.Observe([]byte(callCommit("i3")), callStart)
	require.False(t, progress.Probe, "the provider reports changes by itself")
	ledger.Disconnected()
	progress, _ = ledger.Observe([]byte(callCommit("i4")), callStart)
	require.True(t, progress.Probe, "a change may have been missed")
}

// TestCallLedgerBusy checks when the provider still owes the final usage of something.
func TestCallLedgerBusy(t *testing.T) {
	silent := `{"type":"session.created","session":{"type":"realtime","audio":{"input":{"turn_detection":{"type":"server_vad","create_response":false}}}}}`
	for name, tc := range map[string]struct {
		transcription bool
		steps         []callStep
		want          bool
	}{
		"idle":                           {false, []callStep{{0, callSession("created", "")}}, false},
		"turn to be answered":            {false, []callStep{{0, callSession("created", "")}, {1, callCommit("i1")}}, true},
		"turn that nothing answers":      {false, []callStep{{0, silent}, {1, callCommit("i1")}}, false},
		"transcription without a usage":  {true, []callStep{{0, callSession("created", "a")}, {1, callCommit("i1")}}, true},
		"transcription with its receipt": {true, []callStep{{0, callSession("created", "a")}, {1, callCommit("i1")}, {2, callTranscript("i1", callTokens)}}, false},
	} {
		require.Equal(t, tc.want, playCall(t, CallOptions{Model: "m", Transcription: tc.transcription}, tc.steps...).Busy(), name)
	}
}

// TestCallLedgerAssumptions checks that assumed responses are bounded, so that the stored
// evidence stays readable, and which receipt measures them.
func TestCallLedgerAssumptions(t *testing.T) {
	ledger := playCall(t, CallOptions{Model: "m"})
	ledger.AssumeResponses(MaxPendingResponses)
	ledger.AssumeResponses(1)
	require.Equal(t, MaxPendingResponses, ledger.Unobserved())
	raw, err := ledger.Export()
	require.NoError(t, err)
	_, err = RestoreCallLedger(raw, CallOptions{}, callStart)
	require.NoError(t, err)
	_, seen := ledger.Largest()
	require.False(t, seen)
	for id, tokens := range []int{7, 900, 20} {
		_, err := ledger.Observe([]byte(fmt.Sprintf(`{"type":"response.done","response":{"id":"r%d","usage":{"input_tokens":%[2]d,"output_tokens":0,"input_token_details":{"text_tokens":%[2]d}}}}`, id, tokens)), callStart)
		require.NoError(t, err)
	}
	largest, seen := ledger.Largest()
	require.True(t, seen)
	require.EqualValues(t, 900, largest.Tokens.Input)
}

// TestCallLedgerRestoreRejects checks that damaged evidence is never read as an empty call.
func TestCallLedgerRestoreRejects(t *testing.T) {
	for name, raw := range map[string]string{"not JSON": "{", "negative tokens": `{"records":[{"tokens":{"input_tokens":-1,"output_tokens":0}}]}`,
		"negative assumption": `{"unobserved":-1}`, "negative carried cost": `{"carried":-1}`, "negative seconds": `{"records":[{"duration":true,"seconds":-1}]}`} {
		_, err := RestoreCallLedger([]byte(raw), CallOptions{}, callStart)
		require.Error(t, err, name)
	}
}
