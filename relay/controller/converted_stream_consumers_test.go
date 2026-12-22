package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/common/claudeconformance"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestStreamedClaudeAnswerMatchesBuffered proves that a Claude Messages client gets
// the same text, refusal and tool calls from a Responses upstream whether it streams
// or not, no matter which events carry them, and pays the same.
func TestStreamedClaudeAnswerMatchesBuffered(t *testing.T) {
	const tools = `[{"name":"get_weather","input_schema":{"type":"object","properties":{}}},{"name":"get_time","input_schema":{"type":"object","properties":{}}}]`
	for name, tc := range map[string]struct {
		items []string
		cut   bool
		stop  string
		text  string // checked when it is set
	}{
		"one_function":       {items: []string{streamedWeatherCall}, stop: "tool_use"},
		"parallel_functions": {items: []string{streamedWeatherCall, streamedTimeCall}, stop: "tool_use"},
		"reasoning_first":    {items: []string{streamedReasoning, streamedWeatherCall}, stop: "tool_use"},
		"message_first":      {items: []string{streamedMessage, streamedTimeCall}, stop: "tool_use"},
		"no_arguments":       {items: []string{streamedPingCall, streamedBareCall}, stop: "tool_use"},
		"cut_message":        {items: []string{streamedCutMessage}, cut: true, stop: "max_tokens"},
		"refusal":            {items: []string{streamedRefusal}, stop: "refusal", text: "I cannot help with that."},
		"refusal_after_text": {items: []string{streamedReasoning, streamedTextRefusal}, stop: "refusal", text: "Well, no: I cannot help."},
		"refusal_and_call":   {items: []string{streamedRefusal, streamedWeatherCall}, stop: "tool_use", text: "I cannot help with that."},
		"cut_refusal":        {items: []string{streamedCutRefusal}, cut: true, stop: "max_tokens", text: "I cannot"},
		"mcp_result":         {items: []string{streamedMessage, streamedMCPTools, streamedMCPCall}, stop: "end_turn", text: "One moment, please.\nMCP Server 'docs' tools imported: 1 tools available\nMCP Tool 'search' result: Three results."},
		"mcp_failure":        {items: []string{streamedMessage, streamedMCPFailure, streamedMCPApproval}, stop: "end_turn", text: "One moment, please.\nMCP Tool 'read' error: no such page\nMCP Approval Required: Server 'docs' requests approval to call 'drop'"},
	} {
		items := make([]streamedItem, 0, len(tc.items))
		wantCalls := map[string]string{}
		for index, raw := range tc.items {
			item := newStreamedItem(t, index, raw)
			items = append(items, item)
			if item.raw["type"] == "function_call" {
				arguments := item.raw["arguments"].(string)
				if arguments == "" {
					arguments = "{}"
				}
				wantCalls[item.raw["name"].(string)] = arguments
			}
		}
		response, terminal := hostedCompleted("resp_claude", strings.Join(tc.items, ","), ""), "response.completed"
		if tc.cut {
			response = strings.Replace(hostedCompleted("resp_claude", strings.Join(tc.items, ","), `,"incomplete_details":{"reason":"max_output_tokens"}`), `"status":"completed"`, `"status":"incomplete"`, 1)
			terminal = "response.incomplete"
		}
		check := func(t *testing.T, run hostedHTTPRun, report claudeconformance.Report) {
			t.Helper()
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.True(t, strings.HasSuffix(run.Path, "/v1/responses"), run.Path)
			require.Empty(t, report.Violations, run.Reply)
			require.Equal(t, hostedTokenCost, run.Charge)
			require.Equal(t, tc.stop, report.Message.StopReason, run.Reply)
			uses := report.Message.ToolUses()
			require.Len(t, uses, len(wantCalls), run.Reply)
			for _, use := range uses {
				require.JSONEq(t, wantCalls[use.Name], string(use.Input), run.Reply)
			}
		}
		var text string
		t.Run(name+"/buffered", func(t *testing.T) {
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/messages", Body: hostedHTTPBody("/v1/messages", tools, false), Response: response})
			report := claudeconformance.ValidateMessage([]byte(run.Reply))
			check(t, run, report)
			text = report.Message.Text()
			if tc.text != "" {
				require.Equal(t, tc.text, text)
			}
		})
		for style, render := range streamedStyles {
			t.Run(name+"/"+style, func(t *testing.T) {
				events := append([]string{`{"type":"response.created","response":{"id":"resp_claude","object":"response","status":"in_progress","output":[]}}`}, render(t, items)...)
				events = append(events, fmt.Sprintf(`{"type":%q,"response":%s}`, terminal, response))
				run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/messages", Body: hostedHTTPBody("/v1/messages", tools, true), Stream: true, Events: events})
				report := claudeconformance.ValidateStream([]byte(run.Reply))
				check(t, run, report)
				require.Equal(t, text, report.Message.Text())
			})
		}
	}
}

// TestGatewayToolLoopWithCustomTools proves that a turn which also calls the
// client's custom tool goes back to the client without the gateway running its own
// tool, that a cut-off turn runs nothing, and that a turn with gateway calls alone
// still does. The provider's tokens are paid in each case.
func TestGatewayToolLoopWithCustomTools(t *testing.T) {
	const (
		price   = int64(700)
		tools   = `[{"type":"web_search"},{"type":"custom","custom":{"name":"apply_patch"}}]`
		gateway = `{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"web_search","arguments":"{}"}`
	)
	for name, tc := range map[string]struct {
		items    []string
		cut      bool
		executed int64
		finish   string
	}{
		"gateway_only":  {items: []string{gateway}, executed: 1, finish: "stop"},
		"mixed":         {items: []string{gateway, streamedPatchCall}, finish: "tool_calls"},
		"custom_only":   {items: []string{streamedPatchCall}, finish: "tool_calls"},
		"cut_off_turn":  {items: []string{gateway, streamedCutCall}, cut: true, finish: "length"},
		"cut_and_mixed": {items: []string{gateway, streamedPatchCall, streamedCutCall}, cut: true, finish: "length"},
	} {
		t.Run(name, func(t *testing.T) {
			ensureResponseFallbackFixtures(t)
			_, executed := heliumMCPRegisterNamedProbe(t, "web_search", nil)
			require.NoError(t, model.DB.Model(&model.MCPServer{}).Where("name = ?", "gemini4-claude-mcp").
				Update("tool_pricing", model.MCPToolPricingMap{"web_search": {QuotaPerCall: price}}).Error)
			first := hostedCompleted("resp_first", strings.Join(tc.items, ","), "")
			if tc.cut {
				first = strings.Replace(hostedCompleted("resp_first", strings.Join(tc.items, ","), `,"incomplete_details":{"reason":"max_output_tokens"}`), `"status":"completed"`, `"status":"incomplete"`, 1)
			}
			run := runHostedHTTP(t, hostedHTTPOptions{Path: "/v1/chat/completions", Channel: channeltype.OpenAI, Body: hostedHTTPBody("/v1/chat/completions", tools, false),
				Rounds: []string{first, hostedCompleted("resp_second", streamedMessage, "")}})
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.EqualValues(t, tc.executed, executed.Load(), "calls the gateway ran")
			require.EqualValues(t, 1+tc.executed, run.Calls)
			require.Equal(t, (1+tc.executed)*hostedTokenCost+tc.executed*price, run.Charge)
			var wire struct {
				Tools []json.RawMessage `json:"tools"`
			}
			require.NoError(t, json.Unmarshal([]byte(run.Last), &wire))
			require.JSONEq(t, `{"type":"custom","name":"apply_patch"}`, string(wire.Tools[len(wire.Tools)-1]))
			answer := readBufferedAnswer(t, run.Reply)
			require.Equal(t, tc.finish, answer.Finish, run.Reply)
			if tc.executed == 0 {
				items := make([]streamedItem, 0, len(tc.items))
				for index, item := range tc.items {
					items = append(items, newStreamedItem(t, index, item))
				}
				requireValidCalls(t, answer.Message, items)
			}
		})
	}
}
