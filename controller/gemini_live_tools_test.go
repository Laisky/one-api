package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// Quotas of one use of Google's tools at 500,000 quota per USD, written by hand from the
// price lists of 2026-12-22: $14 per 1,000 queries since Gemini 3, and for Gemini 2.5
// $35 per 1,000 grounded prompts of Google Search and $45 of enterprise search.
const (
	liveQueryQuota            = 7_000
	livePromptQuota           = 17_500
	liveEnterprisePromptQuota = 22_500
)

// liveSearchSetup declares Google Search beside a function, spelled like Google's raw
// WebSocket samples.
const liveSearchSetup = `{"setup":{"model":"` + liveBudgetModel + `","tools":[{"google_search":{}},{"function_declarations":[{"name":"lookup"}]}]}}`

// liveGrounding returns a server frame with grounding metadata. Parameters: queries are
// the reported search queries. Returns: the frame.
func liveGrounding(queries ...string) []byte {
	list, _ := json.Marshal(queries)
	return []byte(`{"serverContent":{"groundingMetadata":{"webSearchQueries":` + string(list) +
		`,"groundingChunks":[{"web":{"uri":"https://example.invalid","title":"t"}}]}}}`)
}

// liveSays is a frame of model output.
var liveSays = []byte(`{"serverContent":{"modelTurn":{"parts":[{"text":"hi"}]}}}`)

// liveToolSession is the settled outcome of one scripted session.
type liveToolSession struct {
	reason   string
	charge   int64
	row      model.Log
	toolRows map[string]int64
	toolCost map[string]int64
	frames   []liveProviderFrame
}

// runLiveToolSession plays one session through the production Live route. Parameters: opts
// seeds the ledger; setup is the caller's first frame; script maps the count of client
// frames to the provider frames sent after it; final ends the provider's side after that
// many client frames; inputs are the caller's frames. Returns: the settled outcome.
func runLiveToolSession(t *testing.T, opts liveBudgetOptions, setup string, script map[int][][]byte, final int, inputs ...string) liveToolSession {
	t.Helper()
	if opts.UserQuota == 0 {
		opts.UserQuota, opts.TokenQuota = 10_000_000, 10_000_000
	}
	if opts.Group == 0 {
		opts.Group = 1
	}
	recorder := newLiveRecorder(opts.UserQuota, opts.TokenQuota, script)
	recorder.final = final
	env := newLiveBudgetEnv(t, opts, recorder.serve)
	conn := env.connectSetup(setup)
	for i, input := range inputs {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(input)))
		if i == len(inputs)-1 {
			break
		}
		for range script[i+1] {
			_, _, err := conn.ReadMessage()
			require.NoError(t, err)
		}
	}
	session := liveToolSession{reason: awaitClose(conn, 5*time.Second), toolRows: map[string]int64{}, toolCost: map[string]int64{}}
	env.finish()
	frames, errs := recorder.snapshot()
	require.Empty(t, errs)
	session.frames = frames
	user, token := env.balances()
	require.Equal(t, opts.UserQuota-user, opts.TokenQuota-token, "key and account pay the same")
	session.charge = opts.UserQuota - user
	for _, rows := range env.consumeLogs() {
		require.Len(t, rows, 1, "a session settles once")
		session.row = rows[0]
	}
	require.EqualValues(t, session.charge, session.row.Quota)
	var tools []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeTool).Find(&tools).Error)
	for _, row := range tools {
		var name string
		for _, candidate := range []string{"web_search", "web_grounding_enterprise", "google_maps_grounding", "grounding_with_your_data", "code_execution", "url_context"} {
			if strings.Contains(row.ModelName, candidate) || strings.Contains(row.Content, candidate) {
				name = candidate
			}
		}
		require.NotEmpty(t, name, "tool row %+v", row)
		session.toolRows[name]++
		session.toolCost[name] += int64(row.Quota)
	}
	return session
}

// TestGeminiLiveSearchIsChargedPerUniqueQuery plays a searching turn whose grounding
// metadata grows and repeats, also after the receipt. Each unique query and one that
// Google does not report are charged once, on top of the exact tokens; the next turn, which
// does not search, costs its tokens only.
func TestGeminiLiveSearchIsChargedPerUniqueQuery(t *testing.T) {
	session := runLiveToolSession(t, liveBudgetOptions{}, liveSearchSetup, map[int][][]byte{
		1: {liveSays, liveGrounding("rain rome"), liveGrounding("rain rome", "rain pisa"), liveGrounding("rain pisa", " ", "rain bari"),
			liveReceiptFrame(1000, 0, 0, 100, 0, 0), liveGrounding("rain rome", "rain bari")},
		2: {liveSays, liveReceiptFrame(2000, 0, 0, 100, 0, 0)},
	}, 2, liveTextInput("weather"), liveTextInput("thanks"))
	// 1000*0.375 + 100*2.25 = 600 and 2000*0.375 + 100*2.25 = 975.
	require.EqualValues(t, 600+975+4*liveQueryQuota, session.charge)
	require.Equal(t, map[string]int64{"web_search": 4}, session.toolRows)
	require.Equal(t, map[string]int64{"web_search": 4 * liveQueryQuota}, session.toolCost)
	require.Equal(t, true, session.row.Metadata["realtime_billing_complete"])
	require.Equal(t, map[string]any{"web_search": float64(4)}, session.row.Metadata["realtime_hosted_tools"])
	require.Equal(t, liveUncitedQueries, session.row.Metadata["realtime_hosted_tools_upper_bound"])
}

// TestGeminiLiveToolCharges covers what each kind of evidence costs in one turn whose
// receipt is 1000 text input and 100 text output tokens. The expected uses follow from
// the price lists: Gemini 2 charges a grounded prompt once.
func TestGeminiLiveToolCharges(t *testing.T) {
	const live25 = "gemini-2.5-flash-native-audio-preview-12-2025"
	call := func(kind, args string) []byte {
		return []byte(`{"serverContent":{"modelTurn":{"parts":[{"toolCall":{"id":"1","toolType":"` + kind + `","args":` + args + `}}]}}}`)
	}
	for _, tc := range []struct {
		name  string
		opts  liveBudgetOptions
		tools string
		turn  [][]byte
		// tokens is the charge of the receipt and uses what is added by tool.
		tokens int64
		uses   map[string]int64
		price  int64
	}{
		{name: "declared_but_unused", tools: `{"googleSearch":{}}`, turn: [][]byte{liveSays}, tokens: 600, uses: map[string]int64{}},
		{name: "chunks_without_queries", tools: `{"googleSearch":{}}`, turn: [][]byte{liveSays, liveGrounding()}, tokens: 600,
			uses: map[string]int64{"web_search": 2}, price: liveQueryQuota},
		{name: "queries_only_in_tool_call", tools: `{"googleSearch":{}}`, turn: [][]byte{call("GOOGLE_SEARCH_WEB", `{"queries":["a","b"]}`), liveGrounding("a")},
			tokens: 600, uses: map[string]int64{"web_search": 3}, price: liveQueryQuota},
		{name: "maps_does_not_report_queries", tools: `{"googleMaps":{}}`,
			turn:   [][]byte{liveSays, []byte(`{"serverContent":{"groundingMetadata":{"groundingChunks":[{"maps":{"title":"cafe"}}]}}}`)},
			tokens: 600, uses: map[string]int64{"google_maps_grounding": 4}, price: liveQueryQuota},
		{name: "code_execution_costs_tokens", tools: `{"codeExecution":{}}`,
			turn:   [][]byte{[]byte(`{"serverContent":{"modelTurn":{"parts":[{"executableCode":{"language":"PYTHON","code":"print(1)"}},{"codeExecutionResult":{"output":"1"}}]}}}`)},
			tokens: 600, uses: map[string]int64{"code_execution": 1}},
		{name: "operator_price_and_free_group", opts: liveBudgetOptions{Group: 0.5, Tooling: &model.ChannelToolingConfig{
			Pricing: map[string]model.ToolPricingLocal{"web_search": {QuotaPerCall: 11}}}}, tools: `{"googleSearch":{}}`,
			turn: [][]byte{liveSays, liveGrounding("a")}, tokens: 300, uses: map[string]int64{"web_search": 2}, price: 11},
		{name: "enterprise_search_on_vertex", opts: liveBudgetOptions{Vertex: true, NoEntry: true}, tools: `{"enterpriseWebSearch":{}}`,
			turn: [][]byte{liveSays, liveGrounding("a", "b")}, tokens: 600, uses: map[string]int64{"web_grounding_enterprise": 3}, price: liveQueryQuota},
		{name: "gemini_2_charges_the_prompt", opts: liveBudgetOptions{Model: live25}, tools: `{"googleSearch":{}}`,
			// The fixture's channel prices are 1 quota per input and 3 per output token.
			turn: [][]byte{liveSays, liveGrounding("a", "b", "c")}, tokens: 1300, uses: map[string]int64{"web_search": 1}, price: livePromptQuota},
		{name: "gemini_2_on_vertex", opts: liveBudgetOptions{Vertex: true, Model: "gemini-live-2.5-flash-native-audio", NoEntry: true},
			// 1000 text tokens at $0.50/M are 250 quota and 100 at $2/M are 100.
			tools: `{"enterpriseWebSearch":{}}`, turn: [][]byte{liveSays, liveGrounding("a", "b")}, tokens: 350,
			uses: map[string]int64{"web_grounding_enterprise": 1}, price: liveEnterprisePromptQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := tc.opts.Model
			if name == "" {
				name = liveBudgetModel
			}
			session := runLiveToolSession(t, tc.opts, `{"setup":{"model":"`+name+`","tools":[`+tc.tools+`]}}`,
				map[int][][]byte{1: append(tc.turn, liveReceiptFrame(1000, 0, 0, 100, 0, 0))}, 1, liveTextInput("go"))
			want := tc.tokens
			for _, n := range tc.uses {
				want += n * tc.price
			}
			require.Equal(t, want, session.charge)
			require.Equal(t, tc.uses, session.toolRows)
			require.Equal(t, true, session.row.Metadata["realtime_billing_complete"])
		})
	}
}

// TestGeminiLiveToolsWithoutReceipt ends turns without their receipt. Every declared tool
// with a price is then assumed to have run at least once, and more when the metadata
// proved more; the tokens stay the funded estimate.
func TestGeminiLiveToolsWithoutReceipt(t *testing.T) {
	const both = `{"setup":{"model":"` + liveBudgetModel + `","tools":[{"googleSearch":{}},{"googleMaps":{}},{"codeExecution":{}}]}}`
	const none = `{"setup":{"model":"` + liveBudgetModel + `"}}`
	for _, tc := range []struct {
		name   string
		script map[int][][]byte
		final  int
		uses   map[string]int64
		// tokens bounds the charge besides the tools; zero means the admission reservation.
		tokens int64
	}{
		// 3,000 output tokens at 6, 8,192 text tokens at 0.375 from each of three tools, and
		// the setup.
		{name: "requested_turn_is_never_seen", final: 1, uses: map[string]int64{"web_search": 1, "google_maps_grounding": 1}, tokens: 18_000 + 9_216 + 500},
		{name: "turn_breaks_off", script: map[int][][]byte{1: {liveSays}}, final: 1,
			uses: map[string]int64{"web_search": 1, "google_maps_grounding": 1}},
		{name: "metadata_proves_more", script: map[int][][]byte{1: {liveSays, liveGrounding("a", "b", "c")}}, final: 1,
			uses: map[string]int64{"web_search": 4, "google_maps_grounding": 1}},
		{name: "turn_ends_without_receipt_before_the_next", final: 2,
			script: map[int][][]byte{1: {liveSays, liveGrounding("a"), []byte(`{"serverContent":{"turnComplete":true}}`)}, 2: {liveSays, liveReceiptFrame(1000, 0, 0, 100, 0, 0)}},
			uses:   map[string]int64{"web_search": 2, "google_maps_grounding": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs := []string{liveTextInput("one"), liveTextInput("two")}[:tc.final]
			with := runLiveToolSession(t, liveBudgetOptions{}, both, tc.script, tc.final, inputs...)
			var tools int64
			for _, n := range tc.uses {
				tools += n * liveQueryQuota
			}
			require.Equal(t, tc.uses, with.toolRows)
			require.Equal(t, false, with.row.Metadata["realtime_billing_complete"])
			require.Equal(t, true, with.row.Metadata[model.LogMetadataKeyEstimatedCharge])
			without := runLiveToolSession(t, liveBudgetOptions{}, none, tc.script, tc.final, inputs...)
			require.Empty(t, without.toolRows)
			// Without tools the session keeps the larger of its admission reservation,
			// 120 s of audio in both directions = 3000*1.5 + 3000*6 = 22,500, and its
			// evidence, which is smaller here.
			require.EqualValues(t, 22_500, without.charge)
			require.GreaterOrEqual(t, with.charge, tools)
			require.Less(t, with.charge, tools+max(tc.tokens, 22_500))
		})
	}
}

// TestGeminiLiveToolsMustBeFunded proves that the charge of a tool is reserved before a
// turn that may use it starts, and that work a turn proves beyond that is reserved before
// the turn goes on.
func TestGeminiLiveToolsMustBeFunded(t *testing.T) {
	// A turn reserves 3000 output tokens at 6 = 18,000 and 8192 tokens of search results at
	// 0.375 = 3,072 besides five searches = 35,000. An account of 50,000 cannot pay that.
	poor := runLiveToolSession(t, liveBudgetOptions{UserQuota: 50_000, TokenQuota: 50_000}, liveSearchSetup, nil, 0, liveTextInput("weather"))
	require.Equal(t, liveQuotaCloseReason, poor.reason)
	require.Empty(t, poor.frames, "the request never reached Google")

	enough := runLiveToolSession(t, liveBudgetOptions{UserQuota: 60_000, TokenQuota: 60_000}, liveSearchSetup,
		map[int][][]byte{1: {liveSays, liveReceiptFrame(1000, 0, 0, 100, 0, 0)}}, 1, liveTextInput("weather"))
	require.Len(t, enough.frames, 1)
	require.GreaterOrEqual(t, enough.frames[0].UserDebit, int64(35_000+18_000+3_072))
	require.EqualValues(t, 600, enough.charge, "unused reservations are refunded")

	// Eight queries and the unreported one cost 63,000; the session stops at the frame
	// that proves them and still pays what the balance holds.
	greedy := runLiveToolSession(t, liveBudgetOptions{UserQuota: 62_000, TokenQuota: 62_000}, liveSearchSetup,
		map[int][][]byte{1: {liveSays, liveGrounding("1", "2", "3", "4", "5", "6", "7", "8"), liveSays}}, 0, liveTextInput("weather"))
	require.Equal(t, liveQuotaCloseReason, greedy.reason)
	require.Positive(t, greedy.charge)
}

// TestGeminiLiveToolPolicy applies the channel's tool policy to the setup and to a later
// update of the tools. The refusal names the field, and nothing reaches Google.
func TestGeminiLiveToolPolicy(t *testing.T) {
	whitelist := func(names ...string) liveBudgetOptions {
		return liveBudgetOptions{Tooling: &model.ChannelToolingConfig{Whitelist: names}}
	}
	vertex := func(opts liveBudgetOptions) liveBudgetOptions {
		opts.Vertex, opts.NoEntry = true, true
		return opts
	}
	for _, tc := range []struct {
		name, tools, refusal string
		opts                 liveBudgetOptions
	}{
		{name: "whitelist_without_search", opts: whitelist("code_execution"), tools: `[{"googleSearch":{}}]`,
			refusal: "setup.tools[0].googleSearch is not allowed on this channel"},
		{name: "whitelist_with_search", opts: whitelist("web_search"), tools: `[{"googleSearch":{}}]`},
		{name: "whitelist_with_the_vertex_name", opts: vertex(whitelist("google_search_grounding")), tools: `[{"google_search":{}}]`},
		{name: "whitelist_without_code", opts: whitelist("web_search"), tools: `[{"functionDeclarations":[{"name":"f"}]},{"codeExecution":{}}]`,
			refusal: "setup.tools[1].codeExecution is not allowed on this channel"},
		{name: "unpriced_enterprise_search", tools: `[{"enterpriseWebSearch":{}}]`,
			refusal: "setup.tools[0].enterpriseWebSearch has no price on this channel"},
		{name: "retrieval_needs_the_operator", opts: vertex(liveBudgetOptions{}), tools: `[{"retrieval":{}}]`,
			refusal: "setup.tools[0].retrieval is not allowed on this channel"},
		{name: "retrieval_allowed", opts: vertex(whitelist("grounding_with_your_data")), tools: `[{"retrieval":{}}]`},
		{name: "computer_use", tools: `[{"computerUse":{}}]`, refusal: "setup.tools[0].computerUse has no supported billing path"},
		{name: "mcp_servers", tools: `[{"mcp_servers":[{"name":"x"}]}]`, refusal: "setup.tools[0].mcp_servers has no supported billing path"},
		{name: "unknown_tool", tools: `[{"teleport":{}}]`, refusal: "setup.tools[0].teleport is not a documented Live field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.UserQuota, opts.TokenQuota, opts.Group = 1_000_000, 1_000_000, 1
			env := newLiveBudgetEnv(t, opts, newLiveRecorder(1_000_000, 1_000_000, nil).serve)
			setup := `{"setup":{"model":"` + liveBudgetModel + `","tools":` + tc.tools + `}}`
			if tc.refusal == "" {
				_ = env.connectSetup(setup).Close()
				env.finish()
				require.EqualValues(t, 1, env.setups.Load())
				return
			}
			conn, _, err := websocket.DefaultDialer.Dial(env.gateway, nil)
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(setup)))
			require.Contains(t, awaitClose(conn, 5*time.Second), "gemini_live_invalid_setup: "+tc.refusal)
			env.finish()
			require.Zero(t, env.setups.Load(), "a refused setup is never forwarded")
			user, _ := env.balances()
			require.EqualValues(t, 1_000_000, user)
		})
	}
}
