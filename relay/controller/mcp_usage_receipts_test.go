package controller

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/ali"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/mistral"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// mcpRoundUsage returns one round's usage with 1,000 uncached input, 2,000 cached
// input, 400 five-minute cache writes and 100 output tokens.
func mcpRoundUsage(speed, geo string, cache relaymodel.PromptCacheSemantics) *relaymodel.Usage {
	usage := &relaymodel.Usage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100, CacheWrite5mTokens: 400, PromptCache: cache,
		PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: 2000}, Speed: speed, InferenceGeo: geo}
	if cache == relaymodel.PromptCacheIncluded {
		usage.PromptTokens, usage.TotalTokens = 3400, 3500
	}
	return usage
}

// TestMCPRoundsKeepTheirOwnProcessingPrice merges rounds of one request that ran
// at different speeds and locations and settles the result. Every round must cost
// what it costs alone, whatever the other rounds reported and in either order.
func TestMCPRoundsKeepTheirOwnProcessingPrice(t *testing.T) {
	const name = "claude-opus-5-5"
	settle := func(usage *relaymodel.Usage) float64 {
		provider := &anthropic.Adaptor{}
		return float64(quotautil.Compute(quotautil.ComputeInput{Usage: usage, ModelName: name, ModelRatio: provider.GetModelRatio(name),
			GroupRatio: 1, PricingAdaptor: provider}).TotalQuota)
	}
	// 1,000 x 4 + 2,000 x 0.20 + 400 x 5 + 100 x 20 USD per million is USD 0.0084.
	const standard = 4200.0
	require.InDelta(t, standard, settle(mcpRoundUsage("", "", relaymodel.PromptCacheExcluded)), 1)
	for _, tc := range []struct {
		label  string
		rounds []*relaymodel.Usage
		want   float64
	}{
		{"equal", []*relaymodel.Usage{mcpRoundUsage("fast", "us", relaymodel.PromptCacheExcluded), mcpRoundUsage("fast", "us", relaymodel.PromptCacheExcluded)}, standard * 4.4},
		{"fast_then_standard", []*relaymodel.Usage{mcpRoundUsage("fast", "", relaymodel.PromptCacheExcluded), mcpRoundUsage("standard", "", relaymodel.PromptCacheExcluded)}, standard * 3},
		{"standard_then_fast", []*relaymodel.Usage{mcpRoundUsage("standard", "", relaymodel.PromptCacheExcluded), mcpRoundUsage("fast", "", relaymodel.PromptCacheExcluded)}, standard * 3},
		{"three_locations", []*relaymodel.Usage{mcpRoundUsage("", "us", relaymodel.PromptCacheExcluded), mcpRoundUsage("", "global", relaymodel.PromptCacheExcluded), mcpRoundUsage("fast", "us", relaymodel.PromptCacheExcluded)}, standard * 4.3},
		{"included_prompts", []*relaymodel.Usage{mcpRoundUsage("fast", "", relaymodel.PromptCacheIncluded), mcpRoundUsage("", "", relaymodel.PromptCacheIncluded)}, standard * 3},
	} {
		t.Run(tc.label, func(t *testing.T) {
			var merged *relaymodel.Usage
			prompt := 0
			for _, round := range tc.rounds {
				var err error
				prompt += round.PromptTokens
				merged, err = mergeUsage(merged, round)
				require.NoError(t, err)
			}
			charged := settle(merged)
			require.GreaterOrEqual(t, charged, tc.want-1e-6)
			require.LessOrEqual(t, charged, tc.want+float64(len(tc.rounds)))
			require.Equal(t, prompt, merged.PromptTokens, "the visible counters stay the sum of the provider's")
		})
	}
}

// TestMCPRoundsWithIncompleteReceiptsUseTheCostlierPrice proves rounds whose
// counters a separate receipt cannot state are summed at the costlier processing.
func TestMCPRoundsWithIncompleteReceiptsUseTheCostlierPrice(t *testing.T) {
	merged, err := mergeUsage(mcpRoundUsage("standard", "us", relaymodel.PromptCacheUnspecified), mcpRoundUsage("fast", "global", relaymodel.PromptCacheUnspecified))
	require.NoError(t, err)
	require.Empty(t, merged.SettlementReceipts)
	require.Equal(t, "fast", merged.Speed)
	require.Equal(t, "us", merged.InferenceGeo)

	audio := &relaymodel.Usage{PromptTokens: 10, CompletionTokens: 5, Speed: "fast", CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{AudioTokens: 5}}
	merged, err = mergeUsage(audio, &relaymodel.Usage{PromptTokens: 10, CompletionTokens: 5})
	require.NoError(t, err)
	require.Empty(t, merged.SettlementReceipts)
	require.Equal(t, "fast", merged.Speed)
}

// TestClaudeToolLoopChargesIterationsOfEveryRound runs two provider rounds through
// the native tool-search controller. An advisor call reported by the first round
// only must be charged. The client gets the counters and iterations of both rounds,
// and the last round's speed and location.
func TestClaudeToolLoopChargesIterationsOfEveryRound(t *testing.T) {
	const (
		first = `{"id":"msg-1","type":"message","role":"assistant","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"call_a","name":"probe_a","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":11,"output_tokens":7,` +
			`"iterations":[{"type":"message","input_tokens":11,"output_tokens":7},{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":100,"output_tokens":100}]}}`
		second = `{"id":"msg-2","type":"message","role":"assistant","model":"claude-sonnet-4","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7,` +
			`"speed":"standard","inference_geo":"global","iterations":[{"type":"message","input_tokens":11,"output_tokens":7}]}}`
	)
	result := clientCompatibilityClaudeLoop(t, []string{first, second}, true)
	require.Nil(t, result.err)
	require.EqualValues(t, 2, result.providerCalls)
	// Two rounds of 11 + 7 tokens at ratio 1, and 100 x 5 + 100 x 25 USD per million.
	require.InDelta(t, 36+1500, result.cost, 2)
	require.GreaterOrEqual(t, result.cost, int64(36+1500))
	require.Equal(t, "standard", result.response.Usage.Speed)
	require.Equal(t, "global", result.response.Usage.InferenceGeo)
	require.Equal(t, 22, result.response.Usage.InputTokens)
	require.Equal(t, 14, result.response.Usage.OutputTokens)
	require.JSONEq(t, `[{"type":"message","input_tokens":11,"output_tokens":7},`+
		`{"type":"advisor_message","model":"claude-opus-4-8","input_tokens":100,"output_tokens":100},`+
		`{"type":"message","input_tokens":11,"output_tokens":7}]`, string(result.response.Usage.Iterations))
}

// TestChatMCPRoundsAreChargedInFull runs gateway tools on Chat providers and checks
// the balances. The sum of the rounds must cost at least what each round costs
// alone: cached tokens outside the prompt stay outside it when another round has a
// larger prompt, every round's reported provider cost counts, a round without one
// adds its tokens at the listed price, and gateway tools are charged on top.
func TestChatMCPRoundsAreChargedInFull(t *testing.T) {
	const alias = "wire-kb.lookup"
	usage := func(prompt, cached int, extra string) string {
		return fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":100,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}%s}`, prompt, prompt+100, cached, extra)
	}
	for _, tc := range []struct {
		name    string
		channel int
		rounds  []string
		want    int64
	}{
		// Input costs 1 quota, cached input 0.1 and output 1.
		{"included", channeltype.OpenAICompatible, []string{usage(5000, 4000, ""), usage(6000, 5000, "")}, 1000 + 400 + 100 + 1000 + 500 + 100},
		{"excluded_then_large", channeltype.OpenAICompatible, []string{usage(1000, 4000, ""), usage(10000, 0, "")}, 1000 + 400 + 100 + 10000 + 100},
		{"large_then_excluded", channeltype.OpenAICompatible, []string{usage(10000, 0, ""), usage(1000, 4000, "")}, 1000 + 400 + 100 + 10000 + 100},
		{"excluded_then_cached", channeltype.OpenAICompatible, []string{usage(1000, 4000, ""), usage(5000, 4500, ""), usage(100, 0, "")}, 1000 + 400 + 100 + 5000 + 450 + 100 + 200},
		{"reported_costs", channeltype.OpenRouter, []string{usage(1000, 0, `,"cost":0.02`), usage(1000, 0, `,"cost":0.03`)}, 25000},
		{"later_cost_only", channeltype.OpenRouter, []string{usage(1000, 0, ""), usage(1000, 0, `,"cost":0.03`)}, 15000 + 1100},
		{"earlier_cost_only", channeltype.OpenRouter, []string{usage(1000, 0, `,"cost":0.03`), usage(1000, 0, "")}, 15000 + 1100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
			replies := make([]string, 0, len(tc.rounds))
			for i, counters := range tc.rounds {
				choice := `{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}`
				if i < len(tc.rounds)-1 {
					choice = fmt.Sprintf(`{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}`, i)
				}
				replies = append(replies, fmt.Sprintf(`{"id":"chat_%d","object":"chat.completion","model":"wire-chat","choices":[%s],"usage":%s}`, i, choice, counters))
			}
			admit := admitClaudeMCPAliases(alias)
			result := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: tc.name, channel: tc.channel}, format: claudeWireFormats[1], model: "wire-chat",
				members: `,"tools":[{"type":"` + alias + `"}]`, replies: replies,
				prepare: func(c *gin.Context, channel *model.Channel) {
					raw, err := json.Marshal(map[string]model.ModelConfigLocal{"wire-chat": {Ratio: 1, CompletionRatio: 1, CachedInputRatio: .1}})
					require.NoError(t, err)
					configs := string(raw)
					channel.ModelConfigs = &configs
					admit(c, channel)
				}})
			require.Nil(t, result.apiErr, "%v", result.apiErr)
			require.Len(t, result.rounds, len(tc.rounds))
			// Each gateway call between two rounds costs 700.
			tc.want += int64(700 * (len(tc.rounds) - 1))
			require.GreaterOrEqual(t, result.charged, tc.want)
			require.InDelta(t, tc.want, result.charged, 1)
		})
	}
}

// TestMCPRoundsChargeTheirRecordings merges tool rounds of a chat model that sells
// recordings by the second. Every round hears the ten seconds of the request again, so a
// round that omits its duration must not hide behind one that states it.
func TestMCPRoundsChargeTheirRecordings(t *testing.T) {
	const name = "voxtral-small-2507"
	round := func(seconds float64) *relaymodel.Usage {
		return &relaymodel.Usage{PromptTokens: 1000, CompletionTokens: 200, TotalTokens: 1200, PromptAudioSeconds: relaymodel.AudioSeconds(seconds)}
	}
	for label, tc := range map[string]struct {
		rounds []*relaymodel.Usage
		want   int64
	}{
		// 1,000 input and 200 output tokens cost 80 quota and three seconds cost 100.
		"all reported": {[]*relaymodel.Usage{round(12), round(12), round(15)}, 3*80 + 1300},
		"one reported": {[]*relaymodel.Usage{round(0), round(12), round(0)}, 3*80 + 400 + 667},
		"none":         {[]*relaymodel.Usage{round(0), round(0)}, 2*80 + 667},
	} {
		t.Run(label, func(t *testing.T) {
			var merged *relaymodel.Usage
			for _, usage := range tc.rounds {
				var err error
				merged, err = mergeUsage(merged, usage)
				require.NoError(t, err)
			}
			provider := &mistral.Adaptor{}
			require.Equal(t, tc.want, quotautil.Compute(quotautil.ComputeInput{Usage: merged, ModelName: name, ModelRatio: provider.GetModelRatio(name),
				GroupRatio: 1, PricingAdaptor: provider, RequestAudio: relaymodel.RequestAudio{Input: true, InputSeconds: 10}}).TotalQuota)
		})
	}
}

// TestMCPRoundsChargeTextBeforeASpokenReply proves that only the text of the round that
// speaks is free on qwen3.5-omni-plus, whose output costs CNY 40 per 1M tokens as text
// and CNY 213 as audio without its text
// (https://help.aliyun.com/zh/model-studio/model-pricing).
func TestMCPRoundsChargeTextBeforeASpokenReply(t *testing.T) {
	const name = "qwen3.5-omni-plus"
	written := &relaymodel.Usage{CompletionTokens: 10_000, TotalTokens: 10_000, CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{TextTokens: 10_000}}
	spoken := &relaymodel.Usage{CompletionTokens: 50_000, TotalTokens: 50_000, CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{TextTokens: 10_000, AudioTokens: 40_000}}
	for label, rounds := range map[string][]*relaymodel.Usage{"spoken last": {written, written, spoken}, "spoken first": {spoken, written, written}} {
		t.Run(label, func(t *testing.T) {
			var merged *relaymodel.Usage
			for _, usage := range rounds {
				owned := *usage
				var err error
				merged, err = mergeUsage(merged, &owned)
				require.NoError(t, err)
			}
			provider := &ali.Adaptor{}
			charged := quotautil.Compute(quotautil.ComputeInput{Usage: merged, ModelName: name, ModelRatio: provider.GetModelRatio(name), GroupRatio: 1, PricingAdaptor: provider}).TotalQuota
			cny := float64(charged) / billingratio.QuotaPerUsd * billingratio.ExchangeRateRmb
			require.InDelta(t, 0.02*40+0.04*213, cny, 0.0001)
		})
	}
}
