package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// chatClaudeSearchUsage reports 11 input and 7 output tokens and two searches.
const chatClaudeSearchUsage = `{"input_tokens":11,"output_tokens":7,"server_tool_use":{"web_search_requests":2}}`

// claudeWireCompatible is a third-party host of the Claude Messages API.
var claudeWireCompatible = claudeWirePlatform{name: "compatible", channel: channeltype.ClaudeCompatible}

// chatClaudeSearchCase returns a Chat request with the given members to model on
// platform. The channel prices web search, because some platforms have no default.
func chatClaudeSearchCase(t *testing.T, platform claudeWirePlatform, modelName, members string, stream bool) claudeWireCase {
	t.Helper()
	return claudeWireCase{
		platform: platform, format: claudeWireFormats[1], model: modelName, members: members, stream: stream,
		usage: chatClaudeSearchUsage, serverTool: "web_search",
		prepare: func(_ *gin.Context, channel *model.Channel) {
			require.NoError(t, channel.SetToolingConfig(claudeToolPolicyAllowSearch()))
		},
	}
}

// TestChatWebSearchRunsOnClaude proves every way a Chat request asks for a hosted web
// search reaches Claude as its server-side search, with the caller's limits, on every
// platform that runs one. The search is reserved before the provider works, and charged
// and logged once from the provider's count.
func TestChatWebSearchRunsOnClaude(t *testing.T) {
	const located = `"user_location":{"type":"approximate","approximate":{"city":"Paris","country":"FR"}}`
	paris := map[string]any{"type": "approximate", "city": "Paris", "country": "FR"}
	for _, platform := range []struct {
		claudeWirePlatform
		model, version string
	}{
		{claudeWireFirstParty, "claude-opus-4-6", "web_search_20250305"},
		{claudeWireFirstParty, "claude-sonnet-4-5-20250929", "web_search_20250305"},
		{claudeWireFoundry, "claude-opus-4-6", "web_search_20250305"},
		{claudeWireVertexGlobal, "claude-opus-4-6", "web_search_20250305"},
	} {
		for _, tc := range []struct {
			name, members string
			uses          int
			fields        map[string]any
		}{
			{name: "options", members: `,"web_search_options":{}`, uses: 10},
			{name: "located_options", members: `,"web_search_options":{"search_context_size":"low",` + located + `}`, uses: 10,
				fields: map[string]any{"user_location": paris}},
			{name: "tool", members: `,"tools":[{"type":"web_search"}]`, uses: 10},
			{name: "openai_dated_tool", members: `,"tools":[{"type":"web_search_2025_08_26"}]`, uses: 10},
			{name: "preview_tool", members: `,"tools":[{"type":"web_search_preview","search_context_size":"high"}]`, uses: 10},
			{name: "filtered_tool", members: `,"tools":[{"type":"web_search","filters":{"blocked_domains":["example.com"]},` + located + `}]`, uses: 10,
				fields: map[string]any{"user_location": paris, "blocked_domains": []any{"example.com"}}},
			{name: "claude_tool", members: `,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":3,"allowed_domains":["example.com"]}]`, uses: 3,
				fields: map[string]any{"allowed_domains": []any{"example.com"}}},
			{name: "claude_dynamic_tool", members: `,"tools":[{"type":"web_search_20260209","name":"web_search"}]`, uses: 10,
				fields: map[string]any{"type": "web_search_20260209"}},
			{name: "claude_tool_settings", members: `,"tools":[{"type":"web_search_20260318","name":"web_search","max_uses":2,"allowed_callers":["direct"],"response_inclusion":"excluded"}]`, uses: 2,
				fields: map[string]any{"type": "web_search_20260318", "allowed_callers": []any{"direct"}, "response_inclusion": "excluded"}},
			{name: "cached_tool", members: `,"tools":[{"type":"web_search","cache_control":{"type":"ephemeral"}}]`, uses: 10,
				fields: map[string]any{"cache_control": map[string]any{"type": "ephemeral"}}},
			{name: "tool_and_options", members: `,"tools":[{"type":"web_search"}],"web_search_options":{` + located + `}`, uses: 10,
				fields: map[string]any{"user_location": paris}},
			{name: "call_limit", members: `,"max_tool_calls":4,"web_search_options":{}`, uses: 4},
		} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/%s/stream=%t", platform.name, platform.version, tc.name, stream), func(t *testing.T) {
					run := runClaudeWire(t, chatClaudeSearchCase(t, platform.claudeWirePlatform, platform.model, tc.members, stream))
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					require.EqualValues(t, 1, run.calls)
					var sent struct {
						Tools []map[string]any `json:"tools"`
					}
					require.NoError(t, json.Unmarshal(run.body, &sent))
					want := map[string]any{"type": platform.version, "name": "web_search", "max_uses": float64(tc.uses)}
					for name, value := range tc.fields {
						want[name] = value
					}
					require.Equal(t, []map[string]any{want}, sent.Tools)

					plain := runClaudeWire(t, claudeWireCase{platform: platform.claudeWirePlatform, format: claudeWireFormats[1],
						model: platform.model, stream: stream, usage: `{"input_tokens":11,"output_tokens":7}`})
					require.Nil(t, plain.apiErr, "%+v", plain.apiErr)
					require.GreaterOrEqual(t, run.held-plain.held, int64(tc.uses)*claudeToolPolicyPerSearch, "the searches are reserved")
					require.Equal(t, plain.charged+2*claudeToolPolicyPerSearch, run.charged)
					requireWebSearchToolSummary(t, run.c)
				})
			}
		}
	}
}

// TestChatWebSearchIsRefusedWhereClaudeCannotSearch proves a Chat request that asks for
// a web search gets an error naming the tool, and costs nothing, where no search runs.
func TestChatWebSearchIsRefusedWhereClaudeCannotSearch(t *testing.T) {
	for _, platform := range []struct {
		claudeWirePlatform
		model string
	}{{claudeWireBedrock, "claude-opus-4-6"}, {claudeWireCompatible, "claude-opus-4-6"}} {
		for name, members := range map[string]string{
			"web_search_options": `,"web_search_options":{}`,
			"web_search_preview": `,"tools":[{"type":"web_search_preview"}]`,
			"web_search":         `,"tools":[{"type":"web_search","name":"web_search"}]`,
		} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", platform.name, name, stream), func(t *testing.T) {
					run := runClaudeWire(t, chatClaudeSearchCase(t, platform.claudeWirePlatform, platform.model, members, stream))
					requireChatSearchRefused(t, run, name)
				})
			}
		}
	}
}

// requireChatSearchRefused asserts a free HTTP 400 whose message contains every part.
func requireChatSearchRefused(t *testing.T, run claudeWireResult, parts ...string) {
	t.Helper()
	require.NotNil(t, run.apiErr, "the request must be refused")
	require.Equal(t, http.StatusBadRequest, run.apiErr.StatusCode, "%+v", run.apiErr)
	for _, part := range parts {
		require.Contains(t, run.apiErr.Message, part)
	}
	require.Zero(t, run.calls, "a refused request never reaches the provider")
	require.Zero(t, run.charged)
}

// TestChatWebSearchSettingsAreRefusedOnClaude proves that settings Claude's search cannot
// honour, or that contradict the search, are refused with their reason and cost nothing.
func TestChatWebSearchSettingsAreRefusedOnClaude(t *testing.T) {
	for _, tc := range []struct{ name, members, reason string }{
		{"function_has_the_name", `,"web_search_options":{},"tools":[{"type":"function","function":{"name":"web_search","parameters":{"type":"object"}}}]`, "already has the name web_search"},
		{"both_domain_lists", `,"tools":[{"type":"web_search","filters":{"allowed_domains":["a.com"],"blocked_domains":["b.com"]}}]`, "allowed or blocked domains, not both"},
		{"both_claude_domain_lists", `,"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["a.com"],"blocked_domains":["b.com"]}]`, "allowed or blocked domains, not both"},
		{"no_uses", `,"tools":[{"type":"web_search","max_uses":0}]`, "allows no search"},
		{"unreadable_uses", `,"tools":[{"type":"web_search","max_uses":"2"}]`, "max_uses"},
		{"no_calls", `,"max_tool_calls":0,"web_search_options":{}`, "allows no search"},
		{"two_searches", `,"tools":[{"type":"web_search"},{"type":"web_search_preview"}]`, "web_search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireChatSearchRefused(t, runClaudeWire(t, chatClaudeSearchCase(t, claudeWireFirstParty, "claude-opus-4-6", tc.members, false)), tc.reason)
		})
	}
	t.Run("not_in_the_channel_whitelist", func(t *testing.T) {
		tc := chatClaudeSearchCase(t, claudeWireFirstParty, "claude-opus-4-6", `,"web_search_options":{}`, false)
		tc.prepare = func(_ *gin.Context, channel *model.Channel) {
			require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Whitelist: []string{"tool_search"}}))
		}
		requireChatSearchRefused(t, runClaudeWire(t, tc), "web_search is not allowed on this channel")
	})
}

// TestClaudeWebSearchCanBeForced proves a tool_choice that names the hosted search, or
// requires any tool, reaches Claude, with the version the caller names. Claude refuses to
// force a tool that only code may call, which is the default of the versions with dynamic
// filtering, so a forced one is called directly.
func TestClaudeWebSearchCanBeForced(t *testing.T) {
	const named, required = `{"type":"tool","name":"web_search"}`, `{"type":"any"}`
	for _, tc := range []struct {
		name          string
		format        claudeWireFormat
		tool, choice  string
		sent, version string
		callers       []any
	}{
		{"chat_type", claudeWireFormats[1], "web_search", `{"type":"web_search"}`, named, "web_search_20250305", nil},
		{"chat_function", claudeWireFormats[1], "web_search", `{"type":"function","function":{"name":"web_search"}}`, named, "web_search_20250305", nil},
		{"chat_claude", claudeWireFormats[1], "web_search_20260209", `{"type":"tool","name":"web_search"}`, named, "web_search_20260209", []any{"direct"}},
		{"chat_claude_basic", claudeWireFormats[1], "web_search_20250305", `{"type":"tool","name":"web_search"}`, named, "web_search_20250305", nil},
		{"chat_claude_required", claudeWireFormats[1], "web_search_20260209", `"required"`, required, "web_search_20260209", []any{"direct"}},
		{"chat_claude_auto", claudeWireFormats[1], "web_search_20260209", `"auto"`, `{"type":"auto"}`, "web_search_20260209", nil},
		{"chat_required", claudeWireFormats[1], "web_search", `"required"`, required, "web_search_20250305", nil},
		{"chat_dated", claudeWireFormats[1], "web_search_2025_08_26", `"auto"`, `{"type":"auto"}`, "web_search_20250305", nil},
		{"chat_auto", claudeWireFormats[1], "web_search", `"auto"`, `{"type":"auto"}`, "web_search_20250305", nil},
		{"responses_type", claudeWireFormats[2], "web_search", `{"type":"web_search"}`, named, "web_search_20250305", nil},
		{"responses_preview", claudeWireFormats[2], "web_search_preview", `{"type":"web_search_preview"}`, named, "web_search_20250305", nil},
		{"responses_required", claudeWireFormats[2], "web_search", `"required"`, required, "web_search_20250305", nil},
		{"responses_auto", claudeWireFormats[2], "web_search", `"auto"`, `{"type":"auto"}`, "web_search_20250305", nil},
		{"responses_claude_basic", claudeWireFormats[2], "web_search_20250305", `"auto"`, `{"type":"auto"}`, "web_search_20250305", nil},
		{"responses_claude", claudeWireFormats[2], "web_search_20260209", `"auto"`, `{"type":"auto"}`, "web_search_20260209", nil},
		{"responses_claude_forced", claudeWireFormats[2], "web_search_20260209", `{"type":"web_search_20260209"}`, named, "web_search_20260209", []any{"direct"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := chatClaudeSearchCase(t, claudeWireFirstParty, "claude-opus-4-6", fmt.Sprintf(`,"tools":[{"type":%q}],"tool_choice":%s`, tc.tool, tc.choice), false)
			run.format = tc.format
			result := runClaudeWire(t, run)
			require.Nil(t, result.apiErr, "%+v", result.apiErr)
			sent := sentClaudeFields(t, result.body)
			choice, err := json.Marshal(sent["tool_choice"])
			require.NoError(t, err)
			require.JSONEq(t, tc.sent, string(choice))
			want := map[string]any{"type": tc.version, "name": "web_search", "max_uses": float64(10)}
			if tc.callers != nil {
				want["allowed_callers"] = tc.callers
			}
			require.Equal(t, []any{want}, sent["tools"])
			requireWebSearchToolSummary(t, result.c)
		})
	}
	t.Run("responses_claude_settings", func(t *testing.T) {
		// A Responses caller that names Claude's tool may state its settings as Claude does.
		run := chatClaudeSearchCase(t, claudeWireFirstParty, "claude-opus-4-6",
			`,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":2,"allowed_domains":["example.com"]}]`, false)
		run.format = claudeWireFormats[2]
		result := runClaudeWire(t, run)
		require.Nil(t, result.apiErr, "%+v", result.apiErr)
		require.Equal(t, []any{map[string]any{"type": "web_search_20250305", "name": "web_search", "max_uses": float64(2),
			"allowed_domains": []any{"example.com"}}}, sentClaudeFields(t, result.body)["tools"])
	})
	t.Run("responses_without_a_search", func(t *testing.T) {
		run := chatClaudeSearchCase(t, claudeWireBedrock, "claude-opus-4-6", `,"tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}`, false)
		run.format = claudeWireFormats[2]
		requireChatSearchRefused(t, runClaudeWire(t, run), "web_search", "not supported")
	})
}

// TestChatWebSearchAnswerFromClaude proves a Chat client receives one plain answer and
// the searches behind it, buffered and streamed, and no call of a tool it does not have.
func TestChatWebSearchAnswerFromClaude(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			tc := chatClaudeSearchCase(t, claudeWireFirstParty, "claude-sonnet-4-5-20250929", `,"web_search_options":{}`, stream)
			tc.replies = []string{fmt.Sprintf(claudeToolPolicyNativeJSON, `,"server_tool_use":{"web_search_requests":2}`)}
			if stream {
				tc.replies = []string{claudeWebSearchFallbackSSE}
			}
			run := runClaudeWire(t, tc)
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			require.NotContains(t, run.client, "tool_calls")
			require.NotContains(t, run.client, "server_tool_use")
			documents := []string{run.client}
			if stream {
				documents = nil
				for _, event := range parseSSEEvents(run.client) {
					if event.data != "" && event.data != "[DONE]" {
						documents = append(documents, event.data)
					}
				}
			}
			text, finish, completed := "", "", map[string]string{}
			for _, document := range documents {
				var answer struct {
					Choices []struct {
						Message, Delta struct {
							Content  string                     `json:"content"`
							Searches []relaymodel.WebSearchCall `json:"web_search_calls"`
						}
						Finish string `json:"finish_reason"`
					} `json:"choices"`
				}
				require.NoError(t, json.Unmarshal([]byte(document), &answer), document)
				for _, choice := range answer.Choices {
					text += choice.Message.Content + choice.Delta.Content
					finish += choice.Finish
					for _, search := range append(choice.Message.Searches, choice.Delta.Searches...) {
						if search.Status == relaymodel.WebSearchCallCompleted {
							completed[search.ID] = search.Query
						}
					}
				}
			}
			require.Equal(t, "ok", text)
			require.Equal(t, "stop", finish)
			require.Equal(t, map[string]string{"srvtoolu_1": "a", "srvtoolu_2": "b"}, completed)
			requireWebSearchToolSummary(t, run.c)

			log := mcpRoundConsumeLog(t, run)
			require.Contains(t, log.Content, "tools cost 34")
			var searches []model.Log
			require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", log.RequestId, model.LogTypeTool).Find(&searches).Error)
			require.Len(t, searches, 2, "each search has one row")
			for _, row := range searches {
				require.Equal(t, "web_search", row.ModelName)
				require.EqualValues(t, claudeToolPolicyPerSearch, row.Quota)
			}
		})
	}
}

// TestChatWebSearchChargesOnClaude covers the price sources and counts of a search: the
// provider's default price, a count that is missing from the receipt, and a request that
// was allowed to search but did not.
func TestChatWebSearchChargesOnClaude(t *testing.T) {
	const tokens = `{"input_tokens":11,"output_tokens":7}`
	plain := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[1], model: "claude-opus-4-6", usage: tokens})
	require.Nil(t, plain.apiErr, "%+v", plain.apiErr)
	for _, tc := range []struct {
		name, usage, serverTool string
		defaults                bool
		held, charged           int64
	}{
		{name: "default_price", usage: chatClaudeSearchUsage, serverTool: "web_search", defaults: true, held: 50_000, charged: 10_000},
		{name: "count_missing", usage: tokens, serverTool: "web_search", held: 10 * claudeToolPolicyPerSearch, charged: claudeToolPolicyPerSearch},
		{name: "not_searched", usage: tokens, held: 10 * claudeToolPolicyPerSearch},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				run := chatClaudeSearchCase(t, claudeWireFirstParty, "claude-opus-4-6", `,"web_search_options":{}`, stream)
				run.usage, run.serverTool = tc.usage, tc.serverTool
				if tc.defaults {
					run.prepare = nil
				}
				result := runClaudeWire(t, run)
				require.Nil(t, result.apiErr, "%+v", result.apiErr)
				require.GreaterOrEqual(t, result.held, plain.held+tc.held)
				require.Less(t, result.held, plain.held+tc.held+claudeToolPolicyPerSearch*20, "the searches are reserved once")
				require.Equal(t, plain.charged+tc.charged, result.charged)
			})
		}
	}
}

// TestChatWebSearchIsNotInheritedByARetry proves an attempt sends and reserves only the
// search of its own request, not one an earlier attempt recorded.
func TestChatWebSearchIsNotInheritedByARetry(t *testing.T) {
	usage := `{"input_tokens":11,"output_tokens":7}`
	run := func(prepare func(*gin.Context, *model.Channel)) claudeWireResult {
		result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[1], model: "claude-opus-4-6", usage: usage, prepare: prepare})
		require.Nil(t, result.apiErr, "%+v", result.apiErr)
		return result
	}
	plain := run(nil)
	stale := run(func(c *gin.Context, _ *model.Channel) {
		uses := 10
		anthropic.SetConvertedWebSearchTool(c, &anthropic.Tool{Type: anthropic.WebSearchToolTypeBasic, Name: "web_search", MaxUses: &uses})
		c.Set(ctxkey.ResponseFallbackToolAllowanceQuota, int64(1_000_000))
	})
	require.JSONEq(t, string(plain.body), string(stale.body))
	require.Equal(t, plain.held, stale.held)
}

// TestChatWebSearchBesideGatewayTools proves Claude may search in every round of a
// gateway tool loop, that all searches are charged once, that a forced search is not
// forced again, and that a search a gateway server runs is not offered twice.
func TestChatWebSearchBesideGatewayTools(t *testing.T) {
	const search = `{"type":"server_tool_use","id":"srvtoolu_%d","name":"web_search","input":{"query":"q"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_%d","content":[]}`
	turn := func(round, searches int, content, stop string) string {
		usage := claudeWireUsage(fmt.Sprintf(`,"server_tool_use":{"web_search_requests":%d}`, searches))
		return fmt.Sprintf(`{"id":"msg_wire","type":"message","role":"assistant","model":"claude-opus-5-5","content":[%s,%s],"stop_reason":%q,"stop_sequence":null,"usage":%s}`,
			fmt.Sprintf(search, round, round), content, stop, usage)
	}
	replies := []string{
		turn(1, 1, `{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}`, "tool_use"),
		turn(2, 2, `{"type":"text","text":"done"}`, "end_turn"),
	}
	prepare := func(_ *gin.Context, channel *model.Channel) {
		require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{
			"web_search": {QuotaPerCall: claudeToolPolicyPerSearch}, "wire-kb.lookup": {}}}))
	}
	for name, choices := range map[string][3]string{
		"optional": {`"auto"`, `{"type":"auto"}`, `{"type":"auto"}`},
		"forced":   {`{"type":"web_search"}`, `{"type":"tool","name":"web_search"}`, `{"type":"auto"}`},
	} {
		t.Run(name, func(t *testing.T) {
			calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[1], model: "claude-opus-5-5", replies: replies, prepare: prepare,
				members: `,"tools":[{"type":"wire-kb.lookup"},{"type":"web_search"}],"tool_choice":` + choices[0]})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			require.Len(t, run.rounds, 2)
			require.Len(t, calls.list(), 1)
			for i, round := range run.rounds {
				sent := sentClaudeFields(t, round.body)
				choice, err := json.Marshal(sent["tool_choice"])
				require.NoError(t, err)
				require.JSONEq(t, choices[i+1], string(choice))
				tools, _ := sent["tools"].([]any)
				require.Len(t, tools, 2)
				require.EqualValues(t, 10, tools[1].(map[string]any)["max_uses"])
			}
			require.InDelta(t, 2*claudeWireOpus55Quota+3*claudeToolPolicyPerSearch, run.charged, 2)
			require.Contains(t, mcpRoundConsumeLog(t, run).Content, "tools cost 51")
		})
	}
	t.Run("gateway_search", func(t *testing.T) {
		calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "web_search"})
		run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[1], model: "claude-opus-5-5",
			replies: []string{claudeMCPTurn(`[{"type":"tool_use","id":"toolu_1","name":"web_search","input":{"q":"a"}}]`, "tool_use"), claudeMCPTurn(`[{"type":"text","text":"done"}]`, "end_turn")},
			prepare: prepare, members: `,"tools":[{"type":"web_search"}],"web_search_options":{}`})
		require.Nil(t, run.apiErr, "%+v", run.apiErr)
		require.Len(t, run.rounds, 2)
		require.Len(t, calls.list(), 1)
		tools, _ := sentClaudeFields(t, run.body)["tools"].([]any)
		require.Len(t, tools, 1)
		require.Contains(t, tools[0], "input_schema", "the gateway's search is a function for Claude")
		require.InDelta(t, 2*claudeWireOpus55Quota, run.charged, 2)
	})
}
