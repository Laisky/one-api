package controller

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// serviceTierExtra renders the service_tier member of a client body.
// Parameters: tier is the requested value, empty to omit it.
func serviceTierExtra(tier string) string {
	if tier == "" {
		return ""
	}
	return `"service_tier":"` + tier + `"`
}

// TestServiceTierRelayPriceComposition checks the exact charge when a processing
// tier meets a dated price change, a group ratio, a channel price, a time window,
// a regional endpoint or a 12-hour cache write. Every request reports 1,000 input
// and 100 output tokens unless its usage says otherwise.
func TestServiceTierRelayPriceComposition(t *testing.T) {
	m := ratio.MilliTokensUsd
	ultrafast := int64(3)
	if !time.Now().Before(time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)) {
		ultrafast = 6
	}
	always := []model.ClockRangeLocal{{Start: "00:00", End: "00:00"}}
	dated := func(change string) map[string]model.ModelConfigLocal {
		return map[string]model.ModelConfigLocal{"gpt-6.2-sol": {Ratio: 2 * m, CompletionRatio: 5,
			ServiceTiers: map[string]model.ServiceTierPricingLocal{"ultrafast": {Multiplier: 3, ChangesAt: change, ChangedMultiplier: 6}}}}
	}
	const written = `{"input_tokens":1000,"output_tokens":100,"total_tokens":1100,"input_tokens_details":{"cached_tokens":200,"cache_write_tokens":400,"cache_write_tokens_details":{"ttl_30m_tokens":100,"ttl_12h_tokens":300}}}`
	for _, tc := range []struct {
		name   string
		relay  serviceTierRelay
		charge int64
		// factor is the logged processing multiplier.
		factor float64
	}{
		{"ultrafast at today's price", serviceTierRelay{protocol: "responses", model: "gpt-6.2-sol", extra: serviceTierExtra("ultrafast"), reported: "ultrafast"}, 1_500 * ultrafast, float64(ultrafast)},
		{"ultrafast from chat", serviceTierRelay{protocol: "chat", model: "gpt-6.2-sol", extra: serviceTierExtra("ultrafast"), reported: "ultrafast"}, 1_500 * ultrafast, float64(ultrafast)},
		{"ultrafast stream", serviceTierRelay{protocol: "responses", model: "gpt-6.2-sol", extra: serviceTierExtra("ultrafast"), reported: "ultrafast", stream: true}, 1_500 * ultrafast, float64(ultrafast)},
		{"before a scheduled change", serviceTierRelay{protocol: "responses", model: "gpt-6.2-sol", extra: serviceTierExtra("ultrafast"), reported: "ultrafast", configs: dated("2099-01-01T00:00:00Z")}, 4_500, 3},
		{"after a scheduled change", serviceTierRelay{protocol: "responses", model: "gpt-6.2-sol", extra: serviceTierExtra("ultrafast"), reported: "ultrafast", configs: dated("2026-01-01T00:00:00Z")}, 9_000, 6},
		{"group ratio", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", extra: serviceTierExtra("fast"), reported: "fast", group: 1.5}, 4_500, 2},
		// $3 input and $12 output: 1,500 + 600, doubled, times the group's 1.5.
		{"channel price inherits the provider's tiers", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", extra: serviceTierExtra("fast"), reported: "priority", group: 1.5,
			configs: map[string]model.ModelConfigLocal{"gpt-6-sol": {Ratio: 3 * m, CompletionRatio: 4}}}, 6_300, 2},
		{"channel price with its own tier", serviceTierRelay{protocol: "chat", model: "gpt-6-sol", extra: serviceTierExtra("fast"), reported: "fast",
			configs: map[string]model.ModelConfigLocal{"gpt-6-sol": {Ratio: 3 * m, CompletionRatio: 4, ServiceTiers: map[string]model.ServiceTierPricingLocal{"priority": {Multiplier: 1.2}}}}}, 2_520, 1.2},
		{"channel time window", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", extra: serviceTierExtra("fast"), reported: "fast",
			configs: map[string]model.ModelConfigLocal{"gpt-6-sol": {Ratio: 3 * m, CompletionRatio: 4, TimeWindows: []model.TimeWindowLocal{{Name: "always", TimeZone: "UTC", Ranges: always, Overlay: model.ModelConfigLocal{Ratio: 1 * m}}}}}}, 1_400, 2},
		{"regional endpoint", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", reported: "default", host: "https://eu.api.openai.com"}, 1_650, 1.1},
		{"regional endpoint from chat", serviceTierRelay{protocol: "chat", model: "gpt-6-sol", reported: "default", host: "https://us.api.openai.com"}, 1_650, 1.1},
		{"regional endpoint from messages", serviceTierRelay{protocol: "messages", model: "gpt-6-sol", reported: "default", host: "https://us.api.openai.com"}, 1_650, 1.1},
		{"regional endpoint and fast", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", extra: serviceTierExtra("fast"), reported: "fast", host: "https://eu.api.openai.com"}, 3_300, 2.2},
		{"global endpoint", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", reported: "default", host: "https://api.openai.com"}, 1_500, 0},
		{"regional endpoint of an exempt model", serviceTierRelay{protocol: "responses", model: "gpt-4.1", reported: "default", host: "https://eu.api.openai.com"}, 1_400, 0},
		{"responses client of a proxy that only serves chat", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", extra: serviceTierExtra("fast"), reported: "fast", host: "https://proxy.example"}, 3_000, 2},
		// 400 input at $2, 200 cached at $.20, 100 written at $2.50, 300 at $5 and 100 output at $10, doubled.
		{"12-hour write and fast", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", extra: serviceTierExtra("fast") + `,"prompt_cache_options":{"ttl":"12h"}`, reported: "fast", usage: written}, 2 * (400 + 20 + 125 + 750 + 500), 2},
		{"12-hour write stream", serviceTierRelay{protocol: "responses", model: "gpt-6-sol", extra: `"prompt_cache_options":{"ttl":"12h"}`, reported: "default", usage: written, stream: true}, 400 + 20 + 125 + 750 + 500, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.relay.channel = channeltype.OpenAI
			got := runServiceTierRelay(t, tc.relay)
			require.Nil(t, got.apiErr)
			require.EqualValues(t, 1, got.calls)
			require.InDelta(t, tc.charge, got.charge, 1)
			require.GreaterOrEqual(t, got.charge, tc.charge)
			require.Equal(t, got.charge, got.logged)
			require.NotEqual(t, true, got.metadata["billing_estimated"])
			if tc.factor == 0 {
				require.NotContains(t, got.metadata, model.LogMetadataKeyProcessingMultiplier)
			} else {
				require.InDelta(t, tc.factor, got.metadata[model.LogMetadataKeyProcessingMultiplier], 1e-9)
			}
			if strings.Contains(tc.relay.usage, "ttl_12h_tokens") {
				require.Contains(t, string(got.sent["prompt_cache_options"]), `"12h"`)
				require.EqualValues(t, 300, got.metadata[model.LogMetadataKeyCacheWriteTokens].(map[string]any)[model.LogMetadataKeyCacheWrite12h])
			}
		})
	}
}

// TestServiceTierRelayRefusesUnpricedTiers proves that a tier OpenAI or Azure does
// not sell is a client error before the provider or any balance is touched.
func TestServiceTierRelayRefusesUnpricedTiers(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, model, tier string
		channel                     int
	}{
		{"scale", "responses", "gpt-6-sol", "scale", channeltype.OpenAI},
		{"scale from chat", "chat", "gpt-6-sol", "scale", channeltype.OpenAI},
		{"unknown", "chat", "gpt-6-sol", "turbo", channeltype.OpenAI},
		{"ultrafast the model lacks", "responses", "gpt-6-sol", "ultrafast", channeltype.OpenAI},
		{"flex the model lacks", "chat", "gpt-6.3-astra", "flex", channeltype.OpenAI},
		{"ultrafast outside the Responses API", "responses", "gpt-6.2-sol", "ultrafast", -channeltype.OpenAI},
		{"standard-only model", "responses", "gpt-6-cyber", "fast", channeltype.OpenAI},
		{"azure flex", "chat", "gpt-5.4-mini", "flex", channeltype.Azure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := serviceTierRelay{protocol: tc.protocol, model: tc.model, extra: serviceTierExtra(tc.tier), channel: tc.channel}
			refusal := "no price for model " + tc.model
			if tc.channel < 0 { // a proxy that only serves Chat Completions
				relay.channel, relay.host, refusal = -tc.channel, "https://proxy.example", "only through the Responses API"
			}
			got := runServiceTierRelay(t, relay)
			require.NotNil(t, got.apiErr)
			require.Equal(t, http.StatusBadRequest, got.apiErr.StatusCode)
			require.Contains(t, got.apiErr.Message, refusal)
			require.Zero(t, got.calls)
			require.Zero(t, got.charge)
		})
	}
}

// TestServiceTierRelayFundsRequestedTier proves that admission reserves the price
// of the tier the request can be billed at: a balance that funds the standard
// price of the output limit is refused for a costlier tier before dispatch.
// 128 output tokens cost 640 quota at $10 per million; Chat also reserves its flat
// 500-token buffer.
func TestServiceTierRelayFundsRequestedTier(t *testing.T) {
	const small = `{"input_tokens":10,"output_tokens":10,"total_tokens":20}`
	for _, tc := range []struct {
		name, tier, reported, host string
		balance, chatBalance       int64
		admitted                   bool
	}{
		{"standard", "", "default", "", 1_000, 1_500, true},
		{"flex", "flex", "flex", "", 1_000, 1_500, true},
		{"fast", "fast", "fast", "", 1_000, 1_500, false},
		{"fast funded", "fast", "fast", "", 2_000, 3_000, true},
		{"auto", "auto", "default", "", 1_000, 1_500, false},
		{"regional", "", "default", "https://eu.api.openai.com", 690, 1_200, false},
		{"global", "", "default", "https://api.openai.com", 690, 1_200, true},
	} {
		for _, protocol := range []string{"responses", "chat", "messages"} {
			if protocol == "messages" && tc.tier != "" {
				continue // a Claude request has no OpenAI service tier
			}
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				balance := tc.balance
				if protocol == "chat" {
					balance = tc.chatBalance
				}
				got := runServiceTierRelay(t, serviceTierRelay{protocol: protocol, model: "gpt-6-sol", extra: serviceTierExtra(tc.tier),
					reported: tc.reported, usage: small, channel: channeltype.OpenAI, balance: balance, host: tc.host})
				if tc.admitted {
					require.Nil(t, got.apiErr)
					require.EqualValues(t, 1, got.calls)
					return
				}
				require.NotNil(t, got.apiErr)
				require.Equal(t, http.StatusForbidden, got.apiErr.StatusCode, got.apiErr.Message)
				require.Zero(t, got.calls, "an unfunded tier must not reach the provider")
				require.Zero(t, got.charge)
			})
		}
	}
}

// TestServiceTierRelayAzure proves that Azure receives no injected tier and bills
// its own tier prices.
func TestServiceTierRelayAzure(t *testing.T) {
	for _, tc := range []struct {
		name, tier, reported string
		charge               int64
	}{
		{"omitted", "", "", 600},
		{"priority", "priority", "priority", 1_200},
		{"deployment default", "", "priority", 1_200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runServiceTierRelay(t, serviceTierRelay{protocol: "chat", model: "gpt-5.4-mini", extra: serviceTierExtra(tc.tier),
				reported: tc.reported, channel: channeltype.Azure})
			require.Nil(t, got.apiErr)
			require.EqualValues(t, 1, got.calls)
			requireSentTier(t, got, tc.tier)
			require.Equal(t, tc.charge, got.charge)
		})
	}
}
