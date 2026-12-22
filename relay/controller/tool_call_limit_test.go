package controller

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/channeltype"
)

// limitedBody adds max_tool_calls to a request body. Parameters: body is a JSON
// object, key the spelling of the field and limit its raw value. Returns: the body.
func limitedBody(body, key, limit string) string {
	return fmt.Sprintf(`{%q:%s,%s`, key, limit, strings.TrimPrefix(body, "{"))
}

// TestToolCallLimitReachesResponsesProvider proves that a caller's max_tool_calls
// reaches a Responses upstream unchanged over every API that can state it, so the
// provider stops after the searches the caller agreed to pay for, and that a
// request without a limit does not get one.
func TestToolCallLimitReachesResponsesProvider(t *testing.T) {
	const tools = `[{"type":"web_search"},{"type":"file_search","vector_store_ids":["vs_1"]}]`
	for name, tc := range map[string]struct {
		path, key, limit string
		stream           bool
		want             *int
	}{
		"responses":              {path: "/v1/responses", key: "max_tool_calls", limit: "2", want: new(2)},
		"responses_stream":       {path: "/v1/responses", key: "max_tool_calls", limit: "2", stream: true, want: new(2)},
		"responses_zero":         {path: "/v1/responses", key: "max_tool_calls", limit: "0", want: new(0)},
		"responses_null":         {path: "/v1/responses", key: "max_tool_calls", limit: "null"},
		"responses_without":      {path: "/v1/responses", key: "user", limit: `"u"`},
		"chat":                   {path: "/v1/chat/completions", key: "max_tool_calls", limit: "2", want: new(2)},
		"chat_stream":            {path: "/v1/chat/completions", key: "max_tool_calls", limit: "2", stream: true, want: new(2)},
		"chat_without":           {path: "/v1/chat/completions", key: "user", limit: `"u"`},
		"responses_in_own_field": {path: "/v1/responses", key: "metadata", limit: `{"max_tool_calls":"9"}`},
	} {
		t.Run(name, func(t *testing.T) {
			id := "resp_limit_" + name
			output, response := searchAnswer(id, 2)
			declared := tools
			if tc.path == "/v1/chat/completions" {
				declared = `[{"type":"web_search"}]`
			}
			run := runHostedHTTP(t, hostedHTTPOptions{Path: tc.path, Body: limitedBody(hostedHTTPBody(tc.path, declared, tc.stream), tc.key, tc.limit),
				Stream: tc.stream, Response: response, Events: hostedStreamEvents(t, id, output, response)})
			require.Nil(t, run.Err)
			require.EqualValues(t, 1, run.Calls)
			require.True(t, strings.HasSuffix(run.Path, "/v1/responses"), run.Path)
			require.Equal(t, tc.want, readConvertedWire(t, run.Sent).MaxToolCalls, run.Sent)
			require.Equal(t, hostedTokenCost+2*5000, run.Charge)
		})
	}
	t.Run("websocket", func(t *testing.T) {
		_, response := searchAnswer("resp_limit_ws", 2)
		run := runHostedWS(t, hostedWSOptions{}, []string{hostedCreate("gpt-4o-mini", tools, `,"max_tool_calls":2`)},
			[][]string{{`{"type":"response.completed","response":` + response + `}`}})
		require.Nil(t, run.Err)
		require.Len(t, run.Frames, 1)
		require.Equal(t, new(2), readConvertedWire(t, run.Frames[0]).MaxToolCalls)
		require.Equal(t, hostedTokenCost+2*5000, run.Charge)
	})
	for name, invalid := range map[string][2]string{
		"negative": {"max_tool_calls", "-1"}, "text": {"max_tool_calls", `"2"`}, "fraction": {"max_tool_calls", "1.5"}, "other_case": {"Max_Tool_Calls", "2"},
	} {
		t.Run("invalid_"+name, func(t *testing.T) {
			_, response := searchAnswer("resp_limit_invalid", 2)
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Response: response,
				Body: limitedBody(hostedHTTPBody("/v1/responses", tools, false), invalid[0], invalid[1])})
			require.Zero(t, run.Calls, "an invalid limit must not be dropped or guessed")
			require.NotNil(t, run.Err)
			require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
			require.Contains(t, run.Err.Message, "max_tool_calls")
			require.Zero(t, run.Charge)
		})
	}
}

// TestToolCallLimitOnClaudeFallback proves that max_tool_calls bounds the web
// search of a Responses request served by a Claude channel: it becomes max_uses,
// the hold covers no more searches than allowed, and zero offers no search.
func TestToolCallLimitOnClaudeFallback(t *testing.T) {
	for name, tc := range map[string]struct {
		limit string
		// uses is the max_uses Claude receives; 0 means no search tool.
		uses, searches int64
	}{
		"below_default": {limit: "2", uses: 2, searches: 2},
		"above_default": {limit: "50", uses: anthropic.ConvertedWebSearchMaxUses, searches: 2},
		"zero":          {limit: "0"},
	} {
		t.Run(name, func(t *testing.T) {
			response := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7}}`
			if tc.searches > 0 {
				response = fmt.Sprintf(claudeToolPolicyNativeJSON, fmt.Sprintf(`,"server_tool_use":{"web_search_requests":%d}`, tc.searches))
			}
			result := runResponsesWebSearchCase(t, responsesWebSearchCase{
				channel: channeltype.Anthropic, actual: "claude-opus-4-6", payload: limitedBody(codexWebSearchPayload(false), "max_tool_calls", tc.limit),
				contentType: "application/json", response: response, tooling: claudeToolPolicyAllowSearch(),
			})
			require.Nil(t, result.apiErr, fmt.Sprint(result.apiErr))
			require.NotContains(t, result.body, "max_tool_calls")
			if tc.uses == 0 {
				require.NotContains(t, result.body, "tools")
			} else {
				tools := result.body["tools"].([]any)
				require.Len(t, tools, 1)
				require.EqualValues(t, tc.uses, tools[0].(map[string]any)["max_uses"])
			}
			// 572 is the token part of the hold: 500 by default, 64 output and 8 prompt tokens.
			require.Equal(t, int64(572)+tc.uses*claudeToolPolicyPerSearch, result.heldDuringIO)
			charge := int64(18) + tc.searches*claudeToolPolicyPerSearch
			require.Equal(t, responsesWebSearchBalance-charge, reloadUserQuota(t))
			var token model.Token
			require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
			require.Equal(t, responsesWebSearchBalance-charge, token.RemainQuota)
		})
	}
}

// TestToolCallLimitOfGatewayTools proves that the gateway does not run, or charge
// for, more calls of an MCP tool than the caller allowed, and that the model still
// gets an answer to each call it made.
func TestToolCallLimitOfGatewayTools(t *testing.T) {
	const price = int64(700)
	calls := func(tool string, first, count int) (chat, responses string) {
		var chatCalls, items []string
		for i := range count {
			id := fmt.Sprintf("call_%d", first+i)
			chatCalls = append(chatCalls, fmt.Sprintf(`{"id":%q,"type":"function","function":{"name":%q,"arguments":"{}"}}`, id, tool))
			items = append(items, fmt.Sprintf(`{"id":"fc_%s","type":"function_call","status":"completed","call_id":%q,"name":%q,"arguments":"{}"}`, id, id, tool))
		}
		return `{"id":"chat_1","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[` + strings.Join(chatCalls, ",") + `]}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`,
			hostedCompleted("resp_calls", strings.Join(items, ","), "")
	}
	const chatDone = `{"id":"chat_2","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"done"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`
	_, responsesDone := searchAnswer("resp_done", 0)

	for name, tc := range map[string]struct {
		path, served, tools, limit string
		executed                   int64
	}{
		"responses":           {path: "/v1/responses", tools: `[{"type":"web_search"}]`, limit: "2", executed: 2},
		"responses_zero":      {path: "/v1/responses", tools: `[{"type":"web_search"}]`, limit: "0"},
		"responses_unlimited": {path: "/v1/responses", tools: `[{"type":"web_search"}]`, limit: "null", executed: 4},
		"chat":                {path: "/v1/chat/completions", tools: `[{"type":"web_search"}]`, limit: "3", executed: 3},
		"claude_max_uses":     {path: "/v1/messages", served: "web_search_20250305", tools: `[{"type":"web_search_20250305","name":"web_search","max_uses":1}]`, executed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ensureResponseFallbackFixtures(t)
			served := cmp.Or(tc.served, "web_search")
			_, executed := heliumMCPRegisterNamedProbe(t, served, nil)
			require.NoError(t, model.DB.Model(&model.MCPServer{}).Where("name = ?", "gemini4-claude-mcp").
				Update("tool_pricing", model.MCPToolPricingMap{served: {QuotaPerCall: price}}).Error)
			chatFirst, responsesFirst := calls(served, 0, 3)
			chatSecond, responsesSecond := calls(served, 3, 1)
			rounds := []string{responsesFirst, responsesSecond, responsesDone}
			if tc.path == "/v1/responses" {
				rounds = []string{chatFirst, chatSecond, chatDone} // the MCP loop speaks Chat to the provider
			}
			body := hostedHTTPBody(tc.path, tc.tools, false)
			if tc.limit != "" {
				body = limitedBody(body, "max_tool_calls", tc.limit)
			}
			run := runHostedHTTP(t, hostedHTTPOptions{Path: tc.path, Body: body, Rounds: rounds})
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.EqualValues(t, 3, run.Calls)
			require.EqualValues(t, tc.executed, executed.Load(), "calls the gateway ran")
			require.Equal(t, 3*hostedTokenCost+tc.executed*price, run.Charge)
			for i := range 4 {
				require.Contains(t, run.Last, fmt.Sprintf(`"call_%d"`, i), "each call needs a result")
			}
			require.Equal(t, 4-tc.executed, int64(strings.Count(run.Last, toolCallLimitReached)), run.Last)
			require.True(t, json.Valid([]byte(run.Last)))
		})
	}
}
