package controller

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/pricing"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// TestFlatCacheReadAdmissionAndSettlement observes the durable hold before
// either relay dispatches, and the exact refund after a smaller real receipt.
func TestFlatCacheReadAdmissionAndSettlement(t *testing.T) {
	const name = "flat-cache-read-fixture"
	const output = 20
	const buffer = 500
	previousBuffer := config.PreConsumedQuota
	config.PreConsumedQuota = buffer
	t.Cleanup(func() { config.PreConsumedQuota = previousBuffer })

	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		t.Run(path, func(t *testing.T) {
			for _, scenario := range []struct {
				name                  string
				normal, cached, group float64
			}{
				{name: "higher", normal: 1, cached: 3, group: 1},
				{name: "lower", normal: 1, cached: 0.5, group: 1},
				{name: "equal", normal: 1, cached: 1, group: 1},
				{name: "unspecified", normal: 1, group: 1},
				{name: "free_cache", normal: 1, cached: -1, group: 1},
				{name: "channel_override", normal: 2, cached: 4, group: 1.5},
				{name: "free_group", normal: 1, cached: 3, group: 0},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					const balance int64 = 100_000
					native := path == "/v1/responses"
					prompt := strings.Repeat("input ", 1200)
					fields := map[string]any{"model": "alias"}
					if native {
						fields["input"], fields["max_output_tokens"], fields["store"] = prompt, output, false
					} else {
						fields["messages"] = []map[string]string{{"role": "user", "content": prompt}}
						fields["max_completion_tokens"] = output
					}
					payload, err := json.Marshal(fields)
					require.NoError(t, err)
					xaiVideoSetup(t, balance, false)
					var calls atomic.Int32
					heldAtDispatch := make(chan int64, 2)
					provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						calls.Add(1)
						if r.URL.Path != path {
							http.Error(w, "wrong protocol: "+r.URL.Path, http.StatusBadRequest)
							return
						}
						var user model.User
						if err := model.DB.First(&user, fallbackUserID).Error; err != nil {
							http.Error(w, "quota fixture read failed", http.StatusInternalServerError)
							return
						}
						heldAtDispatch <- balance - user.Quota
						w.Header().Set("Content-Type", "application/json")
						if native {
							_, _ = fmt.Fprintf(w, `{"id":"resp_cache_flat","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"done","annotations":[]}]}],"usage":{"input_tokens":8,"input_tokens_details":{"cached_tokens":2},"output_tokens":2,"total_tokens":10}}`, name)
							return
						}
						_, _ = fmt.Fprintf(w, `{"id":"chatcmpl-cache-flat","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens":2,"total_tokens":10}}`, name)
					}))
					t.Cleanup(provider.Close)
					oldClient := client.HTTPClient
					client.HTTPClient = provider.Client()
					t.Cleanup(func() { client.HTTPClient = oldClient })
					local := &model.ModelConfigLocal{Ratio: scenario.normal, CachedInputRatio: scenario.cached, CompletionRatio: 2}
					invoke := func(balance int64) (int, *int64, string) {
						c, _, id := protocolContext(t, channeltype.OpenAICompatible, name, path, string(payload), provider.URL, balance, scenario.group, false, local)
						if native {
							c.Set(ctxkey.Config, model.ChannelConfig{APIFormat: channeltype.OpenAICompatibleAPIFormatResponse})
							if apiErr := RelayResponseAPIHelper(c); apiErr != nil {
								return apiErr.StatusCode, nil, apiErr.Message
							}
						} else if apiErr := RelayTextHelper(c); apiErr != nil {
							return apiErr.StatusCode, nil, apiErr.Message
						}
						meta := metalib.GetByContext(c)
						require.NotNil(t, meta)
						promptTokens := int64(meta.PromptTokens)
						return http.StatusOK, &promptTokens, id
					}
					status, promptCount, id := invoke(balance)
					require.Equal(t, http.StatusOK, status, id)
					require.EqualValues(t, 1, calls.Load())
					require.NotNil(t, promptCount)
					require.Greater(t, *promptCount, int64(buffer))
					var held int64
					select {
					case held = <-heldAtDispatch:
					default:
						t.Fatal("upstream did not observe the durable hold")
					}
					drainCriticalTasks(t)
					normalRate := scenario.normal * scenario.group
					cachedRate := scenario.cached * scenario.group
					promptCost := float64(*promptCount) * max(normalRate, cachedRate)
					legacyCost := float64(*promptCount) * normalRate
					if !native {
						promptCost += buffer * normalRate
						legacyCost += buffer * normalRate
					}
					outputCost := output * normalRate * 2
					wantHeld := int64(promptCost + outputCost)
					// With the real buffer included, the high-rate cases still
					// exceed the legacy estimate even ignoring the extra allowance.
					if scenario.cached > scenario.normal && scenario.group > 0 {
						require.Greater(t, int64(float64(*promptCount)*cachedRate+outputCost), int64(legacyCost+outputCost))
					}
					t.Run("reserve_and_refund", func(t *testing.T) {
						require.Equal(t, wantHeld, held, "hold at actual upstream dispatch")
						usedCachedRate := cachedRate
						if scenario.cached == 0 {
							usedCachedRate = normalRate
						} else if scenario.cached < 0 {
							usedCachedRate = 0
						}
						charge := int64(6*normalRate + 2*usedCachedRate + 2*normalRate*2)
						require.Equal(t, balance-charge, reloadUserQuota(t))
						var token model.Token
						require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
						require.Equal(t, balance-charge, token.RemainQuota)
						require.Equal(t, charge, consumeLogQuota(t, id))
					})
					if scenario.name == "higher" {
						t.Run("reject_before_dispatch", func(t *testing.T) {
							low := wantHeld - 1
							require.GreaterOrEqual(t, low, int64(legacyCost+outputCost))
							xaiVideoSetup(t, low, false)
							status, _, detail := invoke(low)
							drainCriticalTasks(t)
							require.Equal(t, http.StatusForbidden, status, detail)
							require.EqualValues(t, 1, calls.Load(), "the low-balance request must never reach the provider")
							require.Equal(t, low, reloadUserQuota(t))
						})
					}
				})
			}
		})
	}
}

// TestFlatCacheReadAdmissionUsesEffectiveCatalog checks the actual discounted
// catalog tariff, a synthetic premium override beyond the default Chat buffer,
// and a catalog-free model with a nonzero group ratio.
func TestFlatCacheReadAdmissionUsesEffectiveCatalog(t *testing.T) {
	const deepseek = "~deepseek/deepseek-pro-latest"
	const free = "openai/gpt-oss-120b:free"
	const promptTokens = 80_000
	const balance int64 = 100_000
	oldBuffer := config.PreConsumedQuota
	config.PreConsumedQuota = 500
	t.Cleanup(func() { config.PreConsumedQuota = oldBuffer })
	for _, tc := range []struct {
		name, modelName string
		override        *model.ModelConfigLocal
	}{
		{name: "catalog_discount", modelName: deepseek},
		{name: "channel_premium", modelName: deepseek,
			override: &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 2, CachedInputRatio: 1}},
		{name: "channel_disables_cache_charge", modelName: deepseek,
			override: &model.ModelConfigLocal{Ratio: 0.5, CompletionRatio: 2, CachedInputRatio: -1}},
		{name: "catalog_free", modelName: free},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, api := range []string{"chat", "responses"} {
				t.Run(api, func(t *testing.T) {
					xaiVideoSetup(t, balance, false)
					c, _, _ := protocolContext(t, channeltype.OpenRouter, tc.modelName, "/v1/responses", "{}", "", balance, 1, false, tc.override)
					meta := metalib.GetByContext(c)
					meta.OriginModelName, meta.ActualModelName = tc.modelName, tc.modelName
					provider := resolvePricingAdaptor(meta)
					rates, completions := getChannelRatios(c)
					configs := getChannelModelConfigs(c)
					cfg, found := pricing.ResolveModelConfigRatioOnly(tc.modelName, configs, provider, meta.StartTime)
					require.True(t, found)
					require.Empty(t, cfg.Tiers)
					require.False(t, promptCacheContractFor(meta, tc.modelName).meteredAutomaticWrites())
					normal := pricing.ResolveModelRatioAt(tc.modelName, configs, rates, provider, meta.StartTime)
					output := pricing.ResolveCompletionRatioAt(tc.modelName, configs, completions, provider, meta.StartTime)
					usage := &relaymodel.Usage{PromptTokens: promptTokens, PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: promptTokens}}
					settled := quotautil.Compute(quotautil.ComputeInput{Usage: usage, ModelName: tc.modelName, ModelRatio: normal,
						ChannelModelRatio: rates, ChannelCompletionRatio: completions, ChannelModelConfigs: configs, GroupRatio: 1,
						PricingAdaptor: provider, RequestTime: meta.StartTime}).TotalQuota
					buffer := int64(0)
					if api == "chat" {
						buffer = config.PreConsumedQuota
					}
					legacy := int64(float64(promptTokens+buffer) * normal)
					want := legacy
					switch tc.name {
					case "catalog_discount":
						require.Less(t, settled, legacy, "the current catalog offers a cache discount")
					case "channel_premium":
						require.Greater(t, settled, legacy, "the actual cached rate defeats even the normal Chat buffer")
						want = int64(math.Ceil(promptTokens*cfg.CachedInputRatio + float64(buffer)*normal))
					case "channel_disables_cache_charge":
						require.Equal(t, 0.5, normal)
						require.Equal(t, -1.0, cfg.CachedInputRatio)
					case "catalog_free":
						require.Zero(t, normal)
						require.Zero(t, settled)
					}
					var held int64
					if api == "chat" {
						req := &relaymodel.GeneralOpenAIRequest{Model: tc.modelName}
						var err *relaymodel.ErrorWithStatusCode
						held, err = preConsumeQuota(c, req, &relaymodel.Usage{PromptTokens: promptTokens}, attemptPrices{modelRatio: normal, completionRatio: output, groupRatio: 1, channelModelRatio: rates, channelCompletionRatio: completions, configs: configs}, meta)
						require.Nil(t, err)
					} else {
						req := &openai.ResponseAPIRequest{Model: tc.modelName}
						var err *relaymodel.ErrorWithStatusCode
						held, err = preConsumeResponseAPIQuota(c, req, promptTokens, normal, normal*output, false, meta, nil)
						require.Nil(t, err)
					}
					require.Equal(t, want, held)
					require.Equal(t, balance-held, reloadUserQuota(t))
				})
			}
		})
	}
}
