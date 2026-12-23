package controller

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// hostedWSOptions selects the channel and caller of one WebSocket fixture.
type hostedWSOptions struct {
	// Model is the provider model, gpt-4o-mini when empty.
	Model string
	// Group is the group ratio, 1 when zero.
	Group float64
	// Tooling is the channel's tool policy; nil applies provider defaults.
	Tooling *model.ChannelToolingConfig
	// Balance is the user and token quota, wsSettlementBalance when zero.
	Balance int64
	// ClientCloses makes the caller hang up once it has read every scripted event,
	// while the provider keeps the socket open.
	ClientCloses bool
	// DrainLimit bounds the wait for turns whose caller has left, the fixture's
	// short limit when zero. DrainStop starts a shutdown and DrainGrace is the time
	// open turns have from then on, none when zero.
	DrainLimit time.Duration
	DrainStop  <-chan struct{}
	DrainGrace time.Duration
}

// hostedWSRun is a finished WebSocket session.
type hostedWSRun struct {
	// Frames are the frames the provider received.
	Frames []string
	// CloseReason is the reason the gateway gave the caller for closing.
	CloseReason string
	// Err is the handler result.
	Err *relaymodel.ErrorWithStatusCode
	// Charge is the quota taken from the user.
	Charge int64
	// Log is the settled consume log, nil when nothing was settled.
	Log *model.Log
}

// openHostedWS connects a caller to a loopback Responses provider through the real
// handler. Parameters: t owns the fixtures, options selects channel and caller, and
// upstream is the provider. Returns: the caller's socket, and a function that waits
// for the handler, checks that every ledger agrees and completes the run.
func openHostedWS(t *testing.T, options hostedWSOptions, upstream *wsScriptedUpstream) (*websocket.Conn, func(*hostedWSRun)) {
	t.Helper()
	if options.Model == "" {
		options.Model = "gpt-4o-mini"
	}
	if options.Group == 0 {
		options.Group = 1
	}
	balance := options.Balance
	if balance == 0 {
		balance = wsSettlementBalance
	}
	settlements := wsSettlementSetup(t)
	// The handler reads both during the handshake.
	if options.DrainLimit > 0 {
		limitWSDrain(t, options.DrainLimit)
	}
	if options.DrainStop != nil {
		stop, grace := responseWSDrainStop, responseWSDrainGrace
		responseWSDrainStop = options.DrainStop
		responseWSDrainGrace = func() time.Duration { return options.DrainGrace }
		t.Cleanup(func() { responseWSDrainStop, responseWSDrainGrace = stop, grace })
	}
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", fallbackUserID).Update("quota", balance).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", fallbackTokenID).Update("remain_quota", balance).Error)
	hash := sha256.Sum256([]byte(t.Name()))
	requestID := fmt.Sprintf("hosted-ws-%x", hash[:10])
	responseNamespaceCleanLedger(t, requestID)

	channel := &model.Channel{Id: fallbackOpenAIChannelID, Type: channeltype.OpenAI}
	if options.Tooling != nil {
		require.NoError(t, channel.SetToolingConfig(options.Tooling))
	}
	done := make(chan *relaymodel.ErrorWithStatusCode, 1)
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		gmw.SetLogger(c, logger.Logger)
		for key, value := range map[string]any{
			ctxkey.Channel: channeltype.OpenAI, ctxkey.ChannelId: fallbackOpenAIChannelID, ctxkey.ChannelModel: channel,
			ctxkey.TokenId: fallbackTokenID, ctxkey.TokenName: "fallback-token", ctxkey.Id: fallbackUserID,
			ctxkey.Group: "default", ctxkey.ModelMapping: map[string]string{}, ctxkey.ChannelRatio: options.Group,
			ctxkey.RequestModel: options.Model, ctxkey.BaseURL: upstream.server.URL + "/api.openai.com",
			ctxkey.RequestId: requestID, ctxkey.Username: "response-fallback", ctxkey.Config: model.ChannelConfig{},
			ctxkey.UserObj: &model.User{Id: fallbackUserID, Quota: balance}, ctxkey.TokenQuotaUnlimited: false, ctxkey.TokenQuota: balance,
		} {
			c.Set(key, value)
		}
		handled, bizErr := maybeHandleResponseAPIWebSocket(c, metalib.GetByContext(c))
		if !handled {
			t.Errorf("websocket upgrade was not handled")
		}
		done <- bizErr
	})
	gateway := httptest.NewServer(router)
	t.Cleanup(gateway.Close)
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	t.Cleanup(func() { _ = conn.Close() })

	return conn, func(run *hostedWSRun) {
		t.Helper()
		run.Err = wsAwaitHandler(t, done)
		run.Frames = upstream.received()
		run.Charge = balance - reloadUserQuota(t)
		var token model.Token
		require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
		require.Equal(t, balance-run.Charge, token.RemainQuota, "token and user debits must agree")

		settled := settlements()
		if len(settled) == 0 {
			return
		}
		require.Len(t, settled, 1, "one settlement per socket")
		require.Equal(t, run.Charge, settled[0].TotalQuota, "the settlement must equal the debit")
		require.Equal(t, run.Charge, requestCostQuota(t, requestID), "the request cost must equal the debit")
		var logs []model.Log
		require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", requestID, model.LogTypeConsume).Find(&logs).Error)
		require.Len(t, logs, 1, "one settled consume row")
		require.EqualValues(t, run.Charge, logs[0].Quota)
		run.Log = &logs[0]
	}
}

// runHostedWS plays a scripted Responses WebSocket session through the real
// handler and checks that every ledger agrees. Parameters: t owns the fixtures,
// options selects channel and caller, creates are the caller's frames, and script
// holds the provider's events for each frame it receives. Returns: the outcome.
func runHostedWS(t *testing.T, options hostedWSOptions, creates []string, script [][]string) hostedWSRun {
	t.Helper()
	conn, finish := openHostedWS(t, options, newWSScriptedUpstream(t, script, !options.ClientCloses))

	var run hostedWSRun
	for index, create := range creates {
		require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte(create)))
		if index < len(creates)-1 && index < len(script) {
			wsReadN(t, conn, len(script[index]))
		}
	}
	if options.ClientCloses {
		wsReadN(t, conn, len(script[len(creates)-1]))
		require.NoError(t, conn.Close())
	} else {
		run.CloseReason = wsCloseReason(t, conn)
	}
	finish(&run)
	return run
}

// wsCloseReason reads until the gateway closes the caller's socket. Parameters: t
// fails when it does not and conn is the socket. Returns: the close reason.
func wsCloseReason(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	for {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		if _, _, err := conn.ReadMessage(); err != nil {
			var closeErr *websocket.CloseError
			require.ErrorAs(t, err, &closeErr, "the gateway must close the socket rather than time out")
			return closeErr.Text
		}
	}
}

// hostedCreate renders a response.create frame. Parameters: modelName is the
// requested model, tools is the raw tools array, and extra holds further fields
// with a leading comma. Returns: the frame.
func hostedCreate(modelName, tools, extra string) string {
	return fmt.Sprintf(`{"type":"response.create","model":%q,"input":"hello","max_output_tokens":64,"tools":%s%s}`, modelName, tools, extra)
}

// hostedCompleted renders a terminal response of 1000 input and 100 output
// tokens. Parameters: id is the response ID, output the comma-separated output
// items, and extra further fields with a leading comma. Returns: the response.
func hostedCompleted(id, output, extra string) string {
	return fmt.Sprintf(`{"id":%q,"object":"response","status":"completed","created_at":1766400000,"completed_at":1766400030,"output":[%s],"usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}%s}`, id, output, extra)
}

// hostedToolCase is one priced tool use, shared by every transport.
type hostedToolCase struct {
	name  string
	tools string
	// output holds the finished output items and extra further response fields.
	output, extra string
	// cost is the provider's price of the tool work in quota (500000 per USD).
	cost int64
}

// hostedToolCases returns one case per hosted tool and tariff. Costs are worked
// out by hand from OpenAI's price list: web search $10/1k, preview search on a
// non-reasoning model $25/1k, file search $2.50/1k, containers $0.03 per GB and
// session, gpt-image-2.6-sunburst $5/$8/$30 per 1M text, image and output tokens.
func hostedToolCases(prefix string) []hostedToolCase {
	search := func(id, action string) string {
		return fmt.Sprintf(`{"id":%q,"type":"web_search_call","status":"completed","action":{"type":%q}}`, prefix+id, action)
	}
	run := func(kind, id, container string) string {
		return fmt.Sprintf(`{"id":%q,"type":%q,"status":"completed","container_id":%q}`, prefix+id, kind, prefix+container)
	}
	return []hostedToolCase{
		{name: "web_search_counts_only_searches", tools: `[{"type":"web_search"}]`, cost: 2 * 5000,
			output: search("s1", "search") + "," + search("s2", "search") + "," + search("s3", "open_page") + "," + search("s4", "find_in_page")},
		{name: "web_search_provider_count_wins", tools: `[{"type":"web_search"}]`, cost: 3 * 5000,
			output: search("p1", "search"), extra: `,"tool_usage":{"web_search":{"num_requests":3}}`},
		{name: "web_search_preview", tools: `[{"type":"web_search_preview"}]`, cost: 12500, output: search("v1", "search")},
		{name: "file_search", tools: `[{"type":"file_search","vector_store_ids":["vs_1"]}]`, cost: 2 * 1250,
			output: `{"id":"` + prefix + `f1","type":"file_search_call","status":"completed"},{"id":"` + prefix + `f2","type":"file_search_call","status":"completed"}`},
		{name: "code_interpreter_one_container", tools: `[{"type":"code_interpreter","container":{"type":"auto"}}]`, cost: 15000,
			output: run("code_interpreter_call", "c1", "cntr_a") + "," + run("code_interpreter_call", "c2", "cntr_a")},
		{name: "code_interpreter_two_containers_4g", tools: `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"4g"}}]`, cost: 2 * 60000,
			output: run("code_interpreter_call", "c3", "cntr_b") + "," + run("code_interpreter_call", "c4", "cntr_c")},
		{name: "shell_container", tools: `[{"type":"shell","environment":{"type":"container_auto"}}]`, cost: 15000,
			output: `{"id":"` + prefix + `h1","type":"shell_call","status":"completed","environment":{"type":"container_reference","container_id":"` + prefix + `cntr_h"}}`},
		{name: "shell_local_is_free", tools: `[{"type":"shell","environment":{"type":"local"}}]`, cost: 0,
			output: `{"id":"` + prefix + `h2","type":"shell_call","status":"completed","environment":{"type":"local"}}`},
		{name: "image_generation_tokens", tools: `[{"type":"image_generation"}]`, cost: 19250,
			output: `{"id":"` + prefix + `i1","type":"image_generation_call","status":"completed"}`,
			extra:  `,"tool_usage":{"image_gen":{"input_tokens":1100,"input_tokens_details":{"text_tokens":100,"image_tokens":1000},"output_tokens":1000,"total_tokens":2100}}`},
		{name: "mcp_costs_tokens_only", tools: `[{"type":"mcp","server_label":"docs","server_url":"https://mcp.example.com"}]`, cost: 0,
			output: `{"id":"` + prefix + `m1","type":"mcp_call","status":"completed","server_label":"docs","name":"lookup"}`},
		{name: "computer_preview_costs_tokens_only", tools: `[{"type":"computer_use_preview","display_width":1024,"display_height":768,"environment":"browser"}]`, cost: 0,
			output: `{"id":"` + prefix + `k2","type":"computer_call","status":"completed","call_id":"call_2"}`},
		{name: "computer_costs_tokens_only", tools: `[{"type":"computer"}]`, cost: 0,
			output: `{"id":"` + prefix + `k1","type":"computer_call","status":"completed","call_id":"call_1"}`},
	}
}

// splitHostedItems returns the items of a comma-separated output list. Parameters:
// t fails on invalid JSON and output is the list. Returns: the raw items.
func splitHostedItems(t *testing.T, output string) []string {
	t.Helper()
	var raw []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte("["+output+"]"), &raw))
	items := make([]string, 0, len(raw))
	for _, item := range raw {
		items = append(items, string(item))
	}
	return items
}

// hostedTokenCost is the gpt-4o-mini price of hostedCompleted's tokens in quota:
// 1000 input tokens at $0.15/1M and 100 output tokens at $0.60/1M.
const hostedTokenCost = int64(105)

// TestHostedToolWebSocketCharges proves that every hosted tool used over the
// native Responses WebSocket is charged exactly once at its own tariff, however
// often its events repeat, and that the group ratio scales tokens only.
func TestHostedToolWebSocketCharges(t *testing.T) {
	for _, group := range []float64{1, 2} {
		for _, tc := range hostedToolCases(fmt.Sprintf("ws%v_", group)) {
			t.Run(fmt.Sprintf("group=%v/%s", group, tc.name), func(t *testing.T) {
				response := hostedCompleted("resp_"+tc.name, tc.output, tc.extra)
				events := []string{`{"type":"response.created","response":{"id":"resp_` + tc.name + `","status":"in_progress","output":[]}}`}
				for _, item := range splitHostedItems(t, tc.output) {
					done := `{"type":"response.output_item.done","output_index":0,"item":` + item + `}`
					events = append(events, `{"type":"response.output_item.added","output_index":0,"item":`+item+`}`, done, done)
				}
				terminal := `{"type":"response.completed","response":` + response + `}`
				events = append(events, terminal, terminal)
				run := runHostedWS(t, hostedWSOptions{Group: group}, []string{hostedCreate("gpt-4o-mini", tc.tools, "")}, [][]string{events})
				require.Nil(t, run.Err)
				require.Len(t, run.Frames, 1)
				require.Equal(t, int64(group)*hostedTokenCost+tc.cost, run.Charge)
				require.NotNil(t, run.Log)
				require.Equal(t, 1000, run.Log.PromptTokens)
				require.Equal(t, 100, run.Log.CompletionTokens)
			})
		}
	}
}

// TestHostedToolWebSocketSeveralResponses proves that a socket carrying several
// responses charges the tools of each one, that a container both responses share
// costs one session per response, and that a response without tools adds none.
func TestHostedToolWebSocketSeveralResponses(t *testing.T) {
	container := `{"id":%q,"type":"code_interpreter_call","status":"completed","container_id":"cntr_shared"}`
	script := [][]string{
		{`{"type":"response.completed","response":` + hostedCompleted("resp_first", fmt.Sprintf(container, "ci_1"), "") + `}`},
		{`{"type":"response.completed","response":` + hostedCompleted("resp_second", fmt.Sprintf(container, "ci_2")+`,{"id":"fs_1","type":"file_search_call","status":"completed"}`, "") + `}`},
		{`{"type":"response.completed","response":` + hostedCompleted("resp_third", "", "") + `}`},
	}
	run := runHostedWS(t, hostedWSOptions{}, []string{
		hostedCreate("gpt-4o-mini", `[{"type":"code_interpreter","container":{"type":"auto"}}]`, ""),
		hostedCreate("gpt-4o-mini", `[{"type":"code_interpreter","container":"cntr_shared"},{"type":"file_search","vector_store_ids":["vs_1"]}]`, ""),
		hostedCreate("gpt-4o-mini", `[]`, ""),
	}, script)
	require.Nil(t, run.Err)
	require.Len(t, run.Frames, 3)
	require.Equal(t, 3*hostedTokenCost+2*15000+1250, run.Charge)
}

// TestHostedToolWebSocketRefusals proves that a tool the channel does not permit,
// or whose charge the gateway cannot determine, never reaches the provider and
// costs the caller nothing.
func TestHostedToolWebSocketRefusals(t *testing.T) {
	answer := [][]string{{`{"type":"response.completed","response":` + hostedCompleted("resp_refused", "", "") + `}`}}
	for name, tc := range map[string]struct {
		frame   string
		tooling *model.ChannelToolingConfig
		reason  string
	}{
		"unknown_paid_type":        {frame: hostedCreate("gpt-4o-mini", `[{"type":"future_paid_tool"}]`, ""), reason: "tool_billing_not_supported"},
		"not_in_whitelist":         {frame: hostedCreate("gpt-4o-mini", `[{"type":"file_search","vector_store_ids":["vs_1"]}]`, ""), tooling: &model.ChannelToolingConfig{Whitelist: []string{"web_search"}}, reason: "tool_not_allowed"},
		"search_not_in_whitelist":  {frame: hostedCreate("gpt-4o-mini", `[{"type":"web_search_preview_2025_03_11"}]`, ""), tooling: &model.ChannelToolingConfig{Whitelist: []string{"file_search"}}, reason: "tool_not_allowed"},
		"second_tool_refused":      {frame: hostedCreate("gpt-4o-mini", `[{"type":"function","name":"f"},{"type":"image_generation"}]`, ""), tooling: &model.ChannelToolingConfig{Whitelist: []string{"web_search"}}, reason: "tool_not_allowed"},
		"unpriced_container_size":  {frame: hostedCreate("gpt-4o-mini", `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"128g"}}]`, ""), reason: "tool_billing_not_supported"},
		"hosted_tool_search":       {frame: hostedCreate("gpt-4o-mini", `[{"type":"tool_search"}]`, ""), reason: "tool_billing_not_supported"},
		"hosted_in_discovery":      {frame: `{"type":"response.create","model":"gpt-4o-mini","input":[{"type":"tool_search_output","call_id":"s","execution":"client","tools":[{"type":"image_generation"}]}]}`, reason: "tool_billing_not_supported"},
		"duplicate_tools_key":      {frame: `{"type":"response.create","model":"gpt-4o-mini","input":"hi","tools":[{"type":"image_generation"}],"tools":[]}`, reason: "tool_billing_not_supported"},
		"case_varied_tools_key":    {frame: `{"type":"response.create","model":"gpt-4o-mini","input":"hi","Tools":[{"type":"image_generation"}]}`, reason: "tool_billing_not_supported"},
		"duplicate_tool_type":      {frame: hostedCreate("gpt-4o-mini", `[{"type":"future_paid_tool","type":"function","name":"f"}]`, ""), reason: "tool_billing_not_supported"},
		"ambiguous_container_size": {frame: hostedCreate("gpt-4o-mini", `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"64g","Memory_Limit":"1g"}}]`, ""), reason: "tool_billing_not_supported"},
	} {
		t.Run(name, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Tooling: tc.tooling}, []string{tc.frame}, answer)
			require.Empty(t, run.Frames, "the refused frame must not reach the provider")
			require.Equal(t, tc.reason, run.CloseReason)
			require.NotNil(t, run.Err)
			require.Equal(t, 400, run.Err.StatusCode)
			require.Zero(t, run.Charge)
			require.Nil(t, run.Log)
		})
	}
}

// TestHostedToolWebSocketRefusalKeepsEarlierCharge proves that refusing a later
// frame still settles the work the socket already received.
func TestHostedToolWebSocketRefusalKeepsEarlierCharge(t *testing.T) {
	run := runHostedWS(t, hostedWSOptions{}, []string{
		hostedCreate("gpt-4o-mini", `[{"type":"file_search","vector_store_ids":["vs_1"]}]`, ""),
		hostedCreate("gpt-4o-mini", `[{"type":"future_paid_tool"}]`, ""),
	}, [][]string{{`{"type":"response.completed","response":` + hostedCompleted("resp_kept", `{"id":"fs_kept","type":"file_search_call","status":"completed"}`, "") + `}`}, {}, {}})
	require.Len(t, run.Frames, 1)
	require.Equal(t, "tool_billing_not_supported", run.CloseReason)
	require.Equal(t, hostedTokenCost+1250, run.Charge)
}
