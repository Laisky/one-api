package controller

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// The WebSocket receipt tests use gpt-5.6-terra, whose published price per 1M
// tokens is $2 input, $0.20 cached, $2.50 and $5 for a 30-minute and a 12-hour
// cache write, and $12 output. Above 272K input tokens the input rates double and
// output costs 1.5x; Fast doubles every rate. $1 per 1M tokens is 0.5 quota per
// token, so 1000 input and 100 output tokens cost 1000*1 + 100*6 quota.
const (
	receiptModel     = "gpt-5.6-terra"
	receiptTurnCost  = int64(1600)
	receiptWSBalance = int64(100_000_000)
)

// receiptCreate renders a response.create frame that caps its output at 64
// tokens. Parameters: extra holds further fields with a leading comma. Returns:
// the frame.
func receiptCreate(extra string) string { return hostedCreate(receiptModel, "[]", extra) }

// receiptTerminal renders a terminal event. Parameters: id is the response ID,
// status its final status, input and output the token counts, details the raw
// input_tokens_details object and extra further response fields with a leading
// comma. Returns: the event.
func receiptTerminal(id, status string, input, output int, details, extra string) string {
	return fmt.Sprintf(`{"type":"response.%s","response":{"id":%q,"object":"response","status":%q,"output":[],"usage":{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d,"input_tokens_details":%s}%s}}`,
		status, id, status, input, output, input+output, details, extra)
}

// receiptStarted renders the events of a response that began and never finished.
// Parameters: id is the response ID. Returns: the events.
func receiptStarted(id string) []string {
	return []string{
		`{"type":"response.created","response":{"id":"` + id + `","status":"in_progress","output":[]}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"partial answer"}`,
	}
}

// frameServiceTier returns the service_tier of a dispatched frame, "absent" when
// the frame states none. Parameters: t fails on invalid JSON, frame is the frame.
func frameServiceTier(t *testing.T, frame string) string {
	t.Helper()
	var root map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(frame), &root))
	raw, exists := root["service_tier"]
	if !exists {
		return "absent"
	}
	var tier string
	require.NoError(t, json.Unmarshal(raw, &tier))
	return tier
}

// TestResponseWebSocketTurnReceipts proves that every response of a socket is
// priced by its own service tier, context tier and cache-write lifetimes, that
// every terminal status is charged, and that a replayed terminal event is not.
func TestResponseWebSocketTurnReceipts(t *testing.T) {
	const plain = `{"cached_tokens":0}`
	priority, standard := `,"service_tier":"priority"`, `,"service_tier":"default"`
	long := receiptTerminal("resp_long", "completed", 300_000, 1000, plain, priority)
	for name, tc := range map[string]struct {
		creates []string
		script  [][]string
		group   float64
		charge  int64
	}{
		"cache_writes_of_both_lifetimes": {
			creates: []string{receiptCreate("")},
			script:  [][]string{{receiptTerminal("resp_w", "completed", 10_000, 100, `{"cached_tokens":2000,"cache_write_tokens":5000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":2000}}`, standard)}},
			charge:  3000 + 200 + 3750 + 5000 + 600,
		},
		"cache_writes_without_lifetime": {
			creates: []string{receiptCreate("")},
			script:  [][]string{{receiptTerminal("resp_w", "completed", 10_000, 100, `{"cached_tokens":2000,"cache_write_tokens":5000}`, standard)}},
			charge:  3000 + 200 + 6250 + 600,
		},
		"tiers_and_context_differ_per_turn": {
			creates: []string{receiptCreate(priority), receiptCreate(""), receiptCreate(priority)},
			script: [][]string{
				{long},
				// The second turn replays the first receipt before its own.
				{long, receiptTerminal("resp_short", "completed", 1000, 100, plain, standard)},
				// The provider downgraded the third turn.
				{receiptTerminal("resp_down", "completed", 1000, 100, plain, standard)},
			},
			charge: 2*(300_000*2+1000*9) + 2*receiptTurnCost,
		},
		"incomplete_and_failed_responses": {
			creates: []string{receiptCreate(""), receiptCreate("")},
			script: [][]string{
				{receiptTerminal("resp_i", "incomplete", 1000, 100, plain, standard)},
				{receiptTerminal("resp_f", "failed", 1000, 100, plain, priority)},
			},
			charge: receiptTurnCost + 2*receiptTurnCost,
		},
		"group_ratio": {
			creates: []string{receiptCreate(priority), receiptCreate("")},
			script: [][]string{
				{receiptTerminal("resp_1", "completed", 1000, 100, plain, priority)},
				{receiptTerminal("resp_2", "completed", 1000, 100, plain, standard)},
			},
			group:  3,
			charge: 3 * (2*receiptTurnCost + receiptTurnCost),
		},
	} {
		t.Run(name, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance, Group: tc.group}, tc.creates, tc.script)
			require.Nil(t, run.Err)
			require.Len(t, run.Frames, len(tc.creates))
			require.Equal(t, tc.charge, run.Charge)
			require.NotNil(t, run.Log)
			require.NotEqual(t, true, run.Log.Metadata["billing_estimated"], "a measured session is not an estimate")
		})
	}
}

// TestResponseWebSocketToolsWithReceipt proves that one receipt combines hosted
// tools, both cache-write lifetimes, the long-context tier and the group ratio.
func TestResponseWebSocketToolsWithReceipt(t *testing.T) {
	search := `{"id":%q,"type":"web_search_call","status":"completed","action":{"type":"search"}}`
	terminal := `{"type":"response.completed","response":{"id":"resp_all","status":"completed","service_tier":"default","output":[` +
		fmt.Sprintf(search, "ws_1") + `,` + fmt.Sprintf(search, "ws_2") + `],"usage":{"input_tokens":300000,"output_tokens":100,"total_tokens":300100,` +
		`"input_tokens_details":{"cached_tokens":100000,"cache_write_tokens":100000,"cache_write_tokens_details":{"ttl_30m_tokens":50000,"ttl_12h_tokens":50000}}}}}`
	run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance, Group: 2},
		[]string{hostedCreate(receiptModel, `[{"type":"web_search"}]`, "")}, [][]string{{terminal, terminal}})
	require.Nil(t, run.Err)
	tokens := int64(100_000*2 + 20_000 + 125_000 + 250_000 + 900)
	require.Equal(t, 2*tokens+2*5000, run.Charge)
	require.Equal(t, 300_000, run.Log.PromptTokens, "the log shows the provider's whole input")
}

// TestResponseWebSocketStatesServiceTier proves that the provider always learns
// which tier to use, so a default set in its project cannot raise the cost, and
// that a tier it does not report is charged at the highest one it could be.
func TestResponseWebSocketStatesServiceTier(t *testing.T) {
	for name, tc := range map[string]struct {
		request, stated, report string
		charge                  int64
		estimated               bool
	}{
		"omitted":                {request: "", stated: "default", report: `,"service_tier":"default"`, charge: receiptTurnCost},
		"null":                   {request: `,"service_tier":null`, stated: "default", report: `,"service_tier":"default"`, charge: receiptTurnCost},
		"omitted_and_unreported": {request: "", stated: "default", charge: receiptTurnCost},
		"flex":                   {request: `,"service_tier":"flex"`, stated: "flex", report: `,"service_tier":"flex"`, charge: receiptTurnCost / 2},
		"priority_unreported":    {request: `,"service_tier":"priority"`, stated: "priority", charge: 2 * receiptTurnCost},
		"auto_reported":          {request: `,"service_tier":"auto"`, stated: "auto", report: `,"service_tier":"default"`, charge: receiptTurnCost},
		"auto_unreported":        {request: `,"service_tier":"auto"`, stated: "auto", charge: 2 * receiptTurnCost, estimated: true},
		"auto_echoed":            {request: `,"service_tier":"auto"`, stated: "auto", report: `,"service_tier":"auto"`, charge: 2 * receiptTurnCost, estimated: true},
	} {
		t.Run(name, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance}, []string{receiptCreate(tc.request)},
				[][]string{{receiptTerminal("resp_t", "completed", 1000, 100, `{"cached_tokens":0}`, tc.report)}})
			require.Nil(t, run.Err)
			require.Len(t, run.Frames, 1)
			require.Equal(t, tc.stated, frameServiceTier(t, run.Frames[0]))
			require.Equal(t, tc.charge, run.Charge)
			require.Equal(t, tc.estimated, run.Log.Metadata["billing_estimated"] == true)
		})
	}
}

// TestResponseWebSocketUnconfirmedTierKeepsAllowance proves that a turn whose tier
// the provider does not confirm costs its whole allowance, as an HTTP request keeps
// its reservation, while a confirmed turn on the same socket costs its own usage.
func TestResponseWebSocketUnconfirmedTierKeepsAllowance(t *testing.T) {
	const maxOutput = 10_000
	unconfirmed := fmt.Sprintf(`{"type":"response.create","model":%q,"input":"hello","max_output_tokens":%d,"service_tier":"auto"}`, receiptModel, maxOutput)
	first := []string{receiptTerminal("resp_auto", "completed", 1000, 100, `{"cached_tokens":0}`, "")}
	second := []string{receiptTerminal("resp_known", "completed", 1000, 100, `{"cached_tokens":0}`, `,"service_tier":"default"`)}
	charges := map[string]int64{}
	for name, tc := range map[string]struct {
		creates []string
		script  [][]string
	}{
		"alone":            {[]string{unconfirmed}, [][]string{first}},
		"with_known_price": {[]string{unconfirmed, receiptCreate("")}, [][]string{first, second}},
	} {
		t.Run(name, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance}, tc.creates, tc.script)
			require.Nil(t, run.Err)
			require.Equal(t, true, run.Log.Metadata["billing_estimated"])
			charges[name] = run.Charge
		})
	}
	// Fast processing doubles the output price of 6 quota per token; the input of
	// one word adds little.
	require.GreaterOrEqual(t, charges["alone"], int64(maxOutput*6*2))
	require.Less(t, charges["alone"], int64(maxOutput*6*2+1000))
	require.Equal(t, receiptTurnCost, charges["with_known_price"]-charges["alone"])
}

// TestResponseWebSocketRefusesUnpricedControls proves that a processing tier or
// cache lifetime without a price on the channel never reaches the provider,
// whether or not the model has context tiers.
func TestResponseWebSocketRefusesUnpricedControls(t *testing.T) {
	answer := [][]string{{receiptTerminal("resp_x", "completed", 1000, 100, `{"cached_tokens":0}`, "")}}
	for name, tc := range map[string]struct{ model, control string }{
		"tier_of_other_models":   {receiptModel, `,"service_tier":"ultrafast"`},
		"scale_capacity":         {receiptModel, `,"service_tier":"scale"`},
		"model_without_flex":     {"gpt-4o-mini", `,"service_tier":"flex"`},
		"duplicate_tier_key":     {"gpt-4o-mini", `,"service_tier":"default","service_tier":"priority"`},
		"case_varied_tier_key":   {"gpt-4o-mini", `,"Service_Tier":"priority"`},
		"case_varied_output_cap": {"gpt-4o-mini", `,"Max_Output_Tokens":100000`},
		"tier_is_not_a_string":   {"gpt-4o-mini", `,"service_tier":{"name":"priority"}`},
	} {
		t.Run(name, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: tc.model, Balance: receiptWSBalance}, []string{hostedCreate(tc.model, "[]", tc.control)}, answer)
			require.Empty(t, run.Frames)
			require.NotNil(t, run.Err)
			require.Equal(t, 400, run.Err.StatusCode)
			require.NotEmpty(t, run.CloseReason)
			require.Zero(t, run.Charge)
		})
	}
}

// TestResponseWebSocketUnfinishedTurn proves that work without a terminal event
// is charged as a labelled estimate that covers its own output bound at its own
// tier, on top of the measured turns, instead of nothing or the whole
// reservation, whichever side hangs up.
func TestResponseWebSocketUnfinishedTurn(t *testing.T) {
	finished := receiptTerminal("resp_done", "completed", 1000, 100, `{"cached_tokens":0}`, `,"service_tier":"default"`)
	for _, clientCloses := range []bool{false, true} {
		for tier, factor := range map[string]int64{"": 1, "priority": 2, "auto": 2} {
			t.Run(fmt.Sprintf("client_closes=%v/tier=%s", clientCloses, tier), func(t *testing.T) {
				extra := ""
				if tier != "" {
					extra = fmt.Sprintf(`,"service_tier":%q`, tier)
				}
				run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance, ClientCloses: clientCloses},
					[]string{receiptCreate(""), receiptCreate(extra)}, [][]string{{finished}, receiptStarted("resp_cut")})
				require.Nil(t, run.Err)
				require.Len(t, run.Frames, 2)
				output := receiptTurnCost + factor*64*6
				require.Greater(t, run.Charge, output, "the unfinished turn costs its input and its whole output bound")
				require.LessOrEqual(t, run.Charge, output+factor*100, "a finished turn is not charged its allowance")
				require.Equal(t, true, run.Log.Metadata["billing_estimated"])
				require.Equal(t, "response_stream_incomplete_or_missing_receipt", run.Log.Metadata["billing_estimate_reason"])
			})
		}
	}
}

// TestResponseWebSocketUnfinishedFlatTurn proves that each unfinished turn of a
// model without context tiers adds its own estimate, although measured turns
// already exceed the hold the socket opened with, and that output streamed under
// no client cap is counted.
func TestResponseWebSocketUnfinishedFlatTurn(t *testing.T) {
	// gpt-4.1 costs $2 per 1M input tokens and $8 output: 1 and 4 quota per token.
	const measured = int64(100_000 + 1000*4)
	finished := receiptTerminal("resp_done", "completed", 100_000, 1000, `{"cached_tokens":0}`, `,"service_tier":"default"`)
	started := receiptStarted("resp_cut")
	for range 100 {
		started = append(started, `{"type":"response.output_text.delta","item_id":"msg_1","delta":" red green blue"}`)
	}
	for name, tc := range map[string]struct {
		create   string
		low, top int64
	}{
		"client_cap":      {create: hostedCreate("gpt-4.1", "[]", ""), low: 64 * 4, top: 64*4 + 100},
		"observed_output": {create: `{"type":"response.create","model":"gpt-4.1","input":"hello"}`, low: 200 * 4, top: 800*4 + 100},
		"continuation": {create: `{"type":"response.create","model":"gpt-4.1","input":"go","previous_response_id":"resp_done","max_output_tokens":64}`,
			low: 101_000 + 64*4, top: 101_000 + 64*4 + 100},
	} {
		t.Run(name, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: "gpt-4.1"}, []string{hostedCreate("gpt-4.1", "[]", ""), tc.create}, [][]string{{finished}, started})
			require.Nil(t, run.Err)
			require.Len(t, run.Frames, 2)
			require.Greater(t, run.Charge, measured+tc.low)
			require.LessOrEqual(t, run.Charge, measured+tc.top)
			require.Equal(t, true, run.Log.Metadata["billing_estimated"])
		})
	}
}

// TestResponseWebSocketProviderRefusal proves that a create the provider answers
// with an error before starting any work costs nothing, and does not turn the
// other turns of the socket into estimates.
func TestResponseWebSocketProviderRefusal(t *testing.T) {
	refusal := `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","message":"Previous response not found."}}`
	finished := receiptTerminal("resp_ok", "completed", 1000, 100, `{"cached_tokens":0}`, `,"service_tier":"default"`)
	for name, tc := range map[string]struct {
		script [][]string
		charge int64
	}{
		"only_refused":          {script: [][]string{{refusal}}},
		"refused_then_retried":  {script: [][]string{{refusal}, {finished}}, charge: receiptTurnCost},
		"finished_then_refused": {script: [][]string{{finished}, {refusal}}, charge: receiptTurnCost},
	} {
		t.Run(name, func(t *testing.T) {
			creates := make([]string, len(tc.script))
			for i := range creates {
				creates[i] = receiptCreate("")
			}
			run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance}, creates, tc.script)
			require.Nil(t, run.Err)
			require.Equal(t, tc.charge, run.Charge)
			if tc.charge > 0 {
				require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
			}
		})
	}
	t.Run("error_after_start_is_estimated", func(t *testing.T) {
		run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: receiptWSBalance}, []string{receiptCreate("")},
			[][]string{append(receiptStarted("resp_broken"), `{"type":"error","status":500,"error":{"type":"server_error","message":"boom"}}`)})
		require.Greater(t, run.Charge, int64(64*6))
		require.Equal(t, true, run.Log.Metadata["billing_estimated"])
	})
}

// TestResponseWebSocketFundsRequestedTier proves that the balance must cover a
// turn at the tier it asks for before the provider sees it.
func TestResponseWebSocketFundsRequestedTier(t *testing.T) {
	for name, tc := range map[string]struct {
		model, tier string
		output      int
		balance     int64
		funded      bool
	}{
		// 200,000 output tokens cost 1,200,000 quota at Standard and twice that at Fast.
		"tiered_standard": {model: receiptModel, output: 200_000, balance: 1_500_000, funded: true},
		"tiered_priority": {model: receiptModel, tier: "priority", output: 200_000, balance: 1_500_000},
		"tiered_auto":     {model: receiptModel, tier: "auto", output: 200_000, balance: 1_500_000},
		"tiered_flex":     {model: receiptModel, tier: "flex", output: 200_000, balance: 1_500_000, funded: true},
		// 30,000 gpt-4.1 output tokens cost 120,000 quota, 210,000 at Fast.
		"flat_standard":     {model: "gpt-4.1", output: 30_000, balance: 150_000, funded: true},
		"flat_priority":     {model: "gpt-4.1", tier: "priority", output: 30_000, balance: 150_000},
		"flat_unaffordable": {model: "gpt-4.1", output: 30_000, balance: 100_000},
	} {
		t.Run(name, func(t *testing.T) {
			frame := fmt.Sprintf(`{"type":"response.create","model":%q,"input":"hello","max_output_tokens":%d}`, tc.model, tc.output)
			if tc.tier != "" {
				frame = fmt.Sprintf(`{"type":"response.create","model":%q,"input":"hello","max_output_tokens":%d,"service_tier":%q}`, tc.model, tc.output, tc.tier)
			}
			run := runHostedWS(t, hostedWSOptions{Model: tc.model, Balance: tc.balance}, []string{frame},
				[][]string{{receiptTerminal("resp_fund", "completed", 10, 1, `{"cached_tokens":0}`, "")}})
			if tc.funded {
				require.Nil(t, run.Err)
				require.Len(t, run.Frames, 1)
				require.Positive(t, run.Charge)
				return
			}
			require.Empty(t, run.Frames, "an unfunded turn must not reach the provider")
			require.Equal(t, "insufficient_user_quota", run.CloseReason)
			require.Equal(t, 403, run.Err.StatusCode)
			require.Zero(t, run.Charge)
		})
	}
}

// TestResponseWebSocketReleasesFinishedAllowances proves that a finished turn
// frees the part of its allowance it did not use, so a long session needs funds
// for its measured work and one open turn, not for every turn's upper bound.
func TestResponseWebSocketReleasesFinishedAllowances(t *testing.T) {
	const turns = 6
	var creates []string
	var script [][]string
	for i := range turns {
		creates = append(creates, `{"type":"response.create","model":"`+receiptModel+`","input":"hello"}`)
		script = append(script, []string{receiptTerminal(fmt.Sprintf("resp_%d", i), "completed", 1000, 100, `{"cached_tokens":0}`, `,"service_tier":"default"`)})
	}
	// One turn without a client cap reserves 128,000 output tokens: 768,000 quota.
	run := runHostedWS(t, hostedWSOptions{Model: receiptModel, Balance: 1_000_000}, creates, script)
	require.Nil(t, run.Err)
	require.Len(t, run.Frames, turns)
	require.Equal(t, turns*receiptTurnCost, run.Charge)
}

// TestResponseWebSocketServesTieredModels proves that models whose turns need
// their own tier and cache-write prices are served and charged exactly.
func TestResponseWebSocketServesTieredModels(t *testing.T) {
	details := `{"cached_tokens":1000,"cache_write_tokens":2000,"cache_write_tokens_details":{"ttl_30m_tokens":1000,"ttl_12h_tokens":1000}}`
	// 5000 input tokens (2000 uncached, 1000 read, 1000 per write lifetime) and 100
	// output tokens at Fast, twice the published price per 1M tokens.
	for modelName, charge := range map[string]int64{
		"gpt-6.3-astra": 2 * (2000*4 + 200 + 5000 + 10_000 + 100*20),
		"gpt-6.2-astra": 2 * (2000*4 + 200 + 5000 + 10_000 + 100*20),
		"gpt-6.2-sol":   2 * (2000*1 + 50 + 1250 + 2500 + 100*5),
		"gpt-6.1-terra": 2 * (1000 + 25 + 625 + 1250 + 250),
	} {
		t.Run(modelName, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: modelName, Balance: receiptWSBalance},
				[]string{hostedCreate(modelName, "[]", `,"service_tier":"fast"`)},
				[][]string{{receiptTerminal("resp_m", "completed", 5000, 100, details, `,"service_tier":"priority"`)}})
			require.Nil(t, run.Err)
			require.Len(t, run.Frames, 1)
			require.Equal(t, "fast", frameServiceTier(t, run.Frames[0]))
			require.Equal(t, charge, run.Charge)
			require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
		})
	}
}
