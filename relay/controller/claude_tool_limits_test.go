package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestMaxToolCallsLimitsClaudeTools proves max_tool_calls of a Chat or a Responses request
// becomes the max_uses of the tools that Claude runs, shared between them so that their
// sum never exceeds it, and that the reservation follows the limit.
func TestMaxToolCallsLimitsClaudeTools(t *testing.T) {
	const price = int64(100_000) // far above the tokens of the definitions
	for _, format := range convertedClaudeFormats {
		run := func(t *testing.T, tools, limit string) claudeWireResult {
			return runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", usage: claudeToolsUsage,
				members: `,"tools":[` + tools + `]` + limit, prepare: func(_ *gin.Context, channel *model.Channel) {
					require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{
						"web_search": {QuotaPerCall: price}, "web_fetch": {QuotaPerCall: price}, "code_execution": {QuotaPerCall: price}}}))
				}})
		}
		const fetch, search = `{"type":"web_fetch_20250910","name":"web_fetch"%s}`, `{"type":"web_search"}`
		plain := run(t, `{"type":"bash_20250124","name":"bash"}`, "")
		for _, tc := range []struct {
			name, tools string
			total       int
			want        map[string]float64
		}{
			{"one", fmt.Sprintf(fetch, ""), 4, map[string]float64{"web_fetch": 4}},
			{"own_limit_is_lower", fmt.Sprintf(fetch, `,"max_uses":2`), 4, map[string]float64{"web_fetch": 2}},
			{"own_limit_is_higher", fmt.Sprintf(fetch, `,"max_uses":20`), 4, map[string]float64{"web_fetch": 4}},
			{"shared", fmt.Sprintf(fetch, "") + "," + search, 5, map[string]float64{"web_fetch": 2, "web_search": 3}},
			{"unused_share_goes_on", fmt.Sprintf(fetch, `,"max_uses":1`) + "," + search, 5, map[string]float64{"web_fetch": 1, "web_search": 4}},
		} {
			t.Run(format.name+"/"+tc.name, func(t *testing.T) {
				limited := run(t, tc.tools, fmt.Sprintf(`,"max_tool_calls":%d`, tc.total))
				require.Nil(t, limited.apiErr, "%+v", limited.apiErr)
				uses, sum := map[string]float64{}, 0.0
				for _, tool := range sentClaudeFields(t, limited.body)["tools"].([]any) {
					fields := tool.(map[string]any)
					uses[fields["name"].(string)] = fields["max_uses"].(float64)
					sum += fields["max_uses"].(float64)
				}
				require.LessOrEqual(t, sum, float64(tc.total))
				require.InDelta(t, sum, float64(limited.held-plain.held)/float64(price), 0.1, "the reservation follows the limit")
				for name, want := range tc.want {
					require.InDelta(t, want, uses[name], 1, name) // either tool may get the odd call
				}
				if len(tc.want) == 1 || tc.name == "unused_share_goes_on" {
					require.Equal(t, tc.want, uses)
				}
			})
		}
		t.Run(format.name+"/refused", func(t *testing.T) {
			requireChatSearchRefused(t, run(t, `{"type":"code_execution_20250825","name":"code_execution"}`, `,"max_tool_calls":3`), "max_tool_calls", "code_execution_20250825")
			requireChatSearchRefused(t, run(t, fmt.Sprintf(fetch, "")+","+search, `,"max_tool_calls":1`), "max_tool_calls")
		})
		t.Run(format.name+"/client_and_free_tools", func(t *testing.T) {
			free := run(t, `{"type":"bash_20250124","name":"bash"},{"type":"tool_search_tool_regex","name":"tool_search_tool_regex"}`, `,"max_tool_calls":1`)
			require.Nil(t, free.apiErr, "%+v", free.apiErr)
			require.NotContains(t, string(free.body), "max_uses")
		})
	}
}

// TestMaxToolCallsIsSharedWithGatewayTools proves the calls that Claude and the gateway
// run together stay within max_tool_calls.
func TestMaxToolCallsIsSharedWithGatewayTools(t *testing.T) {
	for _, format := range convertedClaudeFormats {
		t.Run(format.name, func(t *testing.T) {
			calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
			call := func(id int) string {
				return claudeContentMessage(fmt.Sprintf(`[{"type":"tool_use","id":"toolu_%d","name":"lookup","input":{"q":"a"}}]`, id), "tool_use", claudeToolsUsage)
			}
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6",
				members: `,"max_tool_calls":4,"tools":[{"type":"wire-kb.lookup"},{"type":"web_fetch_20250910","name":"web_fetch"}]`,
				replies: []string{call(1), call(2), call(3), claudeContentMessage(`[{"type":"text","text":"done"}]`, "end_turn", claudeToolsUsage)},
				prepare: admitClaudeMCPAliases("wire-kb.lookup")})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			require.Contains(t, string(run.rounds[0].body), `"max_uses":2`)
			require.Len(t, calls.list(), 2, "the gateway keeps to its own part")
			require.Len(t, run.rounds, 4)
			require.Contains(t, string(run.rounds[3].body), "Tool call limit reached")
		})
	}
}

// runTwoRoundLoop sends a request whose first answer calls a gateway tool, at a price of
// one quota per token. Parameters: format is the client format, members are extra JSON
// members of the request, and replies are the provider's answers. Returns: the result.
func runTwoRoundLoop(t *testing.T, format claudeWireFormat, members string, replies ...string) claudeWireResult {
	t.Helper()
	registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
	admit := admitClaudeMCPAliases("wire-kb.lookup")
	return runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, format: format, model: "wire-chat",
		members: `,"tools":[{"type":"wire-kb.lookup"}]` + members, replies: replies,
		prepare: func(c *gin.Context, channel *model.Channel) {
			require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1, CompletionRatio: 1}}))
			admit(c, channel)
		}})
}

// withoutOutputLimit returns the client format without its output limit. The gateway
// still sends the default limit and reserves it.
func withoutOutputLimit(format claudeWireFormat) claudeWireFormat {
	format.body = strings.NewReplacer(`"max_tokens":2000,`, "", `"max_output_tokens":2000,`, "").Replace(format.body)
	return format
}

// TestLoopRoundWithoutUsageStatesItsEstimate proves a gateway tool loop counts a round for
// which the provider reported no usage, whether it is the first or the last: the client is
// told the tokens of the consume log, which is labeled as an estimate, and the charge
// covers them and the reservation of a limited output. Output that the answer cannot show
// is counted for the round it is missing from.
func TestLoopRoundWithoutUsageStatesItsEstimate(t *testing.T) {
	const counters, reported = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}`, 10
	for _, tc := range []struct {
		name, members string
		unlimited     bool
		limit         int
	}{
		{name: "limited", limit: 2000},
		{name: "limited_reasoning", members: `,"reasoning":{"effort":"high"}`, limit: 2000},
		{name: "unlimited", unlimited: true, limit: config.DefaultMaxToken},
		{name: "unlimited_reasoning", members: `,"reasoning":{"effort":"high"}`, unlimited: true, limit: config.DefaultMaxToken},
	} {
		for missing := range 2 {
			for _, format := range convertedClaudeFormats {
				t.Run(fmt.Sprintf("%s/%s/round_%d", tc.name, format.name, missing+1), func(t *testing.T) {
					input, output := "prompt_tokens", "completion_tokens"
					if format.name == "responses" {
						input, output = "input_tokens", "output_tokens"
					}
					// The round that calls the tool shows nothing, and the last one a word.
					unreported, least := missing, 2*tc.limit
					if tc.members != "" {
						unreported = tc.limit
					}
					if tc.unlimited {
						if format.name == "responses" {
							// No limit was reserved for this format, so the charge is the count.
							least = 0
							if missing == 0 {
								unreported = tc.limit
							}
						}
						format = withoutOutputLimit(format)
					}
					usage := []string{counters, counters}
					usage[missing] = `null`
					run := runTwoRoundLoop(t, format, tc.members, chatMCPReply(1, "lookup", usage[0]), chatMCPReply(2, "", usage[1]))
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					logged := mcpRoundConsumeLog(t, run)
					require.Greater(t, logged.PromptTokens, 100)
					require.Equal(t, reported+unreported, logged.CompletionTokens)
					requireEstimateLabels(t, logged)
					// The word of the last round is in sight, and the rest of the estimate is not.
					if hidden := unreported - missing; hidden > 0 {
						require.EqualValues(t, hidden, logged.Metadata[hiddenOutputMetadataKey])
					} else {
						require.NotContains(t, logged.Metadata, hiddenOutputMetadataKey)
					}
					stated := sentClaudeFields(t, []byte(run.client))["usage"].(map[string]any)
					require.EqualValues(t, logged.PromptTokens, stated[input])
					require.EqualValues(t, logged.CompletionTokens, stated[output])
					require.EqualValues(t, logged.PromptTokens+logged.CompletionTokens, stated["total_tokens"])
					require.GreaterOrEqual(t, run.charged, int64(logged.PromptTokens+max(logged.CompletionTokens, least)))
				})
			}
		}
	}
}

// TestLostLoopRoundIsCharged proves a round that the provider accepted and whose answer
// cannot be read is charged with its prompt and the plausible output, also when the client
// set no output limit and an earlier round was reported.
func TestLostLoopRoundIsCharged(t *testing.T) {
	const counters, lost = `{"prompt_tokens":100,"completion_tokens":10,"total_tokens":110}`, `{"id":"chat_2","choices":[`
	for _, format := range convertedClaudeFormats {
		for _, tc := range []struct {
			name    string
			replies []string
			// prompt and output are the tokens of the reported round.
			prompt, output int
		}{
			{"first", []string{lost}, 0, 0},
			{"second", []string{chatMCPReply(1, "lookup", counters), lost}, 100, 10},
		} {
			t.Run(format.name+"/"+tc.name, func(t *testing.T) {
				run := runTwoRoundLoop(t, withoutOutputLimit(format), "", tc.replies...)
				require.NotNil(t, run.apiErr)
				logged := mcpRoundConsumeLog(t, run)
				requireEstimateLabels(t, logged)
				require.Greater(t, logged.PromptTokens, tc.prompt)
				require.GreaterOrEqual(t, run.charged, int64(logged.PromptTokens+tc.output+config.DefaultMaxToken))
				if format.name == "responses" {
					require.Equal(t, tc.output+config.DefaultMaxToken, logged.CompletionTokens)
				}
			})
		}
	}
}

// TestRoundEstimateStatesTheSettledTokens proves the answer of a round states what the
// round is settled with, and that the provider's own numbers are never lowered.
func TestRoundEstimateStatesTheSettledTokens(t *testing.T) {
	for name, tc := range map[string]struct{ stated, charged, want relaymodel.Usage }{
		"nothing_counted": {charged: relaymodel.Usage{PromptTokens: 70, TotalTokens: 70, BillingEstimateReason: "missing"},
			want: relaymodel.Usage{PromptTokens: 70, TotalTokens: 70}},
		"hidden_output": {stated: relaymodel.Usage{PromptTokens: 60, CompletionTokens: 7, TotalTokens: 67},
			charged: relaymodel.Usage{PromptTokens: 60, CompletionTokens: 2000, TotalTokens: 2060, BillingEstimateReason: "missing"},
			want:    relaymodel.Usage{PromptTokens: 60, CompletionTokens: 2000, TotalTokens: 2060}},
		"cache_counted_apart": {stated: relaymodel.Usage{PromptTokens: 90, CompletionTokens: 7, TotalTokens: 97},
			charged: relaymodel.Usage{PromptTokens: 60, CompletionTokens: 7, TotalTokens: 67, BillingEstimateReason: "missing"},
			want:    relaymodel.Usage{PromptTokens: 90, CompletionTokens: 7, TotalTokens: 97}},
		"reported_without_output": {stated: relaymodel.Usage{PromptTokens: 5, TotalTokens: 5}, charged: relaymodel.Usage{PromptTokens: 5, TotalTokens: 5},
			want: relaymodel.Usage{PromptTokens: 5, TotalTokens: 5}},
	} {
		t.Run(name, func(t *testing.T) {
			response := &openai.TextResponse{Usage: tc.stated}
			stateRoundEstimate(response, &tc.charged)
			require.Equal(t, tc.want, response.Usage)
		})
	}
}
