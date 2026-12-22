package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// choiceFormat returns the caller format of a route for runClaudeWire. Parameters: path is
// the caller's endpoint.
func choiceFormat(t *testing.T, path string) claudeWireFormat {
	t.Helper()
	for _, format := range claudeWireFormats {
		if format.path == path {
			return format
		}
	}
	require.FailNow(t, "unknown path", path)
	return claudeWireFormat{}
}

// TestModelChoiceReservation proves that the hold covers the dearest model that a request
// names before anything is sent. Its 2000 output tokens cost 600 on gpt-4o-mini and 10000
// on gpt-4o.
func TestModelChoiceReservation(t *testing.T) {
	for _, route := range choiceRoutes {
		t.Run(route.name, func(t *testing.T) {
			run := func(members string) claudeWireResult {
				reply, _ := servedAnswer(route.wire, "gpt-4o-mini", false)
				result := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: "compatible", channel: route.channel}, format: choiceFormat(t, route.path),
					model: "gpt-4o-mini", members: members, replies: []string{reply}, prepare: func(c *gin.Context, _ *model.Channel) { prepareChoice(c, route) }})
				require.Nil(t, result.apiErr, fmt.Sprint(result.apiErr))
				require.EqualValues(t, 105, result.charged)
				return result
			}
			plain, chosen := run(""), run(`,"models":["alias-full"]`)
			require.GreaterOrEqual(t, plain.held, int64(600))
			require.Less(t, plain.held, int64(1000))
			require.GreaterOrEqual(t, chosen.held, int64(10_000))
			require.Less(t, chosen.held, int64(11_000))
		})
	}
}

// TestModelChoiceInToolRounds proves that a gateway tool loop sends the choice of models
// in each round, holds the dearest and prices each round by its answer. The tool costs 700.
func TestModelChoiceInToolRounds(t *testing.T) {
	const counted = `{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`
	answer := func(round int, served, call string) string {
		return strings.Replace(chatMCPReply(round, call, counted), "wire-chat", served, 1)
	}
	for _, format := range claudeWireFormats {
		t.Run(format.name, func(t *testing.T) {
			registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup", price: model.ToolPricingLocal{QuotaPerCall: 700}})
			tools := `,"tools":[{"type":"wire-kb.lookup"}]`
			if format.name == claudeWireFormats[0].name {
				tools = `,"tools":[{"type":"wire-kb.lookup","name":"lookup"}]`
			}
			admit := admitClaudeMCPAliases("wire-kb.lookup")
			run := func(fields string, replies ...string) claudeWireResult {
				return runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: "chat", channel: channeltype.OpenAICompatible}, format: format,
					model: "gpt-4o-mini", members: tools + fields, replies: replies, prepare: func(c *gin.Context, channel *model.Channel) {
						admit(c, channel)
						prepareChoice(c, choiceRoutes[0])
					}})
			}
			result := run(`,"models":["alias-full"]`, answer(1, "gpt-4o", "lookup"), answer(2, "", "lookup"), answer(3, "gpt-4o-mini", ""))
			require.Nil(t, result.apiErr, "%+v", result.apiErr)
			require.EqualValues(t, 3, result.calls, "%s", result.client)
			for index, round := range result.rounds {
				var root map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(round.body, &root))
				require.JSONEq(t, `["gpt-4o"]`, string(root["models"]), "round %d", index+1)
				require.GreaterOrEqual(t, round.held, int64(10_000*(index+1)), "each round holds the dearest model's output")
			}
			require.EqualValues(t, 1750+700+1750+700+105, result.charged, "an answer that names no model costs the dearest one")

			refused := run(`,"models":["alias-unpriced"]`, answer(1, "gpt-4o", ""))
			require.NotNil(t, refused.apiErr)
			require.Equal(t, http.StatusBadRequest, refused.apiErr.StatusCode)
			require.Contains(t, refused.apiErr.Message, "alias-unpriced")
			require.Empty(t, refused.rounds)
			require.Zero(t, refused.charged)
		})
	}
}

// TestClaudeFallbackModels proves the same rule for Anthropic's own list of fallback
// models: it is sent with the channel's names, held and priced, and refused when the token
// or the channel does not have a model. "default" names no model and is sent as it is.
func TestClaudeFallbackModels(t *testing.T) {
	for name, tc := range map[string]struct {
		fallbacks, sent, served, allowed string
		charge                           int64
		refuses                          string
	}{
		"fallback_answers":  {`[{"model":"alias-opus","max_tokens":900}]`, `[{"model":"claude-opus-4-1","max_tokens":900}]`, "claude-opus-4-1", "", 11_250, ""},
		"requested_answers": {`[{"model":"alias-opus"}]`, `[{"model":"claude-opus-4-1"}]`, "claude-haiku-4-5-20251001", "alias,alias-opus", 750, ""},
		"default":           {`"default"`, `"default"`, "claude-opus-4-1", "alias", 11_250, ""},
		"unpriced":          {`[{"model":"alias-unpriced"}]`, "", "", "", 0, "alias-unpriced"},
		"not_allowed":       {`[{"model":"alias-opus"}]`, "", "", "alias", 0, "alias-opus"},
		"no_model":          {`[{"max_tokens":9}]`, "", "", "", 0, "fallbacks"},
	} {
		t.Run(name, func(t *testing.T) {
			reply, _ := servedAnswer("claude", tc.served, false)
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: claudeWireFormats[0], model: "claude-haiku-4-5",
				members: `,"fallbacks":` + tc.fallbacks, replies: []string{reply}, prepare: func(c *gin.Context, _ *model.Channel) {
					prepareChoice(c, choiceRoutes[2])
					mapping := c.GetStringMapString(ctxkey.ModelMapping)
					mapping["alias-opus"] = "claude-opus-4-1"
					c.Set(ctxkey.ModelMapping, mapping)
					if tc.allowed != "" {
						c.Set(ctxkey.AvailableModels, tc.allowed)
					}
				}})
			require.Equal(t, tc.charge, run.charged)
			if tc.refuses != "" {
				require.NotNil(t, run.apiErr)
				require.Equal(t, http.StatusBadRequest, run.apiErr.StatusCode)
				require.Contains(t, run.apiErr.Message, tc.refuses)
				require.Empty(t, run.rounds)
				return
			}
			require.Nil(t, run.apiErr, fmt.Sprint(run.apiErr))
			var root map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(run.body, &root))
			require.JSONEq(t, tc.sent, string(root["fallbacks"]))
			// 2000 output tokens cost 5000 on Claude Haiku 4.5, and 900 of them 33750 or 2000
			// of them 75000 on Claude Opus 4.1. "default" does not say what to hold.
			held := map[string]int64{"fallback_answers": 5000 + 33_750, "requested_answers": 5000 + 75_000, "default": 5000}[name]
			require.GreaterOrEqual(t, run.held, held)
		})
	}
}

// TestUnpricedRouters proves that a name which lets the provider choose any model is
// refused until the operator prices it, on each channel whose provider has one, and that
// the operator's price is then the least a request costs.
func TestUnpricedRouters(t *testing.T) {
	for name, tc := range map[string]struct {
		channel int
		model   string
		// served is a dear model of the provider and charge its price for 1000 prompt
		// and 100 completion tokens.
		served string
		charge int64
	}{
		"azure":             {channeltype.Azure, "model-router", "gpt-4o-2024-08-06", 1750},
		"azure_version":     {channeltype.Azure, "model-router-2025-11-18", "gpt-4o-2024-08-06", 1750},
		"azure_auto":        {channeltype.Azure, "auto", "gpt-4o-2024-08-06", 1750},
		"compatible":        {channeltype.OpenAICompatible, "auto", "gpt-4o", 1750},
		"compatible_vendor": {channeltype.OpenAICompatible, "cloudflare/auto", "gpt-4o", 1750},
		"bailian":           {channeltype.AliBailian, "auto-model-abcd1234", "", 0},
		"fireworks":         {channeltype.Fireworks, "auto", "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			options := servedOptions(servedRoute{path: "/v1/chat/completions", wire: "chat", channel: tc.channel}, tc.model, tc.served, "", false, false)
			run := runHostedHTTP(t, options)
			require.NotNil(t, run.Err)
			require.Contains(t, run.Err.Message, fmt.Sprintf("model %q requires explicit positive input and output pricing in channel model_configs", tc.model))
			require.Zero(t, run.Calls)
			require.Zero(t, run.Charge)

			options.Prepare = operatorPriced(t, map[string]float64{tc.model: 1})
			run = runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.Equal(t, max(tc.charge, 1100), run.Charge)
			options.Prepare = operatorPriced(t, map[string]float64{tc.model: 40})
			run = runHostedHTTP(t, options)
			require.Nil(t, run.Err, fmt.Sprint(run.Err))
			require.EqualValues(t, 44_000, run.Charge)
		})
	}
}

// TestArkEndpointCostsTheServedModel proves that an Ark endpoint stays usable without a
// price of its own and costs the dearer of its price here and the price of the model that
// Ark names. An endpoint without a price costs 1375 (USD 2.5 per million tokens) for 1000 prompt and
// 100 completion tokens, GLM-5.4 (8/28 CNY) 772 and Kimi K3.1 Pro (13/68 CNY) 1415.
func TestArkEndpointCostsTheServedModel(t *testing.T) {
	const endpoint = "ep-20261201120000-abcde"
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for served, tc := range map[string]struct {
			charge int64
			priced map[string]float64
		}{
			endpoint:               {1375, nil},
			"glm-5-4-261123":       {1375, nil},
			"kimi-k3-1-pro-261024": {1415, nil},
			"kimi-k3-1-pro-270101": {1415, map[string]float64{endpoint: 1}},
			"glm-5-2-260617":       {2200, map[string]float64{endpoint: 2}},
		} {
			t.Run(path+"/"+served, func(t *testing.T) {
				options := servedOptions(servedRoute{path: path, wire: "chat", channel: channeltype.Doubao}, endpoint, served, "", false, false)
				if tc.priced != nil {
					options.Prepare = operatorPriced(t, tc.priced)
				}
				run := runHostedHTTP(t, options)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.Equal(t, tc.charge, run.Charge)
				require.Equal(t, endpoint, run.Log.ModelName)
			})
		}
	}
}
