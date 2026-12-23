package realtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// warmUpStatement renders a session event that states a Responses delegation. Parameters:
// kind and id name the event, model is the backend model and instructions its text.
// Returns: the frame.
func warmUpStatement(kind, id, model, instructions string) string {
	return fmt.Sprintf(`{"type":%q,"event_id":%q,"session":{"delegation":{"type":"responses","responses":{"model":%q,"instructions":%q,"tools":[]}}}}`,
		kind, id, model, instructions)
}

// warmUpReply renders the terminal event of a delegated response. Parameters: id and
// previous name the response and the one it continues, input and output are its tokens.
// Returns: the frame.
func warmUpReply(id, previous string, input, output int) string {
	return fmt.Sprintf(`{"type":"response.event","delegation_id":"d_%s","event":{"type":"response.completed","response":{"id":%q,"previous_response_id":%q,"model":"m1","usage":{"input_tokens":%d,"output_tokens":%d}}}}`,
		id, id, previous, input, output)
}

// TestOpenAILiveLedgerWarmUps checks when a hidden backend warm-up is charged and at which
// size, for a session served by one instance and for one that every frame hands over. The
// event order and the previous_response_id of the cases follow two recorded sessions.
func TestOpenAILiveLedgerWarmUps(t *testing.T) {
	t.Parallel()
	// Each configuration below has 46 ASCII bytes: 19 tokens, next to the 100 admitted ones.
	started, admitted := warmUpStatement("session.started", "e1", "m1", "one"), int64(100)
	changed := warmUpStatement("session.updated", "e2", "m1", "two")
	client := `{"type":"session.updated","event_id":"e5","session":{"delegation":{"type":"client"}}}`
	const base = 512
	for _, tc := range []struct {
		name   string
		model  string
		frames []string
		want   []int64
	}{
		{name: "no delegation", frames: []string{`{"type":"session.started","session":{"id":"s"}}`}},
		{name: "client delegation", frames: []string{client}},
		{name: "decisions", frames: []string{`{"type":"session.started","session":{"delegation":{"type":"decisions"}}}`}},
		{name: "refused before the start", model: "m1", frames: []string{`{"type":"error","error":{"code":"x"}}`}},
		{name: "never observed", model: "m1", want: []int64{admitted + base}},
		{name: "no question asked", model: "m1", frames: []string{started}, want: []int64{admitted + base}},
		{name: "first response bounds the estimate", model: "m1", want: []int64{424},
			frames: []string{started, warmUpReply("r1", "w1", 424, 47), warmUpReply("r2", "r1", 900, 5)}},
		{name: "change before the first response", model: "m1", want: []int64{admitted + base + 1_039},
			frames: []string{started, changed, warmUpReply("r1", "w2", 1_039, 35)}},
		{name: "model change before the first response", model: "m1", want: []int64{admitted + base, 19 + base},
			frames: []string{started, warmUpStatement("session.updated", "e2", "m2", "one")}},
		{name: "unchanged configuration", model: "m1", want: []int64{admitted + base},
			frames: []string{started, `{"type":"session.updated","event_id":"e2","session":{"delegation":{"responses":{ "tools":[],"instructions":"one", "model":"m1"},"type":"responses"}}}`}},
		{name: "replayed change", model: "m1", want: []int64{admitted + base + 2*(19+base)},
			frames: []string{started, changed, warmUpStatement("session.updated", "e3", "m1", "one"), changed, warmUpStatement("session.updated", "e3", "m1", "one")}},
		{name: "change after a response", model: "m1", want: []int64{1_038},
			frames: []string{started, warmUpReply("r1", "w1", 1_038, 41), changed, warmUpReply("r2", "r1", 1_178, 27)}},
		{name: "new warm-up after a response", model: "m1", want: []int64{1_038 + 1_178},
			frames: []string{started, warmUpReply("r1", "w1", 1_038, 41), changed, warmUpReply("r2", "w2", 1_178, 27)}},
		{name: "delegation enabled later", want: []int64{19 + base}, frames: []string{client, changed}},
		{name: "delegation enabled again", model: "m1", want: []int64{1_038 + 19 + base},
			frames: []string{started, warmUpReply("r1", "w1", 1_038, 41), client, warmUpStatement("session.updated", "e6", "m1", "one")}},
		{name: "start not observed", model: "m1", want: []int64{admitted + base + 19 + base}, frames: []string{changed}},
		{name: "reported by the provider", model: "m1", frames: []string{started, warmUpReply("w1", "", 700, 0), warmUpReply("r1", "w1", 900, 5)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, handover := range []bool{false, true} {
				l := NewOpenAILiveLedger()
				if tc.model != "" {
					l.SetBackend(OpenAILiveCall{Model: tc.model, ServiceTier: "default"})
					l.SetConfiguration(admitted)
				}
				for _, frame := range tc.frames {
					observeAll(t, l, frame)
					if handover {
						l = restored(t, l)
					}
				}
				ledger, _ := l.Final(OpenAILiveEstimates{WarmUpInput: base})
				var got []int64
				for _, record := range ledger.Records {
					if record.Estimate != "" {
						require.Equal(t, LiveWarmUpEstimate, record.Estimate)
						require.Equal(t, Tokens{Input: record.Tokens.Input, Text: record.Tokens.Input}, record.Tokens, "uncached input only")
						got = append(got, record.Tokens.Input)
					}
				}
				require.Equal(t, tc.want, got)
				measured, estimated := l.Final(OpenAILiveEstimates{})
				require.False(t, estimated, "measured usage holds no warm-up")
				for _, record := range measured.Records {
					require.Empty(t, record.Estimate)
				}
			}
		})
	}
}

// TestOpenAILiveLedgerWarmUpAfterGap checks that a response which continues one of the
// missed responses, charged as assumed calls, adds no warm-up.
func TestOpenAILiveLedgerWarmUpAfterGap(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "m1"})
	observeAll(t, l, warmUpReply("r1", "w1", 1_000, 5))
	l.AddUnobservedCalls(1)
	observeAll(t, l, warmUpReply("r3", "r2", 3_000, 5))
	ledger, _ := l.Final(OpenAILiveEstimates{WarmUpInput: 512})
	require.EqualValues(t, 1_000, ledger.Records[len(ledger.Records)-1].Tokens.Input)
}

// TestOpenAILiveLedgerWarmUpBounds checks that many changes stop the session without losing
// a receipt, never reach a long-context price and stay restorable, and that evidence of an
// older version charges the start.
func TestOpenAILiveLedgerWarmUpBounds(t *testing.T) {
	t.Parallel()
	l := NewOpenAILiveLedger()
	l.SetBackend(OpenAILiveCall{Model: "m1"})
	stopped := 0
	for i := range maxLiveWarmUps {
		if _, err := l.Observe([]byte(warmUpStatement("session.updated", fmt.Sprint("e", i), "m1", fmt.Sprint(i, strings.Repeat("x", 1_000))))); err != nil {
			require.ErrorIs(t, err, ErrLedgerLimit)
			stopped++
		}
	}
	require.Equal(t, 2, stopped)
	_, err := l.Observe([]byte(warmUpReply("r1", "w1", 77, 5)))
	require.ErrorIs(t, err, ErrLedgerLimit)
	ledger, _ := restored(t, l).Final(OpenAILiveEstimates{WarmUpInput: 512})
	require.EqualValues(t, 77, ledger.Records[0].Tokens.Input, "a receipt during the drain counts")
	var total int64
	for _, record := range ledger.Records[1:] {
		require.LessOrEqual(t, record.Tokens.Input, int64(maxLiveDecisionInput))
		total += record.Tokens.Input
	}
	require.Greater(t, total, int64(maxLiveWarmUps*(400+512)))
	require.Less(t, len(ledger.Records), 10)

	old, err := RestoreOpenAILiveLedger([]byte(`{"backend":{"model":"m1"},"started":true}`))
	require.NoError(t, err)
	ledger, _ = old.Final(OpenAILiveEstimates{WarmUpInput: 512})
	require.Len(t, ledger.Records, 1)
	for _, invalid := range []string{`[{"model":""}]`, `[{"model":"m1","tokens":-1}]`, `[{"model":"m1","reply":-1}]`} {
		_, err := RestoreOpenAILiveLedger([]byte(`{"backend":{"model":"m1"},"warm_ups":` + invalid + `}`))
		require.True(t, errors.Is(err, ErrInvalidUsage), invalid)
	}
}

// TestLiveConfigurationTokens checks the size bound of a backend configuration. OpenAI
// counted 1,607 input tokens for 6,000 bytes of English instructions.
func TestLiveConfigurationTokens(t *testing.T) {
	t.Parallel()
	require.Zero(t, LiveConfigurationTokens(nil))
	english, err := json.Marshal(map[string]string{"instructions": strings.Repeat("You are terse. ", 400)})
	require.NoError(t, err)
	require.EqualValues(t, (6_000+len(`{"instructions":""}`))*2/5+1, LiveConfigurationTokens(english))
	for _, text := range []string{strings.Repeat("\u8bf7\u7b80\u77ed", 100), strings.Repeat("\u00e9", 300), strings.Repeat("\U0001F600", 300)} {
		require.GreaterOrEqual(t, LiveConfigurationTokens(json.RawMessage(`{"instructions":"`+text+`"}`)), int64(300), "a token per character")
	}
	functions := `{"tools":[{"type":"function","name":"f"},{"type":"custom","name":"c"}]}`
	require.Less(t, LiveConfigurationTokens(json.RawMessage(functions)), int64(liveHostedToolInput))
	hosted := `{"tools":[{"type":"web_search"},{"type":"function","name":"f"},{"type":"mcp"}]}`
	require.Greater(t, LiveConfigurationTokens(json.RawMessage(hosted)), int64(2*liveHostedToolInput))
}
