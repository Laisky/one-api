package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// requireSentTier asserts the service_tier member the provider received.
// Parameters: t is the test, got the relayed request and tier the expected value,
// empty when none may be sent.
func requireSentTier(t *testing.T, got serviceTierOutcome, tier string) {
	t.Helper()
	if tier == "" {
		require.NotContains(t, got.sent, "service_tier")
		return
	}
	require.JSONEq(t, `"`+tier+`"`, string(got.sent["service_tier"]))
}

// TestCompatibleProviderServiceTiers relays processing tiers through third-party
// providers. The caller's tier always reaches the provider unchanged. The receipt
// decides the price; without a reported tier the requested one is charged and the
// log states that the charge is an estimate. A tier the channel does not price costs
// OpenAI's published multiple for the same model, or its highest one.
// Every request costs 1,500 quota at the channel's standard price.
func TestCompatibleProviderServiceTiers(t *testing.T) {
	const standard = int64(1_500)
	tiers := func(prices map[string]float64) map[string]model.ServiceTierPricingLocal {
		out := map[string]model.ServiceTierPricingLocal{}
		for name, multiplier := range prices {
			out[name] = model.ServiceTierPricingLocal{Multiplier: multiplier}
		}
		return out
	}
	for _, tc := range []struct {
		name, model, tier, reported string
		channel                     int
		prices                      map[string]float64
		charge                      int64
		estimated                   bool
	}{
		{name: "omitted", model: "gpt-6-sol", charge: standard},
		{name: "standard", model: "gpt-6-sol", tier: "default", reported: "default", charge: standard},
		{name: "fast", model: "gpt-6-sol", tier: "fast", reported: "fast", charge: 2 * standard, estimated: true},
		{name: "fast downgraded", model: "gpt-6-sol", tier: "fast", reported: "default", charge: standard},
		{name: "fast without a report", model: "gpt-6-sol", tier: "fast", charge: 2 * standard, estimated: true},
		{name: "caller's spelling", model: "gpt-6-sol", tier: "Priority", reported: "priority", charge: 2 * standard, estimated: true},
		{name: "vendor prefix", model: "openai/gpt-6-sol", tier: "fast", charge: 2 * standard, estimated: true},
		{name: "same model at another multiple", model: "gpt-5.5", tier: "fast", charge: standard * 5 / 2, estimated: true},
		{name: "model OpenAI does not serve", model: "glm-next", tier: "priority", charge: standard * 5 / 2, estimated: true},
		{name: "ultrafast OpenAI does not sell for the model", model: "gpt-6-sol", tier: "ultrafast", charge: 6 * standard, estimated: true},
		{name: "paid tier nobody requested", model: "gpt-6-sol", reported: "priority", charge: 2 * standard, estimated: true},
		{name: "upgraded", model: "gpt-6-sol", tier: "default", reported: "priority", charge: 2 * standard, estimated: true},
		{name: "unconfirmed discount", model: "gpt-6-sol", tier: "flex", reported: "flex", charge: standard},
		{name: "auto without a report", model: "gpt-6-sol", tier: "auto", charge: standard},
		{name: "auto upgraded", model: "gpt-6-sol", tier: "auto", reported: "priority", charge: 2 * standard, estimated: true},
		{name: "provider's own standard name", model: "glm-next", reported: "on_demand", channel: channeltype.Groq, charge: standard},
		{name: "dedicated adaptor", model: "glm-next", tier: "priority", channel: channeltype.Groq, charge: standard * 5 / 2, estimated: true},
		{name: "dedicated adaptor downgraded", model: "glm-next", tier: "priority", reported: "default", channel: channeltype.Groq, charge: standard},
		{name: "dedicated adaptor upgraded", model: "glm-next", reported: "priority", channel: channeltype.Groq, charge: standard * 5 / 2, estimated: true},
		{name: "operator price", model: "gpt-6-sol", tier: "fast", reported: "fast", prices: map[string]float64{"fast": 1.4}, charge: standard * 14 / 10},
		{name: "operator price without a report", model: "gpt-6-sol", tier: "fast", prices: map[string]float64{"fast": 1.4}, charge: standard * 14 / 10, estimated: true},
		{name: "operator price downgraded", model: "gpt-6-sol", tier: "fast", reported: "default", prices: map[string]float64{"fast": 1.4}, charge: standard},
		{name: "operator without an extra charge", model: "gpt-6-sol", tier: "priority", prices: map[string]float64{"priority": 1}, charge: standard},
		{name: "operator discount", model: "gpt-6-sol", tier: "flex", reported: "flex", prices: map[string]float64{"flex": 0.5}, charge: standard / 2},
		{name: "operator prices another tier", model: "gpt-6-sol", tier: "ultrafast", prices: map[string]float64{"priority": 1}, charge: 6 * standard, estimated: true},
		{name: "claude capacity commitment", model: "claude-sonnet-5-6", reported: "priority", charge: standard},
		{name: "claude requested tier", model: "claude-sonnet-5-6", tier: "priority", reported: "priority", charge: standard * 5 / 2, estimated: true},
	} {
		if tc.channel == 0 {
			tc.channel = channeltype.OpenAICompatible
		}
		configs := map[string]model.ModelConfigLocal{tc.model: {Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 5, ServiceTiers: tiers(tc.prices)}}
		for _, protocol := range []string{"chat", "chat stream", "responses", "responses stream", "native responses", "native responses stream", "messages", "messages stream"} {
			if strings.HasPrefix(protocol, "messages") && tc.tier != "" {
				continue // a Claude request has no OpenAI service tier
			}
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				client, stream := strings.CutSuffix(protocol, " stream")
				client, native := strings.CutPrefix(client, "native ")
				format := ""
				if native {
					if tc.channel != channeltype.OpenAICompatible {
						t.Skip("only this channel type can select the upstream format")
					}
					format = channeltype.OpenAICompatibleAPIFormatResponse
				}
				got := runServiceTierRelay(t, serviceTierRelay{protocol: client, stream: stream, model: tc.model, apiFormat: format,
					extra: serviceTierExtra(tc.tier), reported: tc.reported, channel: tc.channel, configs: configs})
				require.Nil(t, got.apiErr)
				require.EqualValues(t, 1, got.calls)
				require.Equal(t, native, strings.HasSuffix(got.path, "/responses"), got.path)
				requireSentTier(t, got, tc.tier)
				require.Equal(t, tc.charge, got.charge)
				require.Equal(t, tc.charge, got.logged)
				require.Equal(t, tc.estimated, got.metadata["billing_estimated"] == true, "metadata %v", got.metadata)
				if tc.estimated {
					require.Equal(t, "service_tier_price_unconfirmed", got.metadata["billing_estimate_reason"])
				}
			})
		}
	}
}

// TestCompatibleProviderReservesRequestedTier proves that a compatible provider's
// tier is funded before dispatch at the price it can settle at.
func TestCompatibleProviderReservesRequestedTier(t *testing.T) {
	configs := map[string]model.ModelConfigLocal{"glm-next": {Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 5}}
	for _, protocol := range []string{"chat", "responses"} {
		t.Run(protocol, func(t *testing.T) {
			relay := func(tier string, balance int64) serviceTierOutcome {
				return runServiceTierRelay(t, serviceTierRelay{protocol: protocol, model: "glm-next", extra: serviceTierExtra(tier),
					reported: "default", channel: channeltype.OpenAICompatible, configs: configs, balance: balance})
			}
			held := relay("", 0).held
			require.Positive(t, held)
			for tier, multiple := range map[string]float64{"fast": 2.5, "ultrafast": 6, "flex": 1, "default": 1} {
				require.InDelta(t, float64(held)*multiple, float64(relay(tier, 0).held), 6, tier)
			}
			refused := relay("ultrafast", 3*held)
			require.NotNil(t, refused.apiErr)
			require.Equal(t, http.StatusForbidden, refused.apiErr.StatusCode, refused.apiErr.Message)
			require.Zero(t, refused.calls)
		})
	}
}

// TestCompatibleEndpointsWithoutTiers proves that endpoints for which OpenAI sells no
// processing tier follow the same rule on a compatible provider, and still refuse the
// tier on OpenAI's own channel.
func TestCompatibleEndpointsWithoutTiers(t *testing.T) {
	for _, endpoint := range regionalEndpoints() {
		if endpoint.name != "completions" && endpoint.name != "embeddings" && endpoint.name != "moderations" {
			continue
		}
		relay := func(channel int, tier, reported string) (*relaymodel.ErrorWithStatusCode, string, float64) {
			const balance = int64(500_000_000)
			xaiVideoSetup(t, balance, false)
			sent := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload, _ := io.ReadAll(r.Body)
				sent <- string(payload)
				w.Header().Set("Content-Type", endpoint.contentType)
				_, _ = io.WriteString(w, strings.Replace(endpoint.response, "{", "{"+reported, 1))
			}))
			t.Cleanup(upstream.Close)
			body := strings.Replace(endpoint.body, "{", "{"+tier, 1)
			c, _, requestID := protocolContext(t, channel, endpoint.model, endpoint.path, body, upstream.URL, balance, 1, false, endpoint.config)
			clearNativeSettledLedger(t, requestID)
			apiErr := endpoint.relay(c)
			drainCriticalTasks(t)
			payload := ""
			select {
			case payload = <-sent:
			default:
			}
			return apiErr, payload, float64(balance - reloadUserQuota(t))
		}
		const fast, isFast, isStandard = `"service_tier":"fast",`, `"service_tier":"priority",`, `"service_tier":"default",`
		t.Run(endpoint.name, func(t *testing.T) {
			_, _, standard := relay(channeltype.OpenAICompatible, "", "")
			require.Greater(t, standard, 100.0)
			for _, tc := range []struct {
				name, tier, reported string
				multiple             float64
			}{
				{"unconfirmed", fast, "", 2.5}, {"confirmed", fast, isFast, 2.5}, {"downgraded", fast, isStandard, 1}, {"unrequested", "", isFast, 2.5},
			} {
				if endpoint.name == "moderations" && (tc.multiple == 1 || tc.tier == "") {
					continue // without a usage receipt the reservation settles the request
				}
				apiErr, sent, charge := relay(channeltype.OpenAICompatible, tc.tier, tc.reported)
				require.Nil(t, apiErr, tc.name)
				require.Equal(t, tc.tier != "", strings.Contains(sent, `"service_tier":"fast"`), tc.name)
				require.InDelta(t, standard*tc.multiple, charge, 3, tc.name)
			}
			apiErr, sent, charge := relay(channeltype.OpenAI, fast, "")
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			require.Empty(t, sent)
			require.Zero(t, charge)
		})
	}
}

// TestCompatibleToolRoundsKeepTheirOwnTier runs the provider rounds of a gateway tool
// loop through a third-party provider that reports a different tier each time. Every
// round costs its own tier, and rounds whose receipts cannot be kept apart cost the
// dearer one.
func TestCompatibleToolRoundsKeepTheirOwnTier(t *testing.T) {
	const standard = 1_500
	round := func(tier, usage string) string {
		return `{"id":"c","object":"chat.completion","model":"m"` + tier + `,"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ack"}}],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100` + usage + `}}`
	}
	const paid, plain, cached = `,"service_tier":"priority"`, `,"service_tier":"default"`, `,"prompt_tokens_details":{"cached_tokens":10}`
	for _, tc := range []struct {
		name, tier string
		rounds     []string
		charge     float64
	}{
		{"requested", "priority", []string{round(paid, ""), round(plain, ""), round("", "")}, standard * (2.5 + 1 + 2.5)},
		{"not requested", "", []string{round(plain, ""), round(paid, ""), round("", "")}, standard * (1 + 2.5 + 1)},
		{"merged counters", "", []string{round(plain, cached), round(paid, cached)}, standard * 2 * 2.5},
		{"merged counters, one round unreported", "priority", []string{round("", cached), round(plain, cached)}, standard * 2 * 2.5},
		{"merged counters, last round unreported", "priority", []string{round(plain, cached), round("", cached)}, standard * 2 * 2.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var accumulated *relaymodel.Usage
			c, _, _ := protocolContext(t, channeltype.OpenAICompatible, "glm-next", "/v1/chat/completions", `{"model":"alias"}`, "https://provider.example", 1_000_000, 1, false,
				&model.ModelConfigLocal{Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 5})
			info := metalib.GetByContext(c)
			info.OriginModelName, info.ActualModelName = "alias", "glm-next"
			provider := resolvePricingAdaptor(info)
			provider.Init(info)
			for _, body := range tc.rounds {
				loopbackProvider(t, "application/json", body)
				request := &relaymodel.GeneralOpenAIRequest{Model: "glm-next", Messages: []relaymodel.Message{{Role: "user", Content: "hi"}}}
				if tc.tier != "" {
					request.ServiceTier = &tc.tier
				}
				_, usage, apiErr := doChatRequestOnce(c, info, provider, request)
				require.Nil(t, apiErr)
				require.Equal(t, tc.tier, info.ServiceTier)
				merged, err := mergeUsage(accumulated, usage)
				require.NoError(t, err)
				accumulated = merged
			}
			result := quotautil.Compute(quotautil.ComputeInput{Usage: accumulated, ModelName: "glm-next", ModelRatio: 2 * ratio.MilliTokensUsd, GroupRatio: 1,
				PricingAdaptor: provider, ServiceTier: info.ServiceTier, RequestTime: info.StartTime,
				ChannelModelConfigs: map[string]model.ModelConfigLocal{"glm-next": {Ratio: 2 * ratio.MilliTokensUsd, CompletionRatio: 5}}})
			require.InDelta(t, tc.charge, result.TotalQuota, 1)
			require.NotEmpty(t, result.UpperBoundReason)
		})
	}
}
