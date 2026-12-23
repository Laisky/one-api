package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// mcpRoundConsumeLog returns the only consume-log row of result's request.
func mcpRoundConsumeLog(t *testing.T, result claudeWireResult) model.Log {
	t.Helper()
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", result.c.GetString(ctxkey.RequestId), model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	return logs[0]
}

// TestClaudeMCPRoundsSelectTheirOwnContextPrice runs two provider rounds of Claude
// Haiku 5.5, whose every price is five times higher from 100,001 input tokens. The
// threshold applies to one request, so two short rounds whose sum is long keep the
// short price, and only a round that is long by itself pays the long one.
func TestClaudeMCPRoundsSelectTheirOwnContextPrice(t *testing.T) {
	const name = "claude-haiku-5-5"
	turn := func(content, stop string, uncached, cached int) string {
		return fmt.Sprintf(`{"id":"msg_wire","type":"message","role":"assistant","model":%q,"content":%s,"stop_reason":%q,"stop_sequence":null,"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":1000}}`, name, content, stop, uncached, cached)
	}
	// Input costs 0.05 quota per token, cached input 0.005 and output 0.25.
	const first = 60_000/20 + 1000/4
	for _, platform := range []claudeWirePlatform{claudeWireFirstParty, claudeWireVertexGlobal, claudeWireFoundry} {
		for _, format := range claudeWireFormats {
			for _, tc := range []struct {
				name     string
				uncached int
				want     int64
			}{
				{"sum_above", 20_000, first + 1000 + 200 + 250},
				{"round_above", 80_000, first + 5*(4000+200+250)},
			} {
				t.Run(platform.name+"/"+format.name+"/"+tc.name, func(t *testing.T) {
					registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
					members := `,"tools":[{"type":"wire-kb.lookup"}]`
					if format.name == "messages" {
						members = `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`
					}
					result := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: name, members: members,
						prepare: admitClaudeMCPAliases("wire-kb.lookup"), replies: []string{
							turn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use", 60_000, 0),
							turn(`[{"type":"text","text":"done"}]`, "end_turn", tc.uncached, 40_000)}})
					require.Nil(t, result.apiErr, "%v", result.apiErr)
					require.Len(t, result.rounds, 2)
					require.GreaterOrEqual(t, result.charged, tc.want+700, "the gateway tool is charged once on top")
					require.InDelta(t, tc.want+700, result.charged, 2)

					log := mcpRoundConsumeLog(t, result)
					prompt := 60_000 + tc.uncached
					if format.name == "messages" {
						prompt += 40_000 // the Messages log states the whole prompt
					}
					require.Equal(t, prompt, log.PromptTokens)
					require.Equal(t, 40_000, log.CachedPromptTokens)
					require.Equal(t, 2000, log.CompletionTokens)
					var tools []model.Log
					require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", log.RequestId, model.LogTypeTool).Find(&tools).Error)
					if format.name == "messages" {
						// A Messages request states its tool cost in the consume row only.
						require.Empty(t, tools)
						require.Contains(t, log.Content, "tools cost 700")
					} else {
						require.Len(t, tools, 1, "the tool charts count the gateway call once")
						require.EqualValues(t, 700, tools[0].Quota)
					}
				})
			}
		}
	}
}

// chatMCPReply returns a Chat completion with the usage object counters. A call names
// the function to run, and an empty one ends the conversation.
func chatMCPReply(id int, call, counters string) string {
	choice := `{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}`
	if call != "" {
		choice = fmt.Sprintf(`{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":%q,"arguments":"{}"}}]},"finish_reason":"tool_calls"}`, id, call)
	}
	return fmt.Sprintf(`{"id":"chat_%d","object":"chat.completion","model":"wire-chat","choices":[%s],"usage":%s}`, id, choice, counters)
}

// TestChatMCPRoundsSelectTheirOwnContextPrice does the same for a Chat provider, which
// does not state whether its prompt includes the cached tokens. Each round is read as
// the same request alone would be, unless another round proves that the provider counts
// cached tokens apart. The consume log keeps the provider's counters.
func TestChatMCPRoundsSelectTheirOwnContextPrice(t *testing.T) {
	const alias = "wire-kb.lookup"
	usage := func(prompt, cached int, extra string) string {
		return fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":100,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}%s}`, prompt, prompt+100, cached, extra)
	}
	for _, tc := range []struct {
		name    string
		channel int
		rounds  []string
		want    int64
		prompt  int
		cached  int
	}{
		// Input costs 1 quota, cached input 0.1 and output 1; five times that from
		// 10,000 input tokens.
		{"sum_above", channeltype.OpenAICompatible, []string{usage(6000, 4000, ""), usage(7000, 5000, "")}, 2000 + 400 + 100 + 2000 + 500 + 100, 13_000, 9000},
		{"round_above", channeltype.OpenAICompatible, []string{usage(6000, 4000, ""), usage(12_000, 5000, "")}, 2000 + 400 + 100 + 5*(7000+500+100), 18_000, 9000},
		{"cached_apart", channeltype.OpenAICompatible, []string{usage(5000, 4000, ""), usage(1000, 4000, "")}, 5000 + 400 + 100 + 1000 + 400 + 100, 6000, 8000},
		{"reported_costs", channeltype.OpenRouter, []string{usage(6000, 0, `,"cost":0.02`), usage(7000, 0, `,"cost":0.03`)}, 25_000, 13_000, 0},
		{"reported_cost_below_price", channeltype.OpenRouter, []string{usage(6000, 0, `,"cost":0.001`), usage(12_000, 0, `,"cost":0.001`)}, 6100 + 5*12_100, 18_000, 0},
		{"reported_costs_sum", channeltype.OpenRouter, []string{usage(6000, 0, `,"cost":0.001`), usage(7000, 0, `,"cost":0.03`)}, 15_500, 13_000, 0},
		{"later_cost_only", channeltype.OpenRouter, []string{usage(6000, 0, ""), usage(7000, 0, `,"cost":0.03`)}, 15_000 + 6100, 13_000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
			admit := admitClaudeMCPAliases(alias)
			result := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: tc.name, channel: tc.channel}, format: claudeWireFormats[1], model: "wire-chat",
				members: `,"tools":[{"type":"` + alias + `"}]`, replies: []string{chatMCPReply(1, "lookup", tc.rounds[0]), chatMCPReply(2, "", tc.rounds[1])},
				prepare: func(c *gin.Context, channel *model.Channel) {
					raw, err := json.Marshal(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1, CompletionRatio: 1, CachedInputRatio: .1,
						Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 10_000, Ratio: 5, CompletionRatio: 1, CachedInputRatio: .5}}}})
					require.NoError(t, err)
					configs := string(raw)
					channel.ModelConfigs = &configs
					admit(c, channel)
				}})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Len(t, result.rounds, 2)
			require.GreaterOrEqual(t, result.charged, tc.want+700)
			require.InDelta(t, tc.want+700, result.charged, 2)
			log := mcpRoundConsumeLog(t, result)
			require.Equal(t, tc.prompt, log.PromptTokens)
			require.Equal(t, tc.cached, log.CachedPromptTokens)
			require.Equal(t, 200, log.CompletionTokens)
		})
	}
}

// TestMCPRoundsArePricedLikeSeparateRequests merges every ordered set of three rounds
// on a model with context prices. Whatever a round's usage states, such as undeclared
// cached tokens, audio, images charged by the piece, a processing tier or work of a
// second model, the sum costs exactly what the rounds cost as requests of their own.
func TestMCPRoundsArePricedLikeSeparateRequests(t *testing.T) {
	const name = "wire-tiered"
	details := func(cached int) *relaymodel.UsagePromptTokensDetails {
		return &relaymodel.UsagePromptTokensDetails{CachedTokens: cached}
	}
	rounds := map[string]func() *relaymodel.Usage{
		"undeclared_cache": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 6000, CompletionTokens: 100, PromptTokensDetails: details(4000)}
		},
		"long": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 12_000, CompletionTokens: 100, PromptTokensDetails: details(4000), CacheWrite5mTokens: 300}
		},
		"paid_tier": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 7000, CompletionTokens: 100, PromptTokensDetails: details(10), ServiceTier: "priority", ToolsCost: 40}
		},
		"unconfirmed_tier": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 7000, CompletionTokens: 100, ServiceTier: "priority", ServiceTierUnverified: true}
		},
		"audio": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 9000, CompletionTokens: 100, PromptTokensDetails: details(1000),
				NativeGoogleAudio: &relaymodel.NativeGoogleAudioUsage{Tokens: 5000, CachedTokens: 500, CachedKnown: true}}
		},
		"spoken": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 9000, CompletionTokens: 300, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{AudioTokens: 5000, TextTokens: 4000},
				CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{AudioTokens: 200, TextTokens: 100}}
		},
		"images": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 2000, CompletionTokens: 3000, CandidateImageTokens: 2500}
		},
		"other_models": func() *relaymodel.Usage {
			return &relaymodel.Usage{PromptTokens: 5000, CompletionTokens: 100, PromptCache: relaymodel.PromptCacheIncluded,
				SettlementReceipts: []relaymodel.UsageReceipt{{PromptTokens: 5000, CompletionTokens: 100}, {Model: name + "-second", PromptTokens: 6000, CompletionTokens: 100}}}
		},
	}
	tiers := []model.ModelRatioTierLocal{{InputTokenThreshold: 10_000, Ratio: 5, CompletionRatio: 2, CachedInputRatio: .5}}
	raw, err := json.Marshal(map[string]model.ModelConfigLocal{
		name: {Ratio: 1, CompletionRatio: 2, CachedInputRatio: .1, Tiers: tiers, Audio: &model.AudioPricingLocal{PromptRatio: 3},
			ServiceTiers: map[string]model.ServiceTierPricingLocal{"priority": {Multiplier: 2}, "flex": {Multiplier: .5}}},
		name + "-second": {Ratio: 1, CompletionRatio: 2, Tiers: tiers},
	})
	require.NoError(t, err)
	c, _, _ := protocolContext(t, channeltype.OpenAICompatible, name, "/v1/chat/completions", "{}", "", 100_000, 1, false, nil)
	configs := string(raw)
	c.MustGet(ctxkey.ChannelModel).(*model.Channel).ModelConfigs = &configs
	meta := metalib.GetByContext(c)
	price := func(usage *relaymodel.Usage) quotautil.ComputeResult {
		input := channelTariff(c, meta, name)
		input.Usage = usage
		return quotautil.Compute(input)
	}
	alone := map[string]quotautil.ComputeResult{}
	for label, round := range rounds {
		usage := round()
		usage.ImageTokensBilledSeparately = usage.CandidateImageTokens
		alone[label] = price(usage)
		require.False(t, alone[label].UnpricedUsage, label)
	}
	require.Greater(t, alone["long"].TotalQuota, int64(40_000), "the fixture has a context price")
	require.EqualValues(t, 3000, alone["images"].TotalQuota, "image tokens are not charged twice")
	for first := range rounds {
		for second := range rounds {
			for third := range rounds {
				var merged *relaymodel.Usage
				var want int64
				prompt := 0
				for _, label := range []string{first, second, third} {
					usage := rounds[label]()
					prompt += usage.PromptTokens
					want += alone[label].TotalQuota
					separateContextPricedRound(c, meta, usage, name)
					merged, err = mergeUsage(merged, usage)
					require.NoError(t, err)
				}
				merged.ImageTokensBilledSeparately = min(merged.CandidateImageTokens, merged.CompletionTokens)
				merged.ToolsCost += 70 // the gateway tools
				got := price(merged)
				label := strings.Join([]string{first, second, third}, "+")
				require.Equal(t, want+70, got.TotalQuota, label)
				require.Equal(t, prompt, merged.PromptTokens, label)
				require.GreaterOrEqual(t, got.PromptTokens, prompt, label)
			}
		}
	}
}

// TestMCPRoundsOfAFlatModelKeepSecondModelPrices proves that a second model with context
// prices, such as an advisor, selects its price per round although the billed model has
// none, and that such rounds add up with rounds that ran on the billed model only.
func TestMCPRoundsOfAFlatModelKeepSecondModelPrices(t *testing.T) {
	const name = "wire-flat"
	c, _, _ := protocolContext(t, channeltype.OpenAICompatible, name, "/v1/chat/completions", "{}", "", 100_000, 1, false, nil)
	require.NoError(t, c.MustGet(ctxkey.ChannelModel).(*model.Channel).SetModelPriceConfigs(map[string]model.ModelConfigLocal{
		name:     {Ratio: 1, CompletionRatio: 1},
		"second": {Ratio: 1, CompletionRatio: 1, Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 10_000, Ratio: 5, CompletionRatio: 1}}},
	}))
	meta := metalib.GetByContext(c)
	advised := func() *relaymodel.Usage {
		return &relaymodel.Usage{PromptTokens: 1000, PromptCache: relaymodel.PromptCacheExcluded,
			SettlementReceipts: []relaymodel.UsageReceipt{{PromptTokens: 1000}, {Model: "second", PromptTokens: 6000}}}
	}
	plain := func() *relaymodel.Usage {
		return &relaymodel.Usage{PromptTokens: 2000, PromptCache: relaymodel.PromptCacheExcluded}
	}
	for label, rounds := range map[string][]*relaymodel.Usage{
		"advised_last":  {plain(), advised(), advised()},
		"advised_first": {advised(), plain(), advised()},
	} {
		var merged *relaymodel.Usage
		for _, usage := range rounds {
			var err error
			separateContextPricedRound(c, meta, usage, name)
			merged, err = mergeUsage(merged, usage)
			require.NoError(t, err)
		}
		input := channelTariff(c, meta, name)
		input.Usage = merged
		got := quotautil.Compute(input)
		require.EqualValues(t, 2000+2*(1000+6000), got.TotalQuota, label)
	}
}

// TestMCPRoundsStateTheChargedTierInTheLog proves that the consume log of a request with
// two separately priced rounds still names the paid processing tier. It states the factor
// only when every round was charged with it.
func TestMCPRoundsStateTheChargedTierInTheLog(t *testing.T) {
	const alias = "wire-kb.lookup"
	usage := `{"prompt_tokens":6000,"completion_tokens":100,"total_tokens":6100}`
	for _, tc := range []struct {
		name       string
		tiers      [2]string
		want       int64
		multiplier any
	}{
		{"same", [2]string{"priority", "priority"}, 2*12_200 + 1, 2.0},
		{"downgraded", [2]string{"priority", "default"}, 12_200 + 6100 + 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 1}})
			admit := admitClaudeMCPAliases(alias)
			tiered := func(reply, tier string) string {
				return strings.TrimSuffix(reply, "}") + fmt.Sprintf(`,"service_tier":%q}`, tier)
			}
			result := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: tc.name, channel: channeltype.OpenAICompatible}, format: claudeWireFormats[1], model: "wire-chat",
				members: `,"service_tier":"priority","tools":[{"type":"` + alias + `"}]`,
				replies: []string{tiered(chatMCPReply(1, "lookup", usage), tc.tiers[0]), tiered(chatMCPReply(2, "", usage), tc.tiers[1])},
				prepare: func(c *gin.Context, channel *model.Channel) {
					require.NoError(t, channel.SetModelPriceConfigs(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1, CompletionRatio: 1,
						ServiceTiers: map[string]model.ServiceTierPricingLocal{"priority": {Multiplier: 2}},
						Tiers:        []model.ModelRatioTierLocal{{InputTokenThreshold: 10_000, Ratio: 5, CompletionRatio: 1}}}}))
					admit(c, channel)
				}})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Len(t, result.rounds, 2)
			require.Equal(t, tc.want, result.charged)
			log := mcpRoundConsumeLog(t, result)
			require.Equal(t, "priority", log.Metadata[model.LogMetadataKeyServiceTier])
			require.Equal(t, tc.multiplier, log.Metadata[model.LogMetadataKeyProcessingMultiplier])
			require.Equal(t, 12_000, log.PromptTokens)
		})
	}
}

// TestMCPRoundIsFundedOnTopOfFinishedRounds proves the hold before a second round. A
// first round that cost more than it reserved is made up for, and one that cost less
// does not pay for the next round.
func TestMCPRoundIsFundedOnTopOfFinishedRounds(t *testing.T) {
	const name = "claude-haiku-5-5"
	// 2,000 output tokens, the request's limit, cost 0.25 quota each.
	const outputHold = 500
	turn := func(content, stop string, input int) string {
		return fmt.Sprintf(`{"id":"msg_wire","type":"message","role":"assistant","model":%q,"content":%s,"stop_reason":%q,"stop_sequence":null,"usage":{"input_tokens":%d,"output_tokens":4}}`, name, content, stop, input)
	}
	for _, format := range claudeWireFormats {
		members := `,"tools":[{"type":"wire-kb.lookup"}]`
		if format.name == "messages" {
			members = `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`
		}
		for _, tc := range []struct {
			name  string
			input int
			// settled is the price of the first round.
			settled int64
		}{{"above_its_hold", 1_000_000, 5 * (50_000 + 1)}, {"below_its_hold", 100, 6}} {
			t.Run(format.name+"/"+tc.name, func(t *testing.T) {
				registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
				result := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: name, members: members, prepare: admitClaudeMCPAliases("wire-kb.lookup"),
					replies: []string{turn(`[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]`, "tool_use", tc.input), turn(`[{"type":"text","text":"done"}]`, "end_turn", 100)}})
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				require.Len(t, result.rounds, 2)
				require.GreaterOrEqual(t, result.rounds[1].held, tc.settled+outputHold)
				require.GreaterOrEqual(t, result.rounds[1].held-result.rounds[0].held, int64(outputHold))
				require.InDelta(t, tc.settled+6, result.charged, 2)
			})
		}
	}
}

// TestMCPRoundQuoteOmitsNoPriceOrLimit proves two parts of the hold before a tool round. A
// model name in another spelling than the price list's is quoted at the default price, also
// where the provider meters cache writes. An answer without a limit is quoted at the largest
// limit that is known, for the request as a whole as for the round alone.
func TestMCPRoundQuoteOmitsNoPriceOrLimit(t *testing.T) {
	body, finished := []byte(`{}`), &relaymodel.Usage{PromptTokens: 10, CompletionTokens: 10}

	const respelled = "GPT-5.6-Sol"
	c, _, _ := protocolContext(t, channeltype.OpenAI, respelled, "/v1/chat/completions", "{}", "", 1_000_000, 1, false, nil)
	m := metalib.GetByContext(c)
	m.OriginModelName, m.ActualModelName = respelled, respelled
	require.True(t, promptCacheContractFor(m, respelled).meteredAutomaticWrites(), "the case needs a host that meters cache writes")
	round, total, err := quotePreparedRound(c, m, respelled, 100_000, 10, 1, body, finished)
	require.NoError(t, err)
	require.GreaterOrEqual(t, round, int64(125_000), "2.5 USD per million tokens")
	require.GreaterOrEqual(t, total, round)

	// The channel states 5,000 tokens, which only prices an answer, and Anthropic more.
	const limited = "claude-haiku-5-5"
	published, _ := pricing.ResolveModelMetadata(limited, &anthropic.Adaptor{}, time.Now())
	require.Greater(t, published.MaxOutputTokens, int32(5_000))
	local := model.ModelConfigLocal{Ratio: 1, CompletionRatio: 2, MaxTokens: 5_000,
		Tiers: []model.ModelRatioTierLocal{{InputTokenThreshold: 1_000_000, Ratio: 2, CompletionRatio: 2}}}
	c, _, _ = protocolContext(t, channeltype.Anthropic, limited, "/v1/messages", "{}", "", 1_000_000, 1, false, &local)
	m = metalib.GetByContext(c)
	m.OriginModelName, m.ActualModelName = limited, limited
	round, total, err = quotePreparedRound(c, m, limited, 100, 0, 1, body, finished)
	require.NoError(t, err)
	require.EqualValues(t, 100+2*int64(published.MaxOutputTokens), round)
	require.EqualValues(t, round+10+2*10, total)
}
