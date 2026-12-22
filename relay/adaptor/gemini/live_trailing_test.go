package gemini

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/realtime"
)

// TestLiveSpendTrailingDecision removes one condition at a time from a session that left
// only microphone audio open. Each of them alone must keep the stricter rule, also at an
// orderly end, at which no turn is assumed to have run unseen.
func TestLiveSpendTrailingDecision(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change             func(s *liveSpend)
		unsettled, results bool
		want               bool
	}{
		"only_audio":            {want: true},
		"no_receipt":            {change: func(s *liveSpend) { s.trail.receipted = false }},
		"speech_heard":          {change: func(s *liveSpend) { s.trail.heard = true }},
		"turn_announced":        {change: func(s *liveSpend) { s.trail.announced = true }},
		"turn_requested":        {change: func(s *liveSpend) { s.asked([]byte(`{"realtimeInput":{"audioStreamEnd":true}}`)) }},
		"function_continues":    {change: func(s *liveSpend) { s.asked([]byte(`{"toolResponse":{"functionResponses":[{}]}}`)) }},
		"function_without_bill": {results: true},
		"receipts_incomplete":   {unsettled: true},
		"turn_running":          {change: func(s *liveSpend) { s.inflight = true }},
		"turn_without_receipt":  {change: func(s *liveSpend) { s.unreceipted = realtime.Estimate{OutputText: 1} }},
		"tool_without_receipt":  {change: func(s *liveSpend) { s.lostTools = realtime.HostedUses{Search: 1} }},
		"other_input":           {change: func(s *liveSpend) { s.pending.Text = 1 }},
		"no_audio":              {change: func(s *liveSpend) { s.pending = realtime.Estimate{} }},
	} {
		for end, state := range liveUnseenEnds {
			t.Run(name+"/"+end, func(t *testing.T) {
				t.Parallel()
				spend := &liveSpend{gate: newTestLiveGate(-1), allowance: 1000, carried: 40, pending: realtime.Estimate{Audio: 25}, trail: liveTrail{receipted: true}}
				spend.asked([]byte(`{"realtimeInput":{"audio":{"data":"AAAA"}}}`))
				if tc.change != nil {
					tc.change(spend)
				}
				// A lost connection can hide anything.
				require.Equal(t, tc.want && end != "lost", spend.trailing(state, !tc.unsettled, tc.results))
			})
		}
	}
}
