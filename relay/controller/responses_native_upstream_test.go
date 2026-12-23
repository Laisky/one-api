package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/state"
)

// refuseFunctionsInChat is a provider that, like OpenAI for its reasoning models, takes
// function tools on the Responses API only. Parameters: path and body are the request.
// Returns: the refusal, or "" for a request it accepts.
func refuseFunctionsInChat(path string, body []byte) string {
	if strings.HasSuffix(path, "/v1/chat/completions") && strings.Contains(string(body), `"type":"function"`) {
		return `{"error":{"message":"function tools conflict with the requested 'reasoning_effort' in Chat Completions; use /v1/responses","type":"invalid_request_error","param":"reasoning_effort","code":null}}`
	}
	return ""
}

// responsesReply returns the finished response object a client received. Parameters: t
// reports violations of the format, and body is the reply, a stream when stream is set.
func responsesReply(t *testing.T, stream bool, body string) map[string]json.RawMessage {
	t.Helper()
	if stream {
		return requireResponsesStreamConformance(t, body)
	}
	var response map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &response), body)
	return response
}

// TestResponsesLoopUsesTheResponsesUpstream proves the gateway tools of a Responses client
// reach a provider that has the Responses API over that API, like those of a Chat client.
// TestFallbackKeepsItsUpstreamFormat covers the providers without it.
func TestResponsesLoopUsesTheResponsesUpstream(t *testing.T) {
	const (
		name  = "gpt-6-luna"
		price = int64(700)
		call  = `{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"web_search","arguments":"{}"}`
	)
	for _, stream := range []bool{false, true} {
		for _, reasoning := range []string{"", `,"reasoning":{"effort":"high"}`} {
			t.Run(fmt.Sprintf("stream=%t%s", stream, strings.TrimPrefix(reasoning, ",")), func(t *testing.T) {
				ensureResponseFallbackFixtures(t)
				_, executed := heliumMCPRegisterNamedProbe(t, "web_search", nil)
				require.NoError(t, model.DB.Model(&model.MCPServer{}).Where("name = ?", "gemini4-claude-mcp").
					Update("tool_pricing", model.MCPToolPricingMap{"web_search": {QuotaPerCall: price}}).Error)
				body := strings.TrimSuffix(hostedHTTPBody("/v1/responses", `[{"type":"web_search"}]`, stream), "}") + reasoning + "}"
				run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Model: name, Body: body, Refuse: refuseFunctionsInChat,
					Price:  &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2},
					Rounds: []string{hostedCompleted("resp_1", call, ""), hostedCompleted("resp_2", streamedMessage, "")}})
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.True(t, strings.HasSuffix(run.Path, "/v1/responses"), run.Path)
				require.EqualValues(t, 2, run.Calls)
				require.EqualValues(t, 1, executed.Load())
				require.Contains(t, run.Last, `"type":"function_call_output"`)
				require.Equal(t, reasoning != "", strings.Contains(run.Sent, `"effort":"high"`))
				require.Equal(t, 2*(1000+2*100)+price, run.Charge)
				response := responsesReply(t, stream, run.Reply)
				require.JSONEq(t, `"completed"`, string(response["status"]))
				require.Contains(t, string(response["output"]), "One moment, please.")
			})
		}
	}
}

// TestStoredConversationUsesTheResponsesUpstream proves a conversation that the gateway
// stores is continued over the Responses API of a provider that has it, with the client's
// function tools, and that the client gets the answer in its own format.
func TestStoredConversationUsesTheResponsesUpstream(t *testing.T) {
	const tools = `[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{}}}]`
	owner := state.OwnerScope{UserID: fallbackUserID, TokenID: fallbackTokenID}
	run := func(t *testing.T, stream bool, response string, events []string) (hostedHTTPRun, []state.ItemEnvelope) {
		t.Helper()
		ensureResponseFallbackFixtures(t)
		store := enableStateForTest(t)
		id := seedSecurityConversation(t, store, owner)
		body := strings.TrimSuffix(hostedHTTPBody("/v1/responses", tools, stream), "}") + fmt.Sprintf(`,"conversation":%q}`, id)
		result := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/responses", Body: body, Stream: stream, Response: response, Events: events, Refuse: refuseFunctionsInChat})
		require.True(t, strings.HasSuffix(result.Path, "/v1/responses"), result.Path)
		require.NotContains(t, result.Sent, id)
		require.Contains(t, result.Sent, conversationPriorMarker)
		stored, err := store.GetConversation(context.Background(), owner, id)
		require.NoError(t, err)
		return result, stored.Items
	}
	raw := []string{streamedReasoning, streamedMessage, streamedWeatherCall}
	items := make([]streamedItem, 0, len(raw))
	for index, item := range raw {
		items = append(items, newStreamedItem(t, index, item))
	}
	completed := hostedCompleted("resp_1", strings.Join(raw, ","), "")
	created := `{"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`
	check := func(t *testing.T, stream, whole bool, result hostedHTTPRun, stored []state.ItemEnvelope) {
		t.Helper()
		require.Nil(t, result.Err, fmt.Sprint(result.Err))
		require.Equal(t, hostedTokenCost, result.Charge)
		response := responsesReply(t, stream, result.Reply)
		require.JSONEq(t, `"completed"`, string(response["status"]))
		var usage struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
		}
		require.NoError(t, json.Unmarshal(response["usage"], &usage))
		require.Equal(t, []int{1000, 100}, []int{usage.Input, usage.Output})
		output := string(response["output"])
		for want, times := range map[string]int{"One moment, please.": 1, `"get_weather"`: 1, `\"unit\":\"c\"`: 1,
			"Look up the weather.": 2 /* the gateway states reasoning as content and as summary */} {
			if whole || strings.HasPrefix(want, `"`) || strings.HasPrefix(want, `\`) {
				require.Equal(t, times, strings.Count(output, want), "%s in %s", want, output)
			}
		}
		require.Greater(t, len(stored), 2, "the turn joins the conversation")
	}
	t.Run("buffered", func(t *testing.T) {
		result, stored := run(t, false, completed, nil)
		check(t, false, true, result, stored)
	})
	for style, render := range streamedStyles {
		t.Run("streamed/"+style, func(t *testing.T) {
			events := append(append([]string{created}, render(t, items)...), fmt.Sprintf(`{"type":"response.completed","response":%s}`, completed))
			result, stored := run(t, true, "", events)
			// Text that alternates with reasoning becomes one item for each turn of it.
			check(t, true, style != "interleaved", result, stored)
		})
	}
	for name, tc := range map[string]struct{ last, message string }{
		"cut_off": {"", "ended before its answer did"},
		"failed":  {`{"type":"response.failed","response":{"id":"resp_1","object":"response","status":"failed","error":{"code":"server_error","message":"the model gave up"},"output":[],"usage":{"input_tokens":1000,"output_tokens":100,"total_tokens":1100}}}`, "the model gave up"},
		"error":   {`{"type":"error","code":"server_error","message":"the model gave up","param":null}`, "the model gave up"},
	} {
		t.Run("streamed/"+name, func(t *testing.T) {
			events := append([]string{created}, streamedStyles["as_documented"](t, items[:2])...)
			if tc.last != "" {
				events = append(events, tc.last)
			}
			result, _ := run(t, true, "", events)
			require.NotNil(t, result.Err)
			require.Equal(t, http.StatusBadGateway, result.Err.StatusCode)
			require.Contains(t, result.Err.Message, tc.message)
			require.Contains(t, result.Reply, "One moment, please.")
			require.Contains(t, result.Reply, `"type":"response.failed"`)
			require.NotContains(t, result.Reply, `"type":"response.completed"`)
			require.NotNil(t, result.Log, "the answer that arrived is paid")
			require.Positive(t, result.Charge)
			if name == "failed" {
				require.Equal(t, hostedTokenCost, result.Charge)
			}
		})
	}
}
