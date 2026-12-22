package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// hostedHTTPOptions describes one HTTP request with hosted tools.
type hostedHTTPOptions struct {
	// Path selects the API the caller uses.
	Path string
	// Body is the caller's request; its model must be "alias".
	Body string
	// Model is the provider model, gpt-4o-mini when empty.
	Model string
	// Channel is the channel type, OpenAI when zero.
	Channel int
	// Group is the group ratio, 1 when zero.
	Group float64
	// Tooling is the channel's tool policy; nil applies provider defaults.
	Tooling *model.ChannelToolingConfig
	// Price is the operator's token price of Model; nil applies the catalog.
	Price *model.ModelConfigLocal
	// Unmapped sends Model as the caller's model, so that no mapping applies.
	Unmapped bool
	// Prepare changes the request context before the relay, when set.
	Prepare func(c *gin.Context)
	// Balance is the user and token quota, 1,000,000 when zero.
	Balance int64
	// Stream makes the provider answer with Events instead of Response.
	Stream bool
	// Response is the provider's buffered Responses object.
	Response string
	// Rounds are the buffered answers of a request with several provider calls; the
	// last one repeats. Empty uses Response for each call.
	Rounds []string
	// Events are the provider's stream events.
	Events []string
	// Refuse returns the body of a status 400 for a request that the provider refuses,
	// and "" for any other; nil refuses nothing.
	Refuse func(path string, body []byte) string
}

// hostedHTTPRun is a finished HTTP request.
type hostedHTTPRun struct {
	// Calls counts the requests that reached the provider.
	Calls int32
	// Path and Sent are the path and body of the first of them.
	Path, Sent string
	// Last is the body of the last of them.
	Last string
	// Reply is the body the caller received.
	Reply string
	// Err is the handler result.
	Err *relaymodel.ErrorWithStatusCode
	// Charge is the quota taken from the user.
	Charge int64
	// Log is the settled consume log, nil when nothing was settled.
	Log *model.Log
}

// runHostedHTTP relays one request to a loopback Responses provider through the
// real handler and checks that every ledger agrees. Parameters: t owns the
// fixtures and options describe the request and answer. Returns: the outcome.
func runHostedHTTP(t *testing.T, options hostedHTTPOptions) hostedHTTPRun {
	t.Helper()
	if options.Model == "" {
		options.Model = "gpt-4o-mini"
	}
	if options.Channel == 0 {
		options.Channel = channeltype.OpenAI
	}
	if options.Group == 0 {
		options.Group = 1
	}
	if options.Balance == 0 {
		options.Balance = 1_000_000
	}
	xaiVideoSetup(t, options.Balance, false)

	var calls atomic.Int32
	sent := make(chan [2]string, 4)
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := int(calls.Add(1))
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		select {
		case sent <- [2]string{r.URL.Path, string(body)}:
		default:
		}
		if options.Refuse != nil {
			if refusal := options.Refuse(r.URL.Path, body); refusal != "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, refusal)
				return
			}
		}
		if !options.Stream {
			w.Header().Set("Content-Type", "application/json")
			answer := options.Response
			if len(options.Rounds) > 0 {
				answer = options.Rounds[min(call, len(options.Rounds))-1]
			}
			_, _ = io.WriteString(w, answer)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range options.Events {
			var head struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal([]byte(event), &head)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", head.Type, event)
			w.(http.Flusher).Flush()
		}
	}))
	t.Cleanup(provider.Close)
	previous := client.HTTPClient
	client.HTTPClient = provider.Client()
	t.Cleanup(func() { client.HTTPClient = previous })

	c, recorder, id := protocolContext(t, options.Channel, options.Model, options.Path, options.Body,
		provider.URL+"/api.openai.com", options.Balance, options.Group, false, options.Price)
	if options.Unmapped {
		c.Set(ctxkey.ModelMapping, map[string]string{})
		c.Set(ctxkey.RequestModel, options.Model)
	}
	if options.Prepare != nil {
		options.Prepare(c)
	}
	if options.Tooling != nil {
		channel := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
		require.NoError(t, channel.SetToolingConfig(options.Tooling))
	}
	responseNamespaceCleanLedger(t, id)

	var run hostedHTTPRun
	switch options.Path {
	case "/v1/responses":
		run.Err = RelayResponseAPIHelper(c)
	case "/v1/chat/completions":
		run.Err = RelayTextHelper(c)
	case "/v1/messages":
		run.Err = RelayClaudeMessagesHelper(c)
	default:
		t.Fatalf("unsupported path %q", options.Path)
	}
	drainCriticalTasks(t)
	run.Reply = recorder.Body.String()
	run.Calls = calls.Load()
	if run.Calls > 0 {
		first := <-sent
		run.Path, run.Sent, run.Last = first[0], first[1], first[1]
		for len(sent) > 0 {
			run.Last = (<-sent)[1]
		}
	}
	if run.Err == nil {
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	}
	run.Charge = options.Balance - reloadUserQuota(t)
	var token model.Token
	require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
	require.Equal(t, options.Balance-run.Charge, token.RemainQuota, "token and user debits must agree")
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", id, model.LogTypeConsume).Find(&logs).Error)
	if len(logs) == 0 {
		return run
	}
	require.Len(t, logs, 1, "one settled consume row")
	require.EqualValues(t, run.Charge, logs[0].Quota)
	run.Log = &logs[0]
	if run.Charge == 0 {
		return run // a refunded reservation has no request cost
	}
	require.Equal(t, run.Charge, requestCostQuota(t, id), "the request cost must equal the debit")
	return run
}

// hostedStreamEvents renders the events of one streamed response, repeating each
// finished item as a provider retry would. Parameters: t fails on invalid items,
// id is the response ID, output its comma-separated items, and response the
// terminal response object. Returns: the events in order.
func hostedStreamEvents(t *testing.T, id, output, response string) []string {
	t.Helper()
	events := []string{fmt.Sprintf(`{"type":"response.created","response":{"id":%q,"object":"response","status":"in_progress","output":[]}}`, id)}
	for index, item := range splitHostedItems(t, output) {
		done := fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, item)
		events = append(events, fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":%s}`, index, item), done, done)
	}
	return append(events, `{"type":"response.completed","response":`+response+`}`)
}

// hostedHTTPBody renders the caller's request for one API. Parameters: path is
// the API, tools its raw tools array, and stream asks for a stream. Returns: the
// body.
func hostedHTTPBody(path, tools string, stream bool) string {
	switch path {
	case "/v1/responses":
		return fmt.Sprintf(`{"model":"alias","input":"hello","max_output_tokens":64,"stream":%t,"tools":%s}`, stream, tools)
	case "/v1/messages":
		return fmt.Sprintf(`{"model":"alias","max_tokens":64,"messages":[{"role":"user","content":"hello"}],"stream":%t,"tools":%s}`, stream, tools)
	default:
		return fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":"hello"}],"max_tokens":64,"stream":%t,"tools":%s}`, stream, tools)
	}
}

// TestHostedToolHTTPCharges proves that a hosted tool used over native Responses
// HTTP, buffered or streamed, costs exactly what it costs over the WebSocket, and
// that the group ratio scales tokens only.
func TestHostedToolHTTPCharges(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, group := range []float64{1, 2} {
			for _, tc := range hostedToolCases(fmt.Sprintf("http%t%v_", stream, group)) {
				if tc.name == "mcp_costs_tokens_only" {
					continue // HTTP refuses explicit MCP definitions; see TestHostedToolHTTPRefusals.
				}
				t.Run(fmt.Sprintf("stream=%t/group=%v/%s", stream, group, tc.name), func(t *testing.T) {
					id := "resp_" + tc.name
					response := hostedCompleted(id, tc.output, tc.extra)
					run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Body: hostedHTTPBody("/v1/responses", tc.tools, stream),
						Group: group, Stream: stream, Response: response, Events: hostedStreamEvents(t, id, tc.output, response)})
					require.Nil(t, run.Err)
					require.EqualValues(t, 1, run.Calls)
					require.True(t, strings.HasSuffix(run.Path, "/v1/responses"), run.Path)
					var wire struct {
						Tools json.RawMessage `json:"tools"`
					}
					require.NoError(t, json.Unmarshal([]byte(run.Sent), &wire))
					require.JSONEq(t, tc.tools, string(wire.Tools), "the provider receives the tools as declared")
					require.Equal(t, int64(group)*hostedTokenCost+tc.cost, run.Charge)
					require.NotNil(t, run.Log)
					require.Equal(t, 1000, run.Log.PromptTokens)
					require.Equal(t, 100, run.Log.CompletionTokens)
				})
			}
		}
	}
}

// TestHostedToolConversionCharges proves that a Chat or Claude request served by a
// Responses upstream pays for the hosted work in that upstream's answer.
func TestHostedToolConversionCharges(t *testing.T) {
	search := `{"id":%q,"type":"web_search_call","status":"completed","action":{"type":%q}}`
	message := `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done"}]}`
	requests := map[string]string{"/v1/chat/completions": `[{"type":"web_search"}]`, "/v1/messages": `[{"type":"web_search","name":"web_search"}]`}
	for path, tools := range requests {
		for _, stream := range []bool{false, true} {
			prefix := fmt.Sprintf("conv%s%t_", strings.ReplaceAll(path, "/", "_"), stream)
			for name, tc := range map[string]struct {
				output, extra string
				cost          int64
			}{
				"counts_only_searches": {cost: 2 * 5000, output: fmt.Sprintf(search, "s1", "search") + "," + fmt.Sprintf(search, "s2", "open_page") + "," + fmt.Sprintf(search, "s3", "search")},
				"provider_count_wins":  {cost: 3 * 5000, output: fmt.Sprintf(search, "s1", "search"), extra: `,"tool_usage":{"web_search":{"num_requests":3}}`},
				"no_search":            {cost: 0},
				"container_and_files": {cost: 60000*16 + 1250, output: `{"id":"ci_1","type":"code_interpreter_call","status":"completed","container_id":"` + prefix + `c"},` +
					`{"id":"fs_1","type":"file_search_call","status":"completed"}`},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", path[len("/v1/"):], stream, name), func(t *testing.T) {
					output := message
					if tc.output != "" {
						output = tc.output + "," + message
					}
					id := "resp_" + name
					response := hostedCompleted(id, output, tc.extra)
					run := runHostedHTTP(t, hostedHTTPOptions{Path: path, Body: hostedHTTPBody(path, tools, stream), Balance: 5_000_000,
						Stream: stream, Response: response, Events: hostedStreamEvents(t, id, output, response)})
					require.Nil(t, run.Err)
					require.EqualValues(t, 1, run.Calls)
					require.True(t, strings.HasSuffix(run.Path, "/v1/responses"), run.Path)
					require.Contains(t, run.Sent, `"web_search"`)
					require.Equal(t, hostedTokenCost+tc.cost, run.Charge)
				})
			}
		}
	}
}

// TestHostedToolHTTPWithReceipt proves that one HTTP receipt combines hosted
// tools, both cache-write lifetimes, the long-context tier and the group ratio at
// the price the WebSocket charges for the same work.
func TestHostedToolHTTPWithReceipt(t *testing.T) {
	const search = `{"id":%q,"type":"web_search_call","status":"completed","action":{"type":"search"}}`
	output := fmt.Sprintf(search, "ws_1") + "," + fmt.Sprintf(search, "ws_2")
	response := `{"id":"resp_all","object":"response","status":"completed","service_tier":"default","output":[` + output +
		`],"usage":{"input_tokens":300000,"output_tokens":100,"total_tokens":300100,` +
		`"input_tokens_details":{"cached_tokens":100000,"cache_write_tokens":100000,"cache_write_tokens_details":{"ttl_30m_tokens":50000,"ttl_12h_tokens":50000}}}}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Model: receiptModel, Balance: receiptWSBalance, Group: 2,
				Body: hostedHTTPBody("/v1/responses", `[{"type":"web_search"}]`, stream), Stream: stream,
				Response: response, Events: hostedStreamEvents(t, "resp_all", output, response)})
			require.Nil(t, run.Err)
			tokens := int64(100_000*2 + 20_000 + 125_000 + 250_000 + 900)
			require.Equal(t, 2*tokens+2*5000, run.Charge)
		})
	}
}

// TestHostedToolHTTPRefusals proves that a tool the channel does not permit, or
// whose charge the gateway cannot determine, never reaches the provider and costs
// the caller nothing, whichever API declares it.
func TestHostedToolHTTPRefusals(t *testing.T) {
	const (
		notAllowed = "tool_not_allowed"
		unmetered  = "tool_billing_not_supported"
	)
	files := `[{"type":"file_search","vector_store_ids":["vs_1"]}]`
	for name, tc := range map[string]struct {
		options hostedHTTPOptions
		tools   string
		code    string
	}{
		"unknown_paid_type":         {tools: `[{"type":"future_paid_tool"}]`, code: unmetered},
		"unknown_beside_known":      {tools: `[{"type":"web_search"},{"type":"future_paid_tool"}]`, code: unmetered},
		"hosted_tool_search":        {tools: `[{"type":"tool_search"}]`, code: unmetered},
		"unpriced_container_size":   {tools: `[{"type":"code_interpreter","container":{"type":"auto","memory_limit":"128g"}}]`, code: unmetered},
		"not_in_whitelist":          {tools: files, code: notAllowed, options: hostedHTTPOptions{Tooling: &model.ChannelToolingConfig{Whitelist: []string{"web_search"}}}},
		"images_not_in_whitelist":   {tools: `[{"type":"image_generation"}]`, code: notAllowed, options: hostedHTTPOptions{Tooling: &model.ChannelToolingConfig{Whitelist: []string{"web_search"}}}},
		"azure_files_without_price": {tools: files, code: notAllowed, options: hostedHTTPOptions{Channel: channeltype.Azure, Model: "gpt-5"}},
		"azure_code_without_price": {tools: `[{"type":"code_interpreter","container":{"type":"auto"}}]`, code: notAllowed,
			options: hostedHTTPOptions{Channel: channeltype.Azure, Model: "gpt-5"}},
		"azure_unknown_type": {tools: `[{"type":"future_paid_tool"}]`, code: unmetered, options: hostedHTTPOptions{Channel: channeltype.Azure, Model: "gpt-5"}},
		"explicit_mcp":       {tools: `[{"type":"mcp","server_label":"docs","server_url":"https://mcp.example.com"}]`, code: "mcp_tool_registry_failed"},
		"chat_unknown_type": {tools: `[{"type":"future_paid_tool","function":{"name":"f","parameters":{}}}]`, code: unmetered,
			options: hostedHTTPOptions{Path: "/v1/chat/completions"}},
		"chat_not_in_whitelist": {tools: `[{"type":"file_search","function":{"name":"f","parameters":{}}}]`, code: notAllowed,
			options: hostedHTTPOptions{Path: "/v1/chat/completions", Tooling: &model.ChannelToolingConfig{Whitelist: []string{"web_search"}}}},
		"chat_search_not_in_whitelist": {tools: `[{"type":"web_search"}]`, code: notAllowed,
			options: hostedHTTPOptions{Path: "/v1/chat/completions", Tooling: &model.ChannelToolingConfig{Whitelist: []string{"file_search"}}}},
		"claude_search_not_in_whitelist": {tools: `[{"type":"web_search_20250305","name":"web_search"}]`, code: notAllowed,
			options: hostedHTTPOptions{Path: "/v1/messages", Tooling: &model.ChannelToolingConfig{Whitelist: []string{"file_search"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			options := tc.options
			if options.Path == "" {
				options.Path = "/v1/responses"
			}
			options.Body = hostedHTTPBody(options.Path, tc.tools, false)
			options.Response = hostedCompleted("resp_refused", "", "")
			run := runHostedHTTP(t, options)
			require.Zero(t, run.Calls, "the refused request must not reach the provider")
			require.NotNil(t, run.Err)
			require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
			require.Equal(t, tc.code, run.Err.Code)
			require.Zero(t, run.Charge)
			require.Nil(t, run.Log)
		})
	}
}

// TestHostedToolHTTPOperatorPrice proves that a hosted tool becomes available on a
// provider without a known tariff once the operator sets its price, and that this
// price is the one charged.
func TestHostedToolHTTPOperatorPrice(t *testing.T) {
	const output = `{"id":"fs_1","type":"file_search_call","status":"completed"},{"id":"fs_2","type":"file_search_call","status":"completed"}`
	tooling := &model.ChannelToolingConfig{Whitelist: []string{"file_search"}, Pricing: map[string]model.ToolPricingLocal{"file_search": {QuotaPerCall: 700}}}
	body := hostedHTTPBody("/v1/responses", `[{"type":"file_search","vector_store_ids":["vs_1"]}]`, false)
	costs := map[string]int64{}
	for name, answer := range map[string]string{"used": output, "unused": ""} {
		t.Run(name, func(t *testing.T) {
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Channel: channeltype.Azure, Model: "gpt-5", Body: body,
				Tooling: tooling, Response: hostedCompleted("resp_azure_"+name, answer, "")})
			require.Nil(t, run.Err)
			require.EqualValues(t, 1, run.Calls)
			costs[name] = run.Charge
		})
	}
	require.Positive(t, costs["unused"])
	require.EqualValues(t, 2*700, costs["used"]-costs["unused"])
}
