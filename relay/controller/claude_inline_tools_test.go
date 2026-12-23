package controller

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// inlineToolMessages returns the ways a Messages request can define a tool within its
// messages, by name. Parameter definition is the tools entry.
func inlineToolMessages(definition string) map[string]string {
	addition := fmt.Sprintf(`{"type":"tool_addition","tool":{"type":"tool_definition","definition":%s}}`, definition)
	message := func(role, blocks string) string {
		return fmt.Sprintf(`[{"role":"user","content":"hello"},{"role":%q,"content":[%s]},{"role":"user","content":"go on"}]`, role, blocks)
	}
	return map[string]string{
		"system_message": message("system", `{"type":"text","text":"One more tool."},`+addition),
		"repeated":       message("system", addition+","+addition),
		"compaction":     message("assistant", `{"type":"compaction","content":"earlier turns","tool_changes":[`+addition+`]}`),
		"escaped":        message("system", strings.Replace(addition, `"definition":`, `"defin\u0069tion":`, 1)),
	}
}

// claudeWireWithMessages returns the Messages format with other messages.
func claudeWireWithMessages(messages string) claudeWireFormat {
	format := claudeWireMessages()
	format.body = `{"model":"alias","max_tokens":2000,"messages":` + messages
	return format
}

// TestInlineToolDefinitionsArePricedLikeTools proves a tool that the messages define is
// admitted, reserved and charged like the same entry of tools, wherever the definition
// stands, and refused with it.
func TestInlineToolDefinitionsArePricedLikeTools(t *testing.T) {
	search := int64(ratio.QuotaPerUsd / 100)
	tooling := func(config model.ChannelToolingConfig) func(*gin.Context, *model.Channel) {
		return func(_ *gin.Context, channel *model.Channel) { require.NoError(t, channel.SetToolingConfig(&config)) }
	}
	const usage, searched = `{"input_tokens":1000,"output_tokens":100}`, `{"input_tokens":1000,"output_tokens":100,"server_tool_use":{"web_search_requests":2}}`
	for name, tc := range map[string]struct {
		definition, server, usage string
		prepare                   func(*gin.Context, *model.Channel)
		// reserved is the least allowance of an admitted tool and paid its charge.
		reserved, paid int64
		refused        bool
	}{
		"web_search":   {definition: `{"type":"web_search_20250305","name":"web_search","max_uses":3}`, server: "web_search", usage: searched, reserved: 3 * search, paid: 2 * search},
		"advisor":      {definition: `{"type":"advisor_20260301","name":"advisor","model":"claude-opus-5-6","max_uses":2,"max_tokens":1024}`, usage: usage, reserved: int64(claudeTokenQuota(2*1024, 20))},
		"custom":       {definition: `{"name":"now","input_schema":{"type":"object"}}`, usage: usage},
		"unknown":      {definition: `{"type":"tool_of_tomorrow_20270101","name":"future"}`, usage: usage, refused: true},
		"not_allowed":  {definition: `{"type":"web_search_20250305","name":"web_search"}`, usage: usage, refused: true, prepare: tooling(model.ChannelToolingConfig{Whitelist: []string{"code_execution"}})},
		"nameless":     {definition: `{"type":"advisor_20260301","name":"advisor"}`, usage: usage, refused: true},
		"ambiguous":    {definition: `{"type":"web_search_20250305","Type":"custom","name":"web_search"}`, usage: usage, refused: true},
		"not_a_string": {definition: `{"type":7,"name":"web_search"}`, usage: usage, refused: true},
	} {
		run := func(t *testing.T, messages, members string) claudeWireResult {
			return runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireWithMessages(messages), model: "claude-sonnet-5-6",
				serverTool: tc.server, members: members, usage: tc.usage, prepare: tc.prepare})
		}
		t.Run(name, func(t *testing.T) {
			const hello = `[{"role":"user","content":"hello"},{"role":"user","content":"go on"}]`
			bare, declared := run(t, hello, ""), run(t, hello, `,"tools":[`+tc.definition+`]`)
			require.Equal(t, tc.refused, declared.apiErr != nil, "%+v", declared.apiErr)
			for place, messages := range inlineToolMessages(tc.definition) {
				t.Run(place, func(t *testing.T) {
					result := run(t, messages, "")
					if tc.refused {
						require.NotNil(t, result.apiErr)
						require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode)
						require.Zero(t, result.calls)
						require.Zero(t, result.charged)
						return
					}
					require.Nil(t, result.apiErr, "%+v", result.apiErr)
					require.Contains(t, string(result.body), `"tool_definition"`)
					require.Equal(t, declared.charged, result.charged)
					require.InDelta(t, claudeTokenQuota(1000, 2)+claudeTokenQuota(100, 10)+float64(tc.paid), float64(result.charged), 1)
					// The prompts differ by the few tokens of the messages, which an advisor reads too.
					require.InDelta(t, bare.held+tc.reserved, result.held, 1000)
					require.InDelta(t, declared.held, result.held, 1000)
				})
			}
		})
	}
}

// TestInlineToolDefinitionsNeedNativeMessages proves a definition within the messages is
// refused where the gateway converts them, instead of being lost, and that it survives a
// gateway tool loop on a Claude upstream.
func TestInlineToolDefinitionsNeedNativeMessages(t *testing.T) {
	const definition = `{"type":"web_search_20250305","name":"web_search","max_uses":3}`
	chat := claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}
	for place, messages := range inlineToolMessages(`{"name":"now","input_schema":{"type":"object"}}`) {
		t.Run("converted/"+place, func(t *testing.T) {
			result := runClaudeWire(t, claudeWireCase{platform: chat, format: claudeWireWithMessages(messages), model: "wire-chat", replies: []string{chatMCPReply(1, "now", `{}`)},
				prepare: func(_ *gin.Context, channel *model.Channel) {
					require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1}}))
				}})
			require.NotNil(t, result.apiErr)
			require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode)
			require.Contains(t, result.apiErr.Message, "messages[1].content[")
			require.Contains(t, result.apiErr.Message, "declare it in tools")
			require.Zero(t, result.calls)
			require.Zero(t, result.charged)
		})
	}
	t.Run("gateway_loop", func(t *testing.T) {
		const call = int64(700)
		registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: call}})
		result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireWithMessages(inlineToolMessages(definition)["system_message"]), model: "claude-opus-4-6",
			members: `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`, prepare: admitClaudeMCPAliases("wire-kb.lookup"),
			replies: []string{
				claudeContentMessage(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use", `{"input_tokens":100,"output_tokens":10}`),
				claudeContentMessage(`[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"q"}},{"type":"text","text":"ok"}]`, "end_turn", `{"input_tokens":100,"output_tokens":10,"server_tool_use":{"web_search_requests":1}}`),
			}})
		require.Nil(t, result.apiErr, "%+v", result.apiErr)
		require.Len(t, result.rounds, 2)
		for _, round := range result.rounds {
			require.Contains(t, string(round.body), `"definition":`+definition)
		}
		search := int64(ratio.QuotaPerUsd / 100)
		require.Greater(t, result.rounds[0].held, 3*search)
		require.InDelta(t, 2*(claudeTokenQuota(100, 5)+claudeTokenQuota(10, 25))+float64(call+search), float64(result.charged), 2)
	})
}
