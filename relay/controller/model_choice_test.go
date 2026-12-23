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

// choiceRoutes serve OpenAI models on channels that forward a choice of models.
var choiceRoutes = []servedRoute{
	{"chat", "/v1/chat/completions", "chat", channeltype.OpenAICompatible},
	{"responses_as_chat", "/v1/responses", "chat", channeltype.OpenAICompatible},
	{"claude_as_chat", "/v1/messages", "chat", channeltype.OpenAICompatible},
	{"native_responses", "/v1/responses", "responses", channeltype.OpenAICompatible},
	{"claude_as_responses", "/v1/messages", "responses", channeltype.OpenAICompatible},
	{"chat_as_responses", "/v1/chat/completions", "responses", channeltype.OpenAICompatible},
}

// prepareChoice maps the caller's names "alias-*" of these tests next to "alias", and
// selects the provider's format. Parameters: c is the request and route its way.
func prepareChoice(c *gin.Context, route servedRoute) {
	if route.wire == "responses" {
		c.Set(ctxkey.Config, model.ChannelConfig{APIFormat: channeltype.OpenAICompatibleAPIFormatResponse})
	}
	mapping := map[string]string{"alias-full": "gpt-4o", "alias-mini": "gpt-4o-mini", "alias-unpriced": "unknown-model-9"}
	for name, actual := range c.GetStringMapString(ctxkey.ModelMapping) {
		mapping[name] = actual
	}
	c.Set(ctxkey.ModelMapping, mapping)
}

// TestModelChoiceIsForwardedAndPriced proves that a request which names other models
// reaches the provider with the channel's names, is funded for the dearest of them and
// costs what the model that answered costs, or the dearest when the answer does not tell.
// The amounts are those of TestServedModelPrice.
func TestModelChoiceIsForwardedAndPriced(t *testing.T) {
	for _, route := range choiceRoutes {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name, requested, fields, sent, served string
				charge                                int64
				reason                                any
			}{
				{"models_dearer_answers", "gpt-4o-mini", `"models":["alias-mini","alias-full"]`, `{"models":["gpt-4o-mini","gpt-4o"]}`, "gpt-4o-2024-08-06", 1750, nil},
				{"models_requested_answers", "gpt-4o-mini", `"models":["alias-full"],"route":"fallback"`, `{"models":["gpt-4o"],"route":"fallback"}`, "gpt-4o-mini", 105, nil},
				{"models_cheaper_answers", "gpt-4o", `"models":["alias-mini"]`, `{"models":["gpt-4o-mini"]}`, "openai/gpt-4o-mini", 105, nil},
				{"models_unnamed", "gpt-4o-mini", `"models":["alias-full"]`, `{"models":["gpt-4o"]}`, "", 1750, "model_choice_upper_bound"},
				{"models_other", "gpt-4o-mini", `"models":["alias-full"]`, `{"models":["gpt-4o"]}`, "unknown-model-9", 1750, "model_choice_upper_bound"},
				{"fallbacks_objects", "gpt-4o-mini", `"fallbacks":[{"model":"alias-full","max_tokens":9},"gpt-4o-mini"]`, `{"fallbacks":[{"model":"gpt-4o","max_tokens":9},"gpt-4o-mini"]}`, "gpt-4o", 1750, nil},
				{"gateway_options", "gpt-4o-mini", `"providerOptions":{"gateway":{"models":["alias-full"],"order":["azure"]},"openai":{"a":1}}`,
					`{"providerOptions":{"gateway":{"models":["gpt-4o"],"order":["azure"]},"openai":{"a":1}}}`, "gpt-4o", 1750, nil},
				{"requested_only", "gpt-4o-mini", `"models":["alias-mini"]`, `{"models":["gpt-4o-mini"]}`, "gpt-4o-mini", 105, nil},
				{"route_only", "gpt-4o-mini", `"route":"fallback"`, `{"route":"fallback"}`, "gpt-4o-mini", 105, nil},
				{"null", "gpt-4o-mini", `"models":null`, `{}`, "gpt-4o-mini", 105, nil},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", route.name, stream, tc.name), func(t *testing.T) {
					options := servedOptions(route, tc.requested, tc.served, ","+tc.fields, stream, false)
					options.Prepare = func(c *gin.Context) { prepareChoice(c, route) }
					run := runHostedHTTP(t, options)
					root := chatWireFields(t, run)
					var want map[string]json.RawMessage
					require.NoError(t, json.Unmarshal([]byte(tc.sent), &want))
					for field, value := range want {
						require.JSONEq(t, string(value), string(root[field]), run.Sent)
					}
					require.JSONEq(t, fmt.Sprintf("%q", tc.requested), string(root["model"]))
					require.Equal(t, tc.charge, run.Charge)
					require.Equal(t, tc.reason, run.Log.Metadata["billing_estimate_reason"], "%v", run.Log.Metadata)
				})
			}
		}
	}
}

// TestModelChoiceRefusals proves that a request cannot name a model that the token may
// not use or the channel cannot price, nor leave the choice to the provider without
// naming one. Nothing is sent and nothing is charged.
func TestModelChoiceRefusals(t *testing.T) {
	for _, route := range choiceRoutes {
		for _, tc := range []struct {
			name, fields, allowed string
			// says are parts of the message.
			says []string
		}{
			{"unpriced", `"models":["alias-full","alias-unpriced"]`, "", []string{"models", `"alias-unpriced"`, "model_configs"}},
			{"unpriced_fallback", `"fallbacks":[{"model":"unknown-model-9"}]`, "", []string{"fallbacks", `"unknown-model-9"`}},
			{"router", `"models":["auto"]`, "", []string{"models", `"auto"`}},
			{"not_allowed", `"models":["alias-full"]`, "alias,alias-mini", []string{"models", `"alias-full"`, "token"}},
			{"not_allowed_by_provider_name", `"models":["gpt-4o"]`, "alias,alias-full", []string{`"gpt-4o"`, "token"}},
			{"not_allowed_gateway", `"providerOptions":{"gateway":{"models":["alias-full"]}}`, "alias", []string{"providerOptions.gateway.models", `"alias-full"`}},
			{"not_allowed_router_subset", `"routing_config":{"models":["alias-full"]}`, "alias", []string{"routing_config.models", `"alias-full"`}},
			{"preset", `"preset":"mine"`, "", []string{"preset"}},
			{"opaque_fallbacks", `"context_window_fallbacks":[{"gpt-4o-mini":["gpt-4o"]}]`, "", []string{"context_window_fallbacks"}},
			{"no_list", `"models":"gpt-4o"`, "", []string{"models", "list"}},
			{"no_name", `"fallbacks":[{"gpt-4o-mini":["gpt-4o"]}]`, "", []string{"fallbacks", "list"}},
			{"other_spelling", `"Models":["gpt-4o"]`, "", []string{`"Models"`, `"models"`}},
		} {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				options := servedOptions(route, "gpt-4o-mini", "gpt-4o-mini", ","+tc.fields, false, false)
				options.Prepare = func(c *gin.Context) {
					prepareChoice(c, route)
					if tc.allowed != "" {
						c.Set(ctxkey.AvailableModels, tc.allowed)
					}
				}
				run := runHostedHTTP(t, options)
				require.NotNil(t, run.Err)
				require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
				for _, part := range tc.says {
					require.Contains(t, run.Err.Message, part)
				}
				require.Zero(t, run.Calls)
				require.Zero(t, run.Charge)
			})
		}
	}
}

// TestModelChoiceOfReportedCosts proves that OpenRouter, which reports what an answer
// costs, keeps a choice of models without a known price and a preset, while the token's
// permissions still apply.
func TestModelChoiceOfReportedCosts(t *testing.T) {
	for _, route := range choiceRoutes[:3] {
		route.channel = channeltype.OpenRouter
		options := servedOptions(route, "provider-model", "vendor/unknown", `,"models":["alias-unpriced"],"preset":"mine"`, false, false)
		options.Prepare = func(c *gin.Context) {
			prepareChoice(c, route)
			operatorPriced(t, map[string]float64{"provider-model": 1})(c)
		}
		options.Response = strings.Replace(options.Response, `"total_tokens":1100`, `"total_tokens":1100,"cost":0.05`, 1)
		run := runHostedHTTP(t, options)
		root := chatWireFields(t, run)
		require.JSONEq(t, `["unknown-model-9"]`, string(root["models"]))
		require.JSONEq(t, `"mine"`, string(root["preset"]))
		require.EqualValues(t, 25_000, run.Charge, "USD 0.05 as reported")

		options.Prepare = func(c *gin.Context) {
			prepareChoice(c, route)
			c.Set(ctxkey.AvailableModels, "alias")
		}
		run = runHostedHTTP(t, options)
		require.NotNil(t, run.Err, route.name)
		require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
		require.Contains(t, run.Err.Message, "alias-unpriced")
		require.Zero(t, run.Calls)
	}
}
