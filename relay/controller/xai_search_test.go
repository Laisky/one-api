package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	// xaiPostTool searches posts with settings that only xAI knows.
	xaiPostTool = `{"type":"x_search","allowed_x_handles":["example"],"from_date":"2026-01-01"}`
	// xaiPostCall is an xAI search of posts, which it lists as the call of a custom tool.
	xaiPostCall = `{"id":%q,"type":"custom_tool_call","call_id":%q,"name":"x_keyword_search","input":"{\"query\":\"news\"}","status":"completed"}`
	// xaiSearchCall is a web search or another action in a page.
	xaiSearchCall = `{"id":%q,"type":"web_search_call","status":"completed","action":{"type":%q}}`
	xaiMessage    = `{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Done.","annotations":[]}]}`
)

// xaiSearchOptions describes a request to an xAI channel whose tokens cost one quota each.
// Parameters: t owns the fixture, path is the caller's API, tools its raw tools array,
// output the provider's items without the final message, counters the raw
// server_side_tool_usage_details, empty for none, and stream asks for a stream. Returns:
// the options.
func xaiSearchOptions(t *testing.T, path, tools, output, counters string, stream bool) hostedHTTPOptions {
	t.Helper()
	if output != "" {
		output += ","
	}
	output += xaiMessage
	if counters != "" {
		counters = `,"server_side_tool_usage_details":` + counters
	}
	response := fmt.Sprintf(`{"id":"resp_x","object":"response","created_at":1,"completed_at":2,"status":"completed","model":"grok-4.3","output":[%s],"usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100%s}}`, output, counters)
	return hostedHTTPOptions{Path: path, Channel: channeltype.XAI, Model: "grok-4.3", Body: hostedHTTPBody(path, tools, stream),
		Price: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1}, Stream: stream,
		Response: response, Events: hostedStreamEvents(t, "resp_x", output, response)}
}

// TestXAIServerToolsCostWhatIsCounted proves that xAI's own counters decide what its
// server-side tools cost, that a search of posts is charged by the posts and profiles it
// returned, and that a search without counters is charged as an estimate.
func TestXAIServerToolsCostWhatIsCounted(t *testing.T) {
	posts := fmt.Sprintf(xaiPostCall, "ctc_1", "call_1") + "," + fmt.Sprintf(xaiPostCall, "ctc_2", "call_2")
	for name, tc := range map[string]struct {
		tools, output, counters string
		charge                  int64
		estimate                string
	}{
		"web": {tools: `[{"type":"web_search"}]`, output: fmt.Sprintf(xaiSearchCall, "ws_1", "search") + "," + fmt.Sprintf(xaiSearchCall, "ws_2", "open_page"),
			counters: `{"web_search_calls":2}`, charge: 2 * 2500},
		"posts_and_profiles": {tools: `[` + xaiPostTool + `]`, output: posts, counters: `{"x_search_calls":2,"x_posts_fetched":3,"x_users_fetched":2}`, charge: 3*2500 + 2*5000},
		"nothing_found":      {tools: `[` + xaiPostTool + `]`, output: posts, counters: `{"x_search_calls":2,"x_posts_fetched":0,"x_users_fetched":0}`},
		"not_counted":        {tools: `[` + xaiPostTool + `]`, output: posts, charge: 2 * 10 * 2500, estimate: "x_search: tool_uses_not_reported"},
		"code":               {tools: `[{"type":"code_interpreter"}]`, output: `{"id":"ci_1","type":"code_interpreter_call","status":"completed"}`, counters: `{"code_interpreter_calls":1}`, charge: 2500},
		"own_custom_tool":    {tools: `[{"type":"custom","name":"x_lookup"}]`, output: strings.ReplaceAll(posts, "x_keyword_search", "x_lookup")},
		"attached_document":  {tools: `[]`, counters: `{"document_search_calls":2}`, charge: 2 * 2500},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				run := runHostedHTTP(t, xaiSearchOptions(t, "/v1/responses", tc.tools, tc.output, tc.counters, stream))
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				if tc.tools != `[]` {
					require.JSONEq(t, tc.tools, sentTools(t, run.Sent))
				}
				require.Equal(t, chatToolTokens+tc.charge, run.Charge)
				var estimates []string
				if tc.estimate != "" {
					estimates = []string{tc.estimate}
				}
				require.Equal(t, estimates, chatToolEstimates(t, run))
			})
		}
	}

	t.Run("other_provider", func(t *testing.T) {
		run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Body: hostedHTTPBody("/v1/responses", `[`+xaiPostTool+`]`, false)})
		require.NotNil(t, run.Err)
		require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
		require.Zero(t, run.Calls)
	})
}

// TestXAISearchFromOtherFormats proves that a search asked for through Chat Completions or
// Claude Messages reaches xAI's Responses API, the only one that runs it, that the caller
// gets an answer without the provider's own calls, and that the searches are charged.
func TestXAISearchFromOtherFormats(t *testing.T) {
	const lookup = `{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}`
	searched := fmt.Sprintf(xaiSearchCall, "ws_1", "search")
	for name, tc := range map[string]struct {
		path, tools, fields, output, counters string
		sent                                  string
		charge                                int64
		calls                                 string
	}{
		"chat_tool":    {path: "/v1/chat/completions", tools: `[{"type":"web_search"}]`, output: searched, counters: `{"web_search_calls":1}`, sent: `[{"type":"web_search"}]`, charge: 2500},
		"chat_options": {path: "/v1/chat/completions", tools: `[]`, fields: `,"web_search_options":{}`, output: searched, counters: `{"web_search_calls":1}`, sent: `[{"type":"web_search"}]`, charge: 2500},
		"chat_posts": {path: "/v1/chat/completions", tools: `[` + xaiPostTool + `]`, output: fmt.Sprintf(xaiPostCall, "ctc_1", "call_1"),
			counters: `{"x_search_calls":1,"x_posts_fetched":4}`, sent: `[` + xaiPostTool + `]`, charge: 4 * 2500},
		"chat_with_function": {path: "/v1/chat/completions", tools: `[` + xaiPostTool + `,` + lookup + `]`,
			output:   fmt.Sprintf(xaiPostCall, "ctc_1", "call_1") + `,{"id":"fc_1","type":"function_call","call_id":"call_2","name":"lookup","arguments":"{}","status":"completed"}`,
			counters: `{"x_search_calls":1,"x_posts_fetched":1}`, charge: 2500, calls: "lookup"},
		"claude": {path: "/v1/messages", tools: `[{"type":"web_search_20250305","name":"web_search","max_uses":3,"allowed_domains":["example.com"]}]`, output: searched,
			counters: `{"web_search_calls":1}`, sent: `[{"type":"web_search","filters":{"allowed_domains":["example.com"]}}]`, charge: 2500},
		"claude_forced": {path: "/v1/messages", tools: `[{"type":"web_search_20250305","name":"web_search","blocked_domains":["example.com"]}]`,
			fields: `,"tool_choice":{"type":"tool","name":"web_search"},"metadata":{"user_id":"u"}`, output: searched,
			counters: `{"web_search_calls":1}`, sent: `[{"type":"web_search","filters":{"excluded_domains":["example.com"]}}]`, charge: 2500},
		"chat_settings": {path: "/v1/chat/completions", tools: `[]`, output: searched, counters: `{"web_search_calls":1}`, charge: 2500,
			fields: `,"metadata":{"a":"b"},"web_search_options":{"search_context_size":"low","user_location":{"type":"approximate","approximate":{"country":"US"}}}`,
			sent:   `[{"type":"web_search","user_location":{"type":"approximate","country":"US"}}]`},
		"chat_own_settings": {path: "/v1/chat/completions", tools: `[{"type":"web_search","search_context_size":"high","enable_image_understanding":true,"filters":{"excluded_domains":["example.com"]}}]`,
			output: searched, counters: `{"web_search_calls":1}`, charge: 2500, sent: `[{"type":"web_search","enable_image_understanding":true,"filters":{"excluded_domains":["example.com"]}}]`},
		"chat_code": {path: "/v1/chat/completions", tools: `[{"type":"code_interpreter"}]`, output: `{"id":"ci_1","type":"code_interpreter_call","status":"completed"}`,
			counters: `{"code_interpreter_calls":1}`, sent: `[{"type":"code_interpreter"}]`, charge: 2500},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				options := xaiSearchOptions(t, tc.path, tc.tools, tc.output, tc.counters, stream)
				options.Body = strings.TrimSuffix(options.Body, "}") + tc.fields + "}"
				run := runHostedHTTP(t, options)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.True(t, strings.HasSuffix(run.Path, "/v1/responses"), run.Path)
				if tc.sent != "" {
					require.JSONEq(t, tc.sent, sentTools(t, run.Sent))
				}
				require.Contains(t, run.Reply, "Done.")
				require.NotContains(t, run.Reply, "x_keyword_search", "the provider runs this call itself")
				if tc.calls != "" {
					require.Contains(t, run.Reply, `"name":"`+tc.calls+`"`)
					require.Contains(t, run.Reply, `"finish_reason":"tool_calls"`)
				} else if tc.path == "/v1/chat/completions" {
					require.Contains(t, run.Reply, `"finish_reason":"stop"`)
				}
				require.Equal(t, chatToolTokens+tc.charge, run.Charge)
				require.Empty(t, chatToolEstimates(t, run))
			})
		}
	}

	t.Run("controls", func(t *testing.T) {
		var sent map[string]json.RawMessage
		options := xaiSearchOptions(t, "/v1/messages", `[{"type":"web_search_20250305","name":"web_search","max_uses":3},{"name":"lookup","input_schema":{"type":"object"}}]`, searched, `{"web_search_calls":1}`, false)
		options.Body = strings.TrimSuffix(options.Body, "}") + `,"tool_choice":{"type":"tool","name":"web_search"},"metadata":{"user_id":"u"}}`
		run := runHostedHTTP(t, options)
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.NoError(t, json.Unmarshal([]byte(run.Sent), &sent))
		require.JSONEq(t, `"auto"`, string(sent["tool_choice"]), "xAI knows no choice of one of its own tools")
		require.JSONEq(t, `3`, string(sent["max_turns"]))
		require.NotContains(t, sent, "max_tool_calls")
		require.NotContains(t, sent, "metadata")
		require.NotContains(t, sent, "messages")

		options = xaiSearchOptions(t, "/v1/chat/completions", `[{"type":"web_search"}]`, searched, `{"web_search_calls":1}`, false)
		options.Body = strings.TrimSuffix(options.Body, "}") + `,"reasoning_effort":"HIGH","presence_penalty":1,"metadata":{"k":"v"},"tool_choice":{"type":"web_search"}}`
		run = runHostedHTTP(t, options)
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		clear(sent)
		require.NoError(t, json.Unmarshal([]byte(run.Sent), &sent))
		require.JSONEq(t, `{"effort":"high"}`, string(sent["reasoning"]))
		require.NotContains(t, sent, "presence_penalty")
		require.NotContains(t, sent, "metadata", "xAI refuses it")
		require.JSONEq(t, `"required"`, string(sent["tool_choice"]), "the search is the only tool")
	})

	t.Run("own_custom_tool", func(t *testing.T) {
		const own = `{"type":"custom","custom":{"name":"x_lookup"}}`
		output := fmt.Sprintf(xaiPostCall, "ctc_1", "call_1") + "," + strings.ReplaceAll(fmt.Sprintf(xaiPostCall, "ctc_2", "call_2"), "x_keyword_search", "x_lookup")
		for _, stream := range []bool{false, true} {
			run := runHostedHTTP(t, xaiSearchOptions(t, "/v1/chat/completions", `[`+xaiPostTool+`,`+own+`]`, output, `{"x_search_calls":1,"x_posts_fetched":1}`, stream))
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.Contains(t, run.Reply, `"name":"x_lookup"`)
			require.NotContains(t, run.Reply, "x_keyword_search")
			require.Contains(t, run.Reply, `"finish_reason":"tool_calls"`)
		}
	})

	t.Run("search_cut_by_a_limit", func(t *testing.T) {
		output := `{"id":"fc_1","type":"function_call","call_id":"call_2","name":"lookup","arguments":"{}","status":"completed"},` +
			strings.Replace(fmt.Sprintf(xaiPostCall, "ctc_1", "call_1"), `"status":"completed"`, `"status":"incomplete"`, 1)
		for _, stream := range []bool{false, true} {
			options := xaiSearchOptions(t, "/v1/chat/completions", `[`+xaiPostTool+`,`+lookup+`]`, output, `{"x_search_calls":1,"x_posts_fetched":1}`, stream)
			ended := strings.Replace(options.Response, `"status":"completed"`, `"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"}`, 1)
			last := len(options.Events) - 1
			options.Events[last] = strings.Replace(strings.Replace(options.Events[last], options.Response, ended, 1), `"response.completed"`, `"response.incomplete"`, 1)
			options.Response = ended
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.Contains(t, run.Reply, `"finish_reason":"tool_calls"`, "the caller's own call is complete")
			require.Equal(t, chatToolTokens+2500, run.Charge)
		}
	})

	t.Run("operator_price_of_posts", func(t *testing.T) {
		options := xaiSearchOptions(t, "/v1/chat/completions", `[`+xaiPostTool+`]`, fmt.Sprintf(xaiPostCall, "ctc_1", "call_1"), `{"x_search_calls":1,"x_posts_fetched":2,"x_users_fetched":1}`, false)
		options.Tooling = chatToolPrices(map[string]int64{"x_search": 100})
		run := runHostedHTTP(t, options)
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.Equal(t, chatToolTokens+2*100+200, run.Charge, "a profile costs twice as much as a post")
	})

	t.Run("plain_requests_stay_on_chat", func(t *testing.T) {
		for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
			options := xaiSearchOptions(t, path, `[]`, "", "", false)
			options.Response, _ = chatToolAnswer("", "")
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.True(t, strings.HasSuffix(run.Path, "/v1/chat/completions"), run.Path)
			require.True(t, json.Valid([]byte(run.Sent)))
		}
	})
}

// TestXAISearchInGatewayToolLoop proves that a request with a gateway tool and one of
// xAI's own keeps both, uses xAI's Responses API in every turn and pays for the search
// of each turn, while a search that the gateway itself runs stays on Chat Completions.
func TestXAISearchInGatewayToolLoop(t *testing.T) {
	const (
		price    = int64(700)
		answer   = `{"id":"resp_%d","object":"response","created_at":1,"completed_at":2,"status":"completed","model":"grok-4.3","output":[%s],"usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100,"server_side_tool_usage_details":%s}}`
		call     = `{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":%q,"arguments":"{}"}`
		chatCall = `{"id":"c1","object":"chat.completion","created":1,"model":"grok-4.3","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"web_search","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`
	)
	searched := fmt.Sprintf(xaiPostCall, "ctc_1", "call_x")
	chatDone, _ := chatToolAnswer("", "")
	for name, tc := range map[string]struct {
		path, served, tools string
		rounds              []string
		api                 string
		searches            int64
	}{
		"chat": {path: "/v1/chat/completions", served: "docs_lookup", tools: `[{"type":"docs_lookup"},` + xaiPostTool + `]`, api: "/v1/responses", searches: 3,
			rounds: []string{fmt.Sprintf(answer, 1, searched+","+fmt.Sprintf(call, "docs_lookup"), `{"x_search_calls":1,"x_posts_fetched":2}`),
				fmt.Sprintf(answer, 2, xaiMessage, `{"x_search_calls":1,"x_posts_fetched":1}`)}},
		"claude": {path: "/v1/messages", served: "web_fetch_20250910", api: "/v1/responses", searches: 2,
			tools: `[{"type":"web_fetch_20250910","name":"web_fetch"},{"type":"web_search_20250305","name":"web_search"}]`,
			rounds: []string{fmt.Sprintf(answer, 1, fmt.Sprintf(xaiSearchCall, "ws_1", "search")+","+fmt.Sprintf(call, "web_fetch_20250910"), `{"web_search_calls":1}`),
				fmt.Sprintf(answer, 2, xaiMessage, `{"web_search_calls":1}`)}},
		"search_of_the_gateway": {path: "/v1/chat/completions", served: "web_search", tools: `[{"type":"web_search"}]`, api: "/v1/chat/completions", rounds: []string{chatCall, chatDone}},
		"claude_search_of_the_gateway": {path: "/v1/messages", served: "web_search_20250305", tools: `[{"type":"web_search_20250305","name":"web_search"}]`, api: "/v1/chat/completions",
			rounds: []string{strings.Replace(chatCall, "web_search", "web_search_20250305", 1), chatDone}},
	} {
		t.Run(name, func(t *testing.T) {
			ensureResponseFallbackFixtures(t)
			_, executed := heliumMCPRegisterNamedProbe(t, tc.served, nil)
			require.NoError(t, model.DB.Model(&model.MCPServer{}).Where("name = ?", "gemini4-claude-mcp").
				Update("tool_pricing", model.MCPToolPricingMap{tc.served: {QuotaPerCall: price}}).Error)
			options := xaiSearchOptions(t, tc.path, tc.tools, "", "", false)
			options.Rounds = tc.rounds
			options.Tooling = &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_fetch": {QuotaPerCall: 1}}}
			run := runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.True(t, strings.HasSuffix(run.Path, tc.api), run.Path)
			require.EqualValues(t, 2, run.Calls)
			require.EqualValues(t, 1, executed.Load())
			require.NotContains(t, run.Reply, "x_keyword_search")
			require.Equal(t, 2*chatToolTokens+price+tc.searches*2500, run.Charge)
		})
	}
}
